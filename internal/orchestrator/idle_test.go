// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/models/audit"
	"github.com/yousysadmin/pacer/internal/models/instance"
	jobmodel "github.com/yousysadmin/pacer/internal/models/job"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

// idleRuntime has i-bbb up with both of its jobs finished ago before
// now.
func idleRuntime(t *testing.T, now time.Time, ago time.Duration) *env.Runtime {
	t.Helper()
	rt := runtimeutil.NewRuntime(t, &env.Config{})
	seedCrossedPair(t, rt)
	exec(t, rt, `UPDATE instances SET gh_runner_id = 77, launched_at = ?`, now.Add(-30*time.Minute))
	for _, id := range []string{"job-A", "job-B"} {
		if err := rt.Store.Job.MarkCompleted(t.Context(), id, now.Add(-ago)); err != nil {
			t.Fatal(err)
		}
	}

	return rt
}

func exec(t *testing.T, rt *env.Runtime, q string, args ...any) {
	t.Helper()
	if _, err := rt.DB.DB().ExecContext(t.Context(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

const waitingJob = `INSERT INTO jobs (id, gh_job_id, gh_run_id, installation_id, repo_full_name, project_id, pool_id, status, queued_at, payload)
	VALUES ('job-C', 9, 9, 1, 'octocat/hello-world', 'p-1', 'po-1', 'claimed', '2026-01-02T03:04:05Z', '{}')`

func TestReapIdle(t *testing.T) {
	for name, tc := range map[string]struct {
		ago     time.Duration
		sql     []string
		runners fakeRunners
		killed  bool
		failed  bool
	}{
		"idle":                    {ago: 11 * time.Minute, killed: true},
		"within the grace":        {ago: 9 * time.Minute},
		"busy":                    {ago: time.Hour, runners: fakeRunners{busy: true}},
		"GitHub down":             {ago: time.Hour, runners: fakeRunners{busyErr: errors.New("503")}, failed: true},
		"launch job still queued": {ago: time.Hour, sql: []string{`UPDATE jobs SET status = 'claimed', completed_at = NULL, runner_instance_id = NULL WHERE id = 'job-B'`}},
		"runs another job":        {ago: time.Hour, sql: []string{`UPDATE jobs SET status = 'running', completed_at = NULL WHERE id = 'job-A'`}},
		"a job waits for it":      {ago: time.Hour, sql: []string{`UPDATE jobs SET status = 'claimed', completed_at = NULL, runner_instance_id = NULL, instance_id = 'i-new' WHERE id = 'job-A'`}},
		"spent, others wait":      {ago: time.Hour, sql: []string{waitingJob}, killed: true},
		"unused, others wait":     {ago: time.Hour, sql: []string{waitingJob, `UPDATE jobs SET runner_instance_id = 'i-aaa' WHERE id = 'job-A'`}},
		"job on a foreign runner": {ago: time.Hour, sql: []string{`UPDATE jobs SET status = 'running', completed_at = NULL, runner_instance_id = NULL, foreign_runner = 1 WHERE id = 'job-B'`}, killed: true},
		"registered just now":     {ago: 20 * time.Minute, sql: []string{`UPDATE instances SET registered_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now')`}},
		"pool disabled":           {ago: 2 * time.Minute, sql: []string{`UPDATE pools SET disabled = 1`}, runners: fakeRunners{busy: true}, killed: true},
		"project disabled":        {ago: 2 * time.Minute, sql: []string{`UPDATE projects SET disabled = 1`}, killed: true},
		"repo unbound":            {ago: 2 * time.Minute, sql: []string{`DELETE FROM repos`}, killed: true},
		"withdrawn, just ended":   {ago: 30 * time.Second, sql: []string{`DELETE FROM repos`}},
		"withdrawn, job on it":    {ago: time.Hour, sql: []string{`DELETE FROM repos`, `UPDATE jobs SET status = 'running', completed_at = NULL WHERE id = 'job-A'`}},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now().UTC()
			rt := idleRuntime(t, now, tc.ago)
			for _, q := range tc.sql {
				exec(t, rt, q)
			}

			stub := &stubEC2{}
			r := &Reaper{Runtime: rt, runners: &tc.runners}
			err := r.reapVia(t.Context(), stub, mustGetInstance(t, rt, "i-bbb"))
			if (err != nil) != tc.failed || (stub.terminateCalls == 1) != tc.killed {
				t.Fatalf("err=%v terminate calls=%d", err, stub.terminateCalls)
			}

			entries, _ := rt.Store.Audit.List(t.Context(), audit.ListFilter{Action: audit.ActionInstanceReaped})
			if state := mustGetInstance(t, rt, "i-bbb").State; (state == instance.StateReaped) != tc.killed || (len(entries) == 1) != tc.killed {
				t.Errorf("state=%s audit=%d", state, len(entries))
			}
		})
	}
}

// Jobs that cannot be settled must not keep the others out of the
// batch.
func TestNextOrphans_TakesTurns(t *testing.T) {
	var jobs []*jobmodel.Job
	for i := range orphanBatch + 5 {
		jobs = append(jobs, &jobmodel.Job{ID: fmt.Sprintf("j%02d", i)})
	}

	r := &Reaper{}
	now := time.Now()
	turns := map[string]int{}
	for sweep := range 2 {
		batch := r.nextOrphans(slices.Clone(jobs), now)
		if len(batch) != orphanBatch {
			t.Fatalf("batch of %d", len(batch))
		}

		for _, j := range batch {
			turns[j.ID]++
			r.orphanSeen[j.ID] = now.Add(time.Duration(sweep) * time.Minute)
		}
	}

	if len(turns) != len(jobs) {
		t.Fatalf("only %d of %d jobs had a turn", len(turns), len(jobs))
	}

	r.nextOrphans(jobs[:1], now)
	if len(r.orphanSeen) != 1 {
		t.Fatalf("settled jobs stay remembered: %d", len(r.orphanSeen))
	}
}

func TestSpawnFailure_LeavesAJobWithARunnerAlone(t *testing.T) {
	for _, exhausted := range []bool{false, true} {
		rt := runtimeutil.NewRuntime(t, &env.Config{})
		seedCrossedPair(t, rt)
		exec(t, rt, `UPDATE jobs SET status = 'claimed' WHERE id = 'job-B'`)
		j := getJob(t, rt, "job-B")

		(&Orchestrator{Runtime: rt}).handleSpawnOutcome(t.Context(), j, errors.New("boom"), exhausted)
		if got := getJob(t, rt, "job-B"); got.Status != jobmodel.StatusClaimed || got.FailureMessage != "" {
			t.Errorf("exhausted=%v: %s %q", exhausted, got.Status, got.FailureMessage)
		}
	}
}

func TestTick_CancelsJobsOfUnboundRepos(t *testing.T) {
	rt := runtimeutil.NewRuntime(t, &env.Config{})
	seedCrossedPair(t, rt)
	exec(t, rt, `UPDATE jobs SET status = 'queued', instance_id = NULL, runner_instance_id = NULL WHERE id = 'job-B'`)
	exec(t, rt, `DELETE FROM repos`)
	o := &Orchestrator{Runtime: rt}
	for range 2 {
		o.cancelUnbound(t.Context())
	}

	entries, _ := rt.Store.Audit.List(t.Context(), audit.ListFilter{Action: audit.ActionJobCancelled})
	if getJob(t, rt, "job-B").Status != jobmodel.StatusCancelled || len(entries) != 1 ||
		entries[0].TargetID != "job-B" || !strings.Contains(entries[0].Detail, "repo_unbound") {
		t.Fatalf("audit: %+v", entries)
	}
}
