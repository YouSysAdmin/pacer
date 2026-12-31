// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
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

	// orphanGiveUp is how long after its host ended a job may stay
	// unsettled before it is failed to free its concurrency slot.
	orphanGiveUp = time.Hour

	foreignRecheck = 15 * time.Minute

	// orphanBatch bounds the GitHub calls one sweep can make, and
	// orphanScan the jobs it picks them from.
	orphanBatch = 20
	orphanScan  = 500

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

// recoverOrphans settles in-flight jobs whose host ended or is busy
// with another job while no spare one is left. GitHub
// decides the outcome: a job it still has queued goes back in our
// queue, anything else is synced. When GitHub gives no final answer
// within orphanGiveUp the job is failed.
func (r *Reaper) recoverOrphans(ctx context.Context, now time.Time) {
	if r.gh == nil {
		return
	}

	jobs, err := r.Runtime.Store.Job.ListOrphaned(ctx, now.Add(-orphanGrace), orphanScan)
	if err != nil {
		slog.Error("reaper: list orphaned jobs failed", "err", err)

		return
	}

	stranded, err := r.Runtime.Store.Job.ListStranded(ctx, now.Add(-orphanGrace), orphanScan)
	if err != nil {
		slog.Error("reaper: list stranded jobs failed", "err", err)
	}

	jobs = append(jobs, stranded...)
	if len(jobs) == 0 {
		clear(r.orphanSeen)

		return
	}

	fetchCtx, cancel := context.WithTimeout(ctx, orphanFetchBudget)
	defer cancel()
	for _, j := range r.nextOrphans(jobs, now) {
		if fetchCtx.Err() != nil {
			return
		}

		r.orphanSeen[j.ID] = now
		err := r.recoverOrphan(ctx, fetchCtx, j, now)
		switch {
		case errors.Is(err, jobstore.ErrStatusConflict):
			slog.Debug("reaper: orphaned job settled by a webhook", "job_id", j.ID)
		case err != nil:
			slog.Warn("reaper: orphaned job not recovered, will retry", "job_id", j.ID, "err", err)
		}
	}
}

// nextOrphans picks the jobs looked at longest ago. Jobs that cannot be
// settled yet would otherwise fill every batch and hold up the rest.
// Jobs on foreign runners can run for days, so they are asked about
// less often.
func (r *Reaper) nextOrphans(jobs []*jobmodel.Job, now time.Time) []*jobmodel.Job {
	seen := make(map[string]time.Time, len(jobs))
	for _, j := range jobs {
		if t, ok := r.orphanSeen[j.ID]; ok {
			seen[j.ID] = t
		}
	}

	r.orphanSeen = seen
	jobs = slices.DeleteFunc(jobs, func(j *jobmodel.Job) bool {
		return j.ForeignRunner && now.Sub(seen[j.ID]) < foreignRecheck
	})
	slices.SortStableFunc(jobs, func(a, b *jobmodel.Job) int {
		return seen[a.ID].Compare(seen[b.ID])
	})

	return jobs[:min(len(jobs), orphanBatch)]
}

func (r *Reaper) recoverOrphan(ctx, fetchCtx context.Context, j *jobmodel.Job, now time.Time) error {
	owner, name, err := splitRepoFullName(j.RepoFullName)
	if err != nil {
		return err
	}

	raw, err := r.gh.WorkflowJob(fetchCtx, j.InstallationID, owner, name, j.GHJobID)
	if err != nil {
		apiErr, ok := errors.AsType[*ghapp.APIError](err)
		if ok && apiErr.StatusCode == http.StatusNotFound {
			return r.failOrphan(ctx, j, "job no longer exists on GitHub", now)
		}

		// An outage passes, a revoked installation does not.
		if ok && !apiErr.Temporary() {
			return r.waitOrGiveUp(ctx, j, "GitHub refuses access to the job: "+apiErr.Error(), now)
		}

		return err
	}

	var gh struct {
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		RunnerID   int64  `json:"runner_id"`
		RunnerName string `json:"runner_name"`

		CompletedAt time.Time `json:"completed_at"`
	}
	if err := json.Unmarshal(raw, &gh); err != nil {
		return fmt.Errorf("decode workflow job: %w", err)
	}

	hadRunner := j.RunnerInstanceID != ""
	switch gh.Status {
	case "queued":
		// Requeueing a job that already ran could run it twice.
		if hadRunner || j.ForeignRunner {
			return r.waitOrGiveUp(ctx, j, "the runner ended and GitHub still has the job queued", now)
		}

		return r.requeueOrphan(ctx, j, now)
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
		if hadRunner {
			return r.waitOrGiveUp(ctx, j, "the runner ended and GitHub still has the job in progress", now)
		}

		// The webhook naming the runner was lost.
		if j.ForeignRunner || gh.RunnerName == "" {
			return nil
		}

		instID, ok := strings.CutPrefix(gh.RunnerName, jobmodel.RunnerNamePrefix)
		if !ok || instID == "" {
			return r.Runtime.Store.Job.MarkForeign(ctx, j.ID)
		}

		host, err := r.Runtime.Store.Instance.Get(ctx, instID)
		if err != nil {
			return err
		}

		if !host.IsRunner(j.PoolID, gh.RunnerID) {
			return r.Runtime.Store.Job.MarkForeign(ctx, j.ID)
		}

		return r.Runtime.Store.Job.BindRunnerInstance(ctx, j.ID, instID)
	default:
		return fmt.Errorf("unexpected workflow job status %q", gh.Status)
	}
}

// waitOrGiveUp leaves the job for the next sweep until its host has
// been gone for orphanGiveUp, then fails it with reason. A job on a
// foreign runner is only listed after a longer wait and fails at once.
func (r *Reaper) waitOrGiveUp(ctx context.Context, j *jobmodel.Job, reason string, now time.Time) error {
	if j.ForeignRunner {
		return r.failOrphan(ctx, j, reason, now)
	}

	hostID := cmp.Or(j.RunnerInstanceID, j.InstanceID)
	host, err := r.Runtime.Store.Instance.Get(ctx, hostID)
	if err != nil {
		return err
	}

	if host == nil || host.TerminatedAt == nil || now.Sub(*host.TerminatedAt) < orphanGiveUp {
		slog.Info("reaper: orphaned job not settled yet", "job_id", j.ID, "instance_id", hostID, "reason", reason)

		return nil
	}

	return r.failOrphan(ctx, j, reason, now)
}

// requeueOrphan sends the job back for a new instance. Attempts are
// capped so an AMI that dies on boot cannot launch machines forever.
func (r *Reaper) requeueOrphan(ctx context.Context, j *jobmodel.Job, now time.Time) error {
	host, err := r.Runtime.Store.Instance.Get(ctx, j.InstanceID)
	if err != nil {
		return err
	}

	if host != nil && host.TerminatedAt == nil {
		return r.requeueStranded(ctx, j, now)
	}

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

// requeueStranded sends a job for a new instance while the one launched
// for it is still busy with another job.
func (r *Reaper) requeueStranded(ctx context.Context, j *jobmodel.Job, now time.Time) error {
	if err := r.Runtime.Store.Job.RequeueStranded(ctx, j.ID, now.Add(-orphanGrace)); err != nil {
		return err
	}

	slog.Warn("reaper: another job took the runner and none is spare, requeued",
		"job_id", j.ID, "instance_id", j.InstanceID)
	r.auditOrphan(ctx, audit.ActionJobRequeued, j, map[string]any{
		"instance_id": j.InstanceID,
		"reason":      "another job took its runner",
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
