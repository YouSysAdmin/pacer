// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/core/ghapp"
	jobstore "github.com/yousysadmin/pacer/internal/domain/job"
	"github.com/yousysadmin/pacer/internal/models/audit"
	"github.com/yousysadmin/pacer/internal/models/instance"
	jobmodel "github.com/yousysadmin/pacer/internal/models/job"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

type fakeGH struct {
	body  string
	err   error
	calls int
}

func (f *fakeGH) WorkflowJob(context.Context, int64, string, string, int64) ([]byte, error) {
	f.calls++

	return []byte(f.body), f.err
}

// seedOrphan leaves job-B running with no runner recorded, on an
// instance that ended endedAgo in the past.
func seedOrphan(t *testing.T, endedAgo time.Duration) *env.Runtime {
	t.Helper()
	rt := runtimeutil.NewRuntime(t, &env.Config{})
	seedCrossedPair(t, rt)
	ctx := t.Context()
	if _, err := rt.DB.DB().ExecContext(ctx, `UPDATE jobs SET runner_instance_id = NULL WHERE id = 'job-B'`); err != nil {
		t.Fatalf("clear runner: %v", err)
	}

	if err := rt.Store.Job.MarkCompleted(ctx, "job-A", time.Now()); err != nil {
		t.Fatalf("MarkCompleted: %v", err)
	}

	for _, id := range []string{"i-aaa", "i-bbb"} {
		if err := rt.Store.Instance.UpdateState(ctx, id, instance.StateTerminated, time.Now().Add(-endedAgo)); err != nil {
			t.Fatalf("UpdateState: %v", err)
		}
	}

	return rt
}

func getJob(t *testing.T, rt *env.Runtime, id string) *jobmodel.Job {
	t.Helper()
	j, err := rt.Store.Job.Get(t.Context(), id)
	if err != nil || j == nil {
		t.Fatalf("Job.Get %s: %v", id, err)
	}

	return j
}

// Driven through Tick with no instance alive, the state a stranded
// pool ends up in.
func TestOrphan_QueuedOnGitHub_IsRequeuedAndClaimable(t *testing.T) {
	rt := seedOrphan(t, 10*time.Minute)
	r := &Reaper{Runtime: rt, gh: &fakeGH{body: `{"status":"queued","runner_name":null}`}}
	if _, err := r.Tick(t.Context()); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	j := getJob(t, rt, "job-B")
	if j.Status != jobmodel.StatusQueued || j.InstanceID != "" || j.CallbackTokenHash != "" ||
		j.ClaimedAt != nil || j.StartedAt != nil || j.Attempts != 1 {
		t.Fatalf("not cleanly requeued: %+v", j)
	}

	entries, _ := rt.Store.Audit.List(t.Context(), audit.ListFilter{Action: audit.ActionJobRequeued})
	if len(entries) != 1 {
		t.Fatalf("want 1 requeue audit row, got %d", len(entries))
	}

	got, err := rt.Store.Job.Claim(t.Context(), time.Now())
	if err != nil || got == nil || got.ID != "job-B" {
		t.Fatalf("requeued job must be claimable, got %v %v", got, err)
	}
}

func TestOrphan_FollowsGitHub(t *testing.T) {
	for _, tc := range []struct {
		name   string
		gh     fakeGH
		status jobmodel.Status
		runner string
	}{
		{"cancelled", fakeGH{body: `{"status":"completed","conclusion":"cancelled"}`}, jobmodel.StatusCancelled, ""},
		{"succeeded", fakeGH{body: `{"status":"completed","conclusion":"success"}`}, jobmodel.StatusCompleted, ""},
		{"in progress", fakeGH{body: `{"status":"in_progress","runner_name":"ghr-i-aaa"}`}, jobmodel.StatusRunning, "i-aaa"},
		{"unknown instance", fakeGH{body: `{"status":"in_progress","runner_name":"ghr-i-ccc"}`}, jobmodel.StatusRunning, ""},
		{"foreign runner", fakeGH{body: `{"status":"in_progress","runner_name":"other"}`}, jobmodel.StatusRunning, ""},
		{"deleted", fakeGH{err: &ghapp.APIError{StatusCode: 404, Status: "404 Not Found"}}, jobmodel.StatusFailed, ""},
		{"github down", fakeGH{err: &ghapp.APIError{StatusCode: 503}}, jobmodel.StatusRunning, ""},
		{"bad body", fakeGH{body: `<html>`}, jobmodel.StatusRunning, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := seedOrphan(t, 10*time.Minute)
			(&Reaper{Runtime: rt, gh: &tc.gh}).recoverOrphans(t.Context(), time.Now())
			j := getJob(t, rt, "job-B")
			if j.Status != tc.status || j.RunnerInstanceID != tc.runner {
				t.Fatalf("want %s on %q, got %s on %q", tc.status, tc.runner, j.Status, j.RunnerInstanceID)
			}
		})
	}
}

func TestOrphan_WaitsOutTheGracePeriod(t *testing.T) {
	rt := seedOrphan(t, 10*time.Second)
	gh := &fakeGH{body: `{"status":"queued"}`}
	(&Reaper{Runtime: rt, gh: gh}).recoverOrphans(t.Context(), time.Now())
	if gh.calls != 0 || getJob(t, rt, "job-B").Status != jobmodel.StatusRunning {
		t.Fatalf("job touched inside the grace period (calls=%d)", gh.calls)
	}
}

func TestOrphan_GivesUpAfterMaxAttempts(t *testing.T) {
	rt := seedOrphan(t, 10*time.Minute)
	if _, err := rt.DB.DB().ExecContext(t.Context(),
		`UPDATE jobs SET attempts = ? WHERE id = 'job-B'`, MaxSpawnAttempts-1); err != nil {
		t.Fatalf("set attempts: %v", err)
	}

	(&Reaper{Runtime: rt, gh: &fakeGH{body: `{"status":"queued"}`}}).recoverOrphans(t.Context(), time.Now())
	if j := getJob(t, rt, "job-B"); j.Status != jobmodel.StatusFailed || j.FailureStage != "orphaned" {
		t.Fatalf("want failed/orphaned, got %s/%s", j.Status, j.FailureStage)
	}
}

func TestRequeueOrphaned_LosesToAWebhook(t *testing.T) {
	rt := seedOrphan(t, 10*time.Minute)
	if err := rt.Store.Job.BindRunnerInstance(t.Context(), "job-B", "i-ccc"); err != nil {
		t.Fatalf("BindRunnerInstance: %v", err)
	}

	err := rt.Store.Job.RequeueOrphaned(t.Context(), "job-B", "i-bbb")
	if !errors.Is(err, jobstore.ErrStatusConflict) {
		t.Fatalf("want ErrStatusConflict, got %v", err)
	}

	if getJob(t, rt, "job-B").Status != jobmodel.StatusRunning {
		t.Fatal("job with a runner was requeued")
	}
}

// A host that dies before GitHub gave it anything must not fail the
// job it was launched for, whichever way it ends.
func TestDeadHost_SparesAJobThatNeverRan(t *testing.T) {
	for _, reap := range []bool{false, true} {
		rt := seedOrphan(t, 0)
		if err := rt.Store.Instance.UpdateState(t.Context(), "i-bbb", instance.StateRunning, time.Now()); err != nil {
			t.Fatalf("UpdateState: %v", err)
		}

		r := &Reaper{Runtime: rt, gh: &fakeGH{}}
		inst := mustGetInstance(t, rt, "i-bbb")
		if reap {
			inst.LaunchedAt = time.Now().Add(-3 * time.Hour)
			if err := r.reapVia(t.Context(), &stubEC2{}, inst); err != nil {
				t.Fatalf("reapVia: %v", err)
			}
		} else {
			r.markLost(t.Context(), inst, deadState{StateName: "terminated"})
		}

		if j := getJob(t, rt, "job-B"); j.Status != jobmodel.StatusRunning {
			t.Fatalf("reap=%v: want job left for the sweep, got %q", reap, j.Status)
		}
	}
}

// A job settled long after its machine ended is billed for the
// machine's life, and dated by when GitHub finished it.
func TestOrphan_SettledLateIsNotBilledUntilNow(t *testing.T) {
	const day = 24 * time.Hour
	finished := time.Now().UTC().Add(-40 * day).Truncate(time.Second)
	for _, tc := range []struct {
		name string
		gh   fakeGH
	}{
		{"completed", fakeGH{body: `{"status":"completed","conclusion":"success","completed_at":"` + finished.Format(time.RFC3339) + `"}`}},
		{"gone", fakeGH{err: &ghapp.APIError{StatusCode: 404}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := seedOrphan(t, 40*day)
			if _, err := rt.DB.DB().ExecContext(t.Context(),
				`UPDATE instances SET price_per_hour = 0.5, launched_at = ? WHERE id = 'i-bbb'`,
				time.Now().UTC().Add(-40*day-time.Hour)); err != nil {
				t.Fatal(err)
			}

			r := &Reaper{Runtime: rt, gh: &tc.gh}
			if _, err := r.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}

			j := getJob(t, rt, "job-B")
			if j.EstimatedCostUSD == nil || *j.EstimatedCostUSD < 0.49 || *j.EstimatedCostUSD > 0.51 {
				t.Fatalf("one hour at $0.5 must cost $0.5, got %+v", j)
			}

			if tc.name == "completed" && (j.CompletedAt == nil || !j.CompletedAt.Equal(finished)) {
				t.Fatalf("completed_at: got %v, want %v", j.CompletedAt, finished)
			}
		})
	}
}

// seedLostWebhook leaves job-B running on i-aaa, which ended endedAgo
// in the past, with no completed webhook.
func seedLostWebhook(t *testing.T, endedAgo time.Duration) *env.Runtime {
	t.Helper()
	rt := runtimeutil.NewRuntime(t, &env.Config{})
	seedCrossedPair(t, rt)
	if err := rt.Store.Instance.UpdateState(t.Context(), "i-aaa", instance.StateTerminated, time.Now().Add(-endedAgo)); err != nil {
		t.Fatal(err)
	}

	return rt
}

func TestOrphan_WithRunner_IsSettled(t *testing.T) {
	const short, long = 10 * time.Minute, 2 * time.Hour
	gone := &ghapp.APIError{StatusCode: 403, Status: "403 Forbidden"}
	for _, tc := range []struct {
		name  string
		ended time.Duration
		gh    fakeGH
		want  jobmodel.Status
	}{
		{"succeeded", short, fakeGH{body: `{"status":"completed","conclusion":"success"}`}, jobmodel.StatusCompleted},
		{"repo deleted", short, fakeGH{err: &ghapp.APIError{StatusCode: 404}}, jobmodel.StatusFailed},
		{"in progress, recent", short, fakeGH{body: `{"status":"in_progress","runner_name":"ghr-i-aaa"}`}, jobmodel.StatusRunning},
		{"in progress, old", long, fakeGH{body: `{"status":"in_progress","runner_name":"ghr-i-aaa"}`}, jobmodel.StatusFailed},
		{"queued is never rerun", short, fakeGH{body: `{"status":"queued"}`}, jobmodel.StatusRunning},
		{"queued, old", long, fakeGH{body: `{"status":"queued"}`}, jobmodel.StatusFailed},
		{"access lost, recent", short, fakeGH{err: gone}, jobmodel.StatusRunning},
		{"access lost, old", long, fakeGH{err: gone}, jobmodel.StatusFailed},
		{"github down, old", long, fakeGH{err: &ghapp.APIError{StatusCode: 503}}, jobmodel.StatusRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := seedLostWebhook(t, tc.ended)
			(&Reaper{Runtime: rt, gh: &tc.gh}).recoverOrphans(t.Context(), time.Now())
			if tc.gh.calls != 1 {
				t.Errorf("want GitHub asked about job-B only, got %d calls", tc.gh.calls)
			}

			if j := getJob(t, rt, "job-B"); j.Status != tc.want {
				t.Errorf("job-B: want %s, got %s (%s)", tc.want, j.Status, j.FailureMessage)
			}

			// job-A was launched on i-aaa but runs on i-bbb, still alive.
			if j := getJob(t, rt, "job-A"); j.Status != jobmodel.StatusRunning {
				t.Errorf("job-A must be left alone, got %s", j.Status)
			}
		})
	}
}

func TestOrphan_LostAccessWithoutRunnerIsGivenUp(t *testing.T) {
	rt := seedOrphan(t, 2*time.Hour)
	gh := &fakeGH{err: &ghapp.APIError{StatusCode: 403, Status: "403 Forbidden"}}
	(&Reaper{Runtime: rt, gh: gh}).recoverOrphans(t.Context(), time.Now())
	if j := getJob(t, rt, "job-B"); j.Status != jobmodel.StatusFailed || j.FailureStage != "orphaned" {
		t.Fatalf("want failed/orphaned, got %s/%s", j.Status, j.FailureStage)
	}
}

func TestOrphan_ForeignRunner(t *testing.T) {
	for name, tc := range map[string]struct {
		gh      fakeGH
		foreign bool
		status  jobmodel.Status
		marked  bool
	}{
		"found by the sweep":   {fakeGH{body: `{"status":"in_progress","runner_name":"other"}`}, false, jobmodel.StatusRunning, true},
		"borrowed name":        {fakeGH{body: `{"status":"in_progress","runner_id":9,"runner_name":"ghr-i-aaa"}`}, false, jobmodel.StatusRunning, true},
		"still running":        {fakeGH{body: `{"status":"in_progress","runner_name":"other"}`}, true, jobmodel.StatusRunning, true},
		"finished":             {fakeGH{body: `{"status":"completed","conclusion":"success"}`}, true, jobmodel.StatusCompleted, true},
		"access was withdrawn": {fakeGH{err: &ghapp.APIError{StatusCode: 403}}, true, jobmodel.StatusFailed, true},
		"repo deleted":         {fakeGH{err: &ghapp.APIError{StatusCode: 404}}, true, jobmodel.StatusFailed, true},
		"GitHub down":          {fakeGH{err: &ghapp.APIError{StatusCode: 503}}, true, jobmodel.StatusRunning, true},
	} {
		t.Run(name, func(t *testing.T) {
			rt := seedOrphan(t, 10*time.Minute)
			exec(t, rt, `UPDATE instances SET gh_runner_id = 77`)
			if tc.foreign {
				// The webhook overtook the claim, so there is no host.
				exec(t, rt, `UPDATE jobs SET foreign_runner = 1, instance_id = NULL, started_at = ? WHERE id = 'job-B'`, time.Now().UTC().Add(-2*time.Hour))
			}

			(&Reaper{Runtime: rt, gh: &tc.gh}).recoverOrphans(t.Context(), time.Now())
			if j := getJob(t, rt, "job-B"); j.Status != tc.status || j.ForeignRunner != tc.marked || j.RunnerInstanceID != "" || tc.gh.calls != 1 {
				t.Fatalf("%s foreign=%v runner=%q calls=%d", j.Status, j.ForeignRunner, j.RunnerInstanceID, tc.gh.calls)
			}
		})
	}
}

func TestNextOrphans_AsksLessOftenAboutForeignRunners(t *testing.T) {
	r := &Reaper{}
	now := time.Now()
	jobs := func() []*jobmodel.Job { return []*jobmodel.Job{{ID: "own"}, {ID: "foreign", ForeignRunner: true}} }
	for _, tc := range []struct {
		after time.Duration
		want  int
	}{{0, 2}, {time.Minute, 1}, {foreignRecheck, 2}} {
		at := now.Add(tc.after)
		batch := r.nextOrphans(jobs(), at)
		if len(batch) != tc.want {
			t.Errorf("after %v: %d jobs, want %d", tc.after, len(batch), tc.want)
		}

		if tc.after == 0 {
			for _, j := range batch {
				r.orphanSeen[j.ID] = at
			}
		}
	}
}
