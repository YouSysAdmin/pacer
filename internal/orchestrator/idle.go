// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"context"
	"log/slog"
	"time"

	"github.com/yousysadmin/pacer/internal/models/instance"
	jobmodel "github.com/yousysadmin/pacer/internal/models/job"
	"github.com/yousysadmin/pacer/internal/models/pool"
	projectmodel "github.com/yousysadmin/pacer/internal/models/project"
)

// idleGrace is how long a host may outlive the job it was launched for
// with no other job on it. It covers the runner's shutdown and a
// webhook that is still on its way.
const idleGrace = 10 * time.Minute

// withdrawnGrace replaces idleGrace once the pool, the project or the
// repo binding was withdrawn. It only lets a finished host shut down.
const withdrawnGrace = time.Minute

// reapIdle terminates a host whose own job is over, or went to another
// host, and which nobody needs. The usual case is a run cancelled
// before its runner took the job: the runner has no idle timeout and
// would take the next job with the same labels, enabled or not.
func (r *Reaper) reapIdle(ctx context.Context, c ec2API, i *instance.Instance, pl *pool.Pool, now time.Time) error {
	launch, err := r.Runtime.Store.Job.Get(ctx, i.JobID)
	if err != nil {
		return err
	}

	if launch == nil {
		return nil
	}

	since := i.LaunchedAt
	if i.RegisteredAt != nil {
		since = *i.RegisteredAt
	}

	displaced := launch.ForeignRunner || (launch.RunnerInstanceID != "" && launch.RunnerInstanceID != i.ID)
	switch {
	case launch.CompletedAt != nil && launch.CompletedAt.After(since):
		since = *launch.CompletedAt
	case launch.CompletedAt == nil && !displaced:
		return nil
	}

	withdrawn, err := r.withdrawn(ctx, launch, pl)
	if err != nil {
		return err
	}

	grace := idleGrace
	if withdrawn {
		grace = withdrawnGrace
	}

	if now.Sub(since) < grace {
		return nil
	}

	current, err := r.Runtime.Store.Job.GetByInstanceID(ctx, i.ID)
	if err != nil || current != nil {
		return err
	}

	// A runner takes one job, so a host that had one is of no use to the
	// jobs still waiting.
	spent, err := r.Runtime.Store.Job.RanOtherJob(ctx, i.ID, "")
	if err != nil {
		return err
	}

	if !spent {
		wanted, err := r.Runtime.Store.Job.RunnerWanted(ctx, launch)
		if err != nil || wanted {
			return err
		}
	}

	// Protection does not outlive access, the runner could still take
	// a job.
	if !withdrawn && r.holds(i.ID, now.Sub(since)-grace) {
		return nil
	}

	// A busy runner here has a job whose webhooks never arrived. It may
	// finish, unless access was withdrawn.
	if !withdrawn {
		busy, err := r.runnerBusy(ctx, i)
		if err != nil || busy {
			return err
		}
	}

	reason := "idle after its job ended"
	if withdrawn {
		reason = "pool, project or repo no longer enabled"
	}

	slog.Warn("reaper: terminating idle instance", "instance_id", i.ID, "job_id", i.JobID, "reason", reason)

	return r.terminateHost(ctx, c, i, now, map[string]any{
		"job_id":       i.JobID,
		"reason":       reason,
		"idle_seconds": int(now.Sub(since).Seconds()),
	})
}

// withdrawn reports whether new jobs of j's kind would be refused.
func (r *Reaper) withdrawn(ctx context.Context, j *jobmodel.Job, pl *pool.Pool) (bool, error) {
	if pl == nil || pl.Disabled {
		return true, nil
	}

	proj, err := r.Runtime.Store.Project.Get(ctx, j.ProjectID)
	if err != nil {
		return false, err
	}

	if proj == nil || proj.Disabled {
		return true, nil
	}

	if proj.Scope == projectmodel.ScopeOrg {
		return false, nil
	}

	rp, err := r.Runtime.Store.Repo.Get(ctx, j.RepoFullName)
	if err != nil {
		return false, err
	}

	return rp == nil || rp.ProjectID != j.ProjectID, nil
}
