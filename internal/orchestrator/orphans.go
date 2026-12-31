// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"uuid"

	"github.com/yousysadmin/pacer/internal/core/ghapp"
	jobstore "github.com/yousysadmin/pacer/internal/domain/job"
	"github.com/yousysadmin/pacer/internal/models/audit"
	jobmodel "github.com/yousysadmin/pacer/internal/models/job"
)

const (
	// orphanGrace leaves time for a late webhook, or for a spare
	// runner to pick the job up, before a new machine is paid for.
	orphanGrace = 2 * time.Minute

	// orphanBatch bounds the GitHub calls one sweep can make.
	orphanBatch = 20

	// orphanFetchBudget bounds the time one sweep spends on GitHub, so
	// an outage there cannot hold up the instance checks.
	orphanFetchBudget = 30 * time.Second
)

// workflowJobFetcher is the slice of the GitHub client the orphan
// sweep uses.
type workflowJobFetcher interface {
	WorkflowJob(ctx context.Context, installationID int64, repoOwner, repoName string, jobID int64) ([]byte, error)
}

// leaveToOrphanSweep reports whether a job on a dead host should be
// spared a verdict. With no runner on record GitHub most likely still
// has it queued, and a terminal status here would strand it.
func (r *Reaper) leaveToOrphanSweep(j *jobmodel.Job) bool {
	return r.gh != nil && j.RunnerInstanceID == ""
}

// recoverOrphans settles jobs whose instance ended without a runner
// ever being recorded for them. GitHub decides the outcome: a job it
// still has queued goes back in our queue, anything else is synced.
func (r *Reaper) recoverOrphans(ctx context.Context, now time.Time) {
	if r.gh == nil {
		return
	}

	jobs, err := r.Runtime.Store.Job.ListOrphaned(ctx, now.Add(-orphanGrace), orphanBatch)
	if err != nil {
		slog.Error("reaper: list orphaned jobs failed", "err", err)

		return
	}

	if len(jobs) == 0 {
		return
	}

	fetchCtx, cancel := context.WithTimeout(ctx, orphanFetchBudget)
	defer cancel()
	for _, j := range jobs {
		if fetchCtx.Err() != nil {
			return
		}

		err := r.recoverOrphan(ctx, fetchCtx, j, now)
		switch {
		case errors.Is(err, jobstore.ErrStatusConflict):
			slog.Debug("reaper: orphaned job settled by a webhook", "job_id", j.ID)
		case err != nil:
			slog.Warn("reaper: orphaned job not recovered, will retry", "job_id", j.ID, "err", err)
		}
	}
}

func (r *Reaper) recoverOrphan(ctx, fetchCtx context.Context, j *jobmodel.Job, now time.Time) error {
	owner, name, err := splitRepoFullName(j.RepoFullName)
	if err != nil {
		return err
	}

	raw, err := r.gh.WorkflowJob(fetchCtx, j.InstallationID, owner, name, j.GHJobID)
	if err != nil {
		if apiErr, ok := errors.AsType[*ghapp.APIError](err); ok && apiErr.StatusCode == http.StatusNotFound {
			return r.failOrphan(ctx, j, "job no longer exists on GitHub", now)
		}

		return err
	}

	var gh struct {
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		RunnerName string `json:"runner_name"`

		CompletedAt time.Time `json:"completed_at"`
	}
	if err := json.Unmarshal(raw, &gh); err != nil {
		return fmt.Errorf("decode workflow job: %w", err)
	}

	switch gh.Status {
	case "queued":
		return r.requeueOrphan(ctx, j)
	case "completed":
		finished := gh.CompletedAt
		if finished.IsZero() || finished.After(now) {
			finished = now
		}

		if err := r.Runtime.Store.Job.MarkConcluded(ctx, j.ID, gh.Conclusion, finished); err != nil {
			return err
		}

		r.auditOrphan(ctx, audit.ActionJobCompleted, j, map[string]any{
			"conclusion": gh.Conclusion,
			"source":     "orphan_sweep",
		})

		return nil
	case "in_progress":
		// The webhook naming the runner was lost.
		instID, ok := strings.CutPrefix(gh.RunnerName, jobmodel.RunnerNamePrefix)
		if !ok || instID == "" {
			return nil
		}

		return r.Runtime.Store.Job.BindRunnerInstance(ctx, j.ID, instID)
	default:
		return fmt.Errorf("unexpected workflow job status %q", gh.Status)
	}
}

// requeueOrphan sends the job back for a new instance. Attempts are
// capped so an AMI that dies on boot cannot launch machines forever.
func (r *Reaper) requeueOrphan(ctx context.Context, j *jobmodel.Job) error {
	attempts := j.Attempts + 1
	if attempts >= MaxSpawnAttempts {
		return r.failOrphan(ctx, j,
			fmt.Sprintf("no runner took the job after %d attempts", attempts), time.Now().UTC())
	}

	if err := r.Runtime.Store.Job.RequeueOrphaned(ctx, j.ID, j.InstanceID); err != nil {
		return err
	}

	slog.Warn("reaper: instance ended without running its job, requeued",
		"job_id", j.ID, "instance_id", j.InstanceID, "attempts", attempts)
	r.auditOrphan(ctx, audit.ActionJobRequeued, j, map[string]any{
		"instance_id": j.InstanceID,
		"attempts":    attempts,
	})

	return nil
}

func (r *Reaper) failOrphan(ctx context.Context, j *jobmodel.Job, msg string, now time.Time) error {
	if err := r.Runtime.Store.Job.MarkFailed(ctx, j.ID, "orphaned", msg, now); err != nil {
		return err
	}

	slog.Warn("reaper: orphaned job failed", "job_id", j.ID, "reason", msg)
	r.auditOrphan(ctx, audit.ActionJobFailed, j, map[string]any{
		"stage": "orphaned",
		"err":   msg,
	})

	return nil
}

func (r *Reaper) auditOrphan(ctx context.Context, action string, j *jobmodel.Job, detail map[string]any) {
	if err := r.Runtime.Store.Audit.Put(ctx, &audit.Entry{
		ID:         uuid.New().String(),
		Action:     action,
		TargetType: "job",
		TargetID:   j.ID,
		Detail:     audit.Detail(detail),
		OccurredAt: time.Now().UTC(),
	}); err != nil {
		slog.Warn("reaper: audit write failed", "job_id", j.ID, "err", err)
	}
}
