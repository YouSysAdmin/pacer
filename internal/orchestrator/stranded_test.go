// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"errors"
	"testing"
	"time"

	"github.com/yousysadmin/pacer/internal/core/env"
	jobstore "github.com/yousysadmin/pacer/internal/domain/job"
	"github.com/yousysadmin/pacer/internal/models/audit"
	"github.com/yousysadmin/pacer/internal/models/instance"
	jobmodel "github.com/yousysadmin/pacer/internal/models/job"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

// strandedRuntime has job-A without a runner: job-B, which never got a
// machine of its own, runs on i-aaa since 5 minutes ago.
func strandedRuntime(t *testing.T) *env.Runtime {
	t.Helper()
	rt := runtimeutil.NewRuntime(t, &env.Config{})
	seedCrossedPair(t, rt)
	exec(t, rt, `UPDATE jobs SET runner_instance_id = NULL WHERE id = 'job-A'`)
	exec(t, rt, `UPDATE jobs SET instance_id = NULL, started_at = ? WHERE id = 'job-B'`, time.Now().UTC().Add(-5*time.Minute))
	exec(t, rt, `DELETE FROM instances WHERE id = 'i-bbb'`)

	return rt
}

func TestStranded(t *testing.T) {
	const (
		spareHost = `INSERT INTO instances (id, job_id, project_id, pool_id, state, launched_at)
			VALUES ('i-spare', 'job-B', 'p-1', 'po-1', 'running', '2026-01-02T03:04:05Z')`
		otherRepo = `UPDATE jobs SET repo_full_name = 'octocat/other' WHERE id = 'job-B'`
	)

	queued := `{"status":"queued"}`
	for name, tc := range map[string]struct {
		sql  []string
		gh   string
		want jobmodel.Status
	}{
		"runner taken":               {gh: queued, want: jobmodel.StatusQueued},
		"spare host in the pool":     {sql: []string{spareHost}, gh: queued, want: jobmodel.StatusRunning},
		"spare host still booting":   {sql: []string{spareHost, `UPDATE instances SET state = 'starting' WHERE id = 'i-spare'`}, gh: queued, want: jobmodel.StatusRunning},
		"spare host of another repo": {sql: []string{spareHost, otherRepo}, gh: queued, want: jobmodel.StatusQueued},
		"org-wide spare host":        {sql: []string{spareHost, otherRepo, `UPDATE projects SET scope = 'org'`}, gh: queued, want: jobmodel.StatusRunning},
		"spare host that ended":      {sql: []string{spareHost, `UPDATE instances SET state = 'terminated' WHERE id = 'i-spare'`}, gh: queued, want: jobmodel.StatusQueued},
		"taken just now":             {sql: []string{`UPDATE jobs SET started_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now') WHERE id = 'job-B'`}, gh: queued, want: jobmodel.StatusRunning},
		"runner not taken":           {sql: []string{`UPDATE jobs SET runner_instance_id = NULL WHERE id = 'job-B'`}, gh: queued, want: jobmodel.StatusRunning},
		"cancelled on GitHub":        {gh: `{"status":"completed","conclusion":"cancelled"}`, want: jobmodel.StatusCancelled},
		"no answer from GitHub":      {gh: `<html>`, want: jobmodel.StatusRunning},
	} {
		t.Run(name, func(t *testing.T) {
			rt := strandedRuntime(t)
			for _, q := range tc.sql {
				exec(t, rt, q)
			}

			(&Reaper{Runtime: rt, gh: &fakeGH{body: tc.gh}}).recoverOrphans(t.Context(), time.Now())
			if j := getJob(t, rt, "job-A"); j.Status != tc.want {
				t.Fatalf("want %s, got %s", tc.want, j.Status)
			}

			if j := getJob(t, rt, "job-B"); j.Status != jobmodel.StatusRunning {
				t.Fatalf("the job on the host was touched: %s", j.Status)
			}
		})
	}
}

func TestStranded_RequeueIsCleanAndClaimable(t *testing.T) {
	rt := strandedRuntime(t)
	exec(t, rt, `UPDATE jobs SET attempts = ? WHERE id = 'job-A'`, MaxSpawnAttempts-1)
	(&Reaper{Runtime: rt, gh: &fakeGH{body: `{"status":"queued"}`}}).recoverOrphans(t.Context(), time.Now())

	j := getJob(t, rt, "job-A")
	if j.Status != jobmodel.StatusQueued || j.InstanceID != "" || j.CallbackTokenHash != "" ||
		j.ClaimedAt != nil || j.StartedAt != nil || j.Attempts != MaxSpawnAttempts-1 {
		t.Fatalf("not cleanly requeued: %+v", j)
	}

	entries, _ := rt.Store.Audit.List(t.Context(), audit.ListFilter{Action: audit.ActionJobRequeued})
	if len(entries) != 1 {
		t.Fatalf("want 1 requeue audit row, got %d", len(entries))
	}

	got, err := rt.Store.Job.Claim(t.Context(), time.Now())
	if err != nil || got == nil || got.ID != "job-A" {
		t.Fatalf("requeued job must be claimable, got %v %v", got, err)
	}
}

// Two jobs lost their runners and one spare host is up, so only one
// machine is missing.
func TestStranded_RequeuesOnlyWhatIsMissing(t *testing.T) {
	rt := strandedRuntime(t)
	for _, q := range []string{
		`INSERT INTO jobs (id, gh_job_id, gh_run_id, installation_id, repo_full_name, project_id, pool_id, status, queued_at, started_at, payload, instance_id, runner_instance_id)
			VALUES ('job-C', 91, 9, 1, 'octocat/hello-world', 'p-1', 'po-1', 'running', '2026-01-02T03:04:05Z', '2026-01-02T03:04:05Z', '{}', 'i-ccc', NULL),
			       ('job-D', 92, 9, 1, 'octocat/hello-world', 'p-1', 'po-1', 'running', '2026-01-02T03:04:05Z', '2026-01-02T03:04:05Z', '{}', NULL, 'i-ccc')`,
		`INSERT INTO instances (id, job_id, project_id, pool_id, state, launched_at)
			VALUES ('i-ccc', 'job-C', 'p-1', 'po-1', 'running', '2026-01-02T03:04:05Z'),
			       ('i-spare', 'job-D', 'p-1', 'po-1', 'running', '2026-01-02T03:04:05Z')`,
	} {
		exec(t, rt, q)
	}

	(&Reaper{Runtime: rt, gh: &fakeGH{body: `{"status":"queued"}`}}).recoverOrphans(t.Context(), time.Now())
	requeued := 0
	for _, id := range []string{"job-A", "job-C"} {
		if getJob(t, rt, id).Status == jobmodel.StatusQueued {
			requeued++
		}
	}

	if requeued != 1 {
		t.Fatalf("want 1 job requeued, got %d", requeued)
	}
}

func TestRequeueStranded_LosesToAWebhook(t *testing.T) {
	rt := strandedRuntime(t)
	if err := rt.Store.Job.BindRunnerInstance(t.Context(), "job-A", "i-ccc"); err != nil {
		t.Fatal(err)
	}

	if err := rt.Store.Job.RequeueStranded(t.Context(), "job-A", time.Now()); !errors.Is(err, jobstore.ErrStatusConflict) {
		t.Fatalf("want ErrStatusConflict, got %v", err)
	}
}

// After job-A is requeued its old host can no longer report the end, so
// the reaper sees the shutdown first. The job that ran there must get
// its result from GitHub, not a failure.
func TestMarkLost_SelfShutdownLeavesTheResultToGitHub(t *testing.T) {
	for code, want := range map[string]jobmodel.Status{
		"Client.InstanceInitiatedShutdown": jobmodel.StatusCompleted,
		"Server.SpotInstanceTermination":   jobmodel.StatusFailed,
	} {
		rt := strandedRuntime(t)
		r := &Reaper{Runtime: rt, gh: &fakeGH{body: `{"status":"completed","conclusion":"success"}`}}
		r.markLost(t.Context(), mustGetInstance(t, rt, "i-aaa"), deadState{StateName: "terminated", StateReasonCode: code})
		if mustGetInstance(t, rt, "i-aaa").State != instance.StateTerminated {
			t.Fatalf("%s: host not recorded as ended", code)
		}

		r.recoverOrphans(t.Context(), time.Now().Add(orphanGrace+time.Second))
		if j := getJob(t, rt, "job-B"); j.Status != want {
			t.Errorf("%s: want %s, got %s", code, want, j.Status)
		}
	}
}
