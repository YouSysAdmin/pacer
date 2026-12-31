// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package job

import (
	"errors"
	"slices"
	"testing"
	"time"

	jobmodel "github.com/yousysadmin/pacer/internal/models/job"
)

func (f *fixture) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := f.db.ExecContext(t.Context(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func (f *fixture) get(t *testing.T, id string) *jobmodel.Job {
	t.Helper()
	j, err := f.store.Get(t.Context(), id)
	if err != nil || j == nil {
		t.Fatalf("Get %s: %v %v", id, j, err)
	}

	return j
}

func TestJob_UnboundRepo_IsNeverClaimedAndGetsCancelled(t *testing.T) {
	f := newFixture(t)
	insertProject(t, f.db, "other", "other", 0, false)
	now := time.Now().UTC()
	mustPut(t, f, "queued", jobmodel.StatusQueued, now, nil, 0)
	mustPut(t, f, "running", jobmodel.StatusRunning, now, nil, 0)

	if ids, err := f.store.CancelUnbound(t.Context(), now); err != nil || len(ids) != 0 {
		t.Fatalf("bound repo: cancelled %v %v", ids, err)
	}

	// Moved to another project and then unbound.
	for _, q := range []string{`UPDATE repos SET project_id = 'other'`, `DELETE FROM repos`} {
		f.exec(t, q)
		if got, err := f.store.Claim(t.Context(), now.Add(time.Second)); err != nil || got != nil {
			t.Fatalf("%s: claimed %v %v", q, got, err)
		}
	}

	ids, err := f.store.CancelUnbound(t.Context(), now)
	if err != nil || !slices.Equal(ids, []string{"queued"}) {
		t.Fatalf("cancelled %v %v", ids, err)
	}

	if j := f.get(t, "queued"); j.Status != jobmodel.StatusCancelled || j.CompletedAt == nil || j.FailureMessage == "" {
		t.Fatalf("not finished: %+v", j)
	}

	if j := f.get(t, "running"); j.Status != jobmodel.StatusRunning {
		t.Fatalf("running job touched: %s", j.Status)
	}
}

func TestJob_OrgScope_NeedsNoBinding(t *testing.T) {
	f := newFixture(t)
	f.exec(t, `DELETE FROM repos`)
	f.exec(t, `UPDATE projects SET scope = 'org', org_name = 'octocat'`)
	now := time.Now().UTC()
	mustPut(t, f, "queued", jobmodel.StatusQueued, now, nil, 0)

	if ids, err := f.store.CancelUnbound(t.Context(), now); err != nil || len(ids) != 0 {
		t.Fatalf("cancelled %v %v", ids, err)
	}

	if got, err := f.store.Claim(t.Context(), now.Add(time.Second)); err != nil || got == nil {
		t.Fatalf("Claim: %v %v", got, err)
	}
}

// GitHub may hand the job to another runner while its own launch is
// still failing.
func TestJob_SpawnOutcome_YieldsToARunner(t *testing.T) {
	f := newFixture(t)
	now := time.Now().UTC()
	for name, write := range map[string]func(id string) error{
		"reschedule": func(id string) error { return f.store.Reschedule(t.Context(), id, 3, now) },
		"fail":       func(id string) error { return f.store.FailSpawn(t.Context(), id, "boom", now) },
	} {
		mustPut(t, f, name+"-taken", jobmodel.StatusClaimed, now, nil, 0)
		f.exec(t, `UPDATE jobs SET runner_instance_id = 'i-x' WHERE id = ?`, name+"-taken")
		mustPut(t, f, name+"-running-long", jobmodel.StatusRunning, now, nil, 0)
		for _, id := range []string{name + "-taken", name + "-running-long"} {
			before := f.get(t, id)
			if err := write(id); !errors.Is(err, ErrStatusConflict) {
				t.Errorf("%s: want ErrStatusConflict, got %v", id, err)
			}

			if after := f.get(t, id); after.Status != before.Status || after.Attempts != 0 {
				t.Errorf("%s changed to %s/%d", id, after.Status, after.Attempts)
			}
		}
	}

	mustPut(t, f, "own", jobmodel.StatusClaimed, now, nil, 0)
	if err := f.store.FailSpawn(t.Context(), "own", "boom", now); err != nil {
		t.Fatal(err)
	}

	if j := f.get(t, "own"); j.Status != jobmodel.StatusFailed || j.FailureStage != "spawn" || j.FailureMessage != "boom" {
		t.Fatalf("own: %+v", j)
	}
}

func TestJob_RepoQueuedCount(t *testing.T) {
	f := newFixture(t)
	now := time.Now().UTC()
	mustPut(t, f, "a", jobmodel.StatusQueued, now, nil, 0)
	mustPut(t, f, "bb", jobmodel.StatusRunning, now, nil, 0)
	for _, tc := range []struct {
		project, repo string
		want          int
	}{{f.projectID, "octocat/hello-world", 1}, {f.projectID, "octocat/other", 0}, {"other", "octocat/hello-world", 0}} {
		if n, err := f.store.RepoQueuedCount(t.Context(), tc.project, tc.repo); err != nil || n != tc.want {
			t.Errorf("%+v: got %d %v", tc, n, err)
		}
	}
}

func TestJob_RunnerWantedAndRanOtherJob(t *testing.T) {
	f := newFixture(t)
	now := time.Now().UTC()
	mustPut(t, f, "own", jobmodel.StatusCompleted, now, nil, 0)
	own := f.get(t, "own")
	wanted := func() bool {
		t.Helper()
		got, err := f.store.RunnerWanted(t.Context(), own)
		if err != nil {
			t.Fatal(err)
		}

		return got
	}

	if wanted() {
		t.Error("a finished job must not want its own runner")
	}

	mustPut(t, f, "waiting", jobmodel.StatusClaimed, now, nil, 0)
	if !wanted() {
		t.Error("the waiting job wants a runner")
	}

	f.exec(t, `UPDATE jobs SET repo_full_name = 'octocat/other' WHERE id = 'waiting'`)
	if wanted() {
		t.Error("a repo runner cannot serve another repo")
	}

	f.exec(t, `UPDATE projects SET scope = 'org'`)
	if !wanted() {
		t.Error("an org runner can")
	}

	f.exec(t, `UPDATE jobs SET runner_instance_id = 'i-1' WHERE id = 'waiting'`)
	if wanted() {
		t.Error("the job has a runner now")
	}

	for id, want := range map[string]bool{"own": true, "waiting": false} {
		if got, err := f.store.RanOtherJob(t.Context(), "i-1", id); err != nil || got != want {
			t.Errorf("RanOtherJob(%s): %v %v", id, got, err)
		}
	}
}

// A job on a runner Pacer did not launch takes no slot, and does not
// count as waiting for one.
func TestJob_Foreign(t *testing.T) {
	f := newFixture(t)
	now := time.Now().UTC()
	f.exec(t, `UPDATE pools SET max_concurrent_runners = 1`)
	f.exec(t, `UPDATE projects SET max_concurrent_runners = 1`)
	f.exec(t, `UPDATE repos SET max_concurrent_runners = 1`)
	mustPut(t, f, "foreign", jobmodel.StatusRunning, now.Add(-3*time.Hour), nil, 0)
	mustPut(t, f, "queued", jobmodel.StatusQueued, now, nil, 0)
	if got, err := f.store.Claim(t.Context(), now.Add(time.Second)); err != nil || got != nil {
		t.Fatalf("claimed over the cap: %v %v", got, err)
	}

	if err := f.store.MarkForeign(t.Context(), "foreign"); err != nil {
		t.Fatal(err)
	}

	if j := f.get(t, "foreign"); !j.ForeignRunner {
		t.Fatalf("not stored: %+v", j)
	}

	if wanted, err := f.store.RunnerWanted(t.Context(), f.get(t, "queued")); err != nil || wanted {
		t.Errorf("RunnerWanted: %v %v", wanted, err)
	}

	f.exec(t, `UPDATE jobs SET instance_id = 'i-spare' WHERE id = 'foreign'`)
	if j, err := f.store.GetByInstanceID(t.Context(), "i-spare"); err != nil || j != nil {
		t.Errorf("the launched host does not run it: %v %v", j, err)
	}

	if got, err := f.store.Claim(t.Context(), now.Add(time.Second)); err != nil || got == nil || got.ID != "queued" {
		t.Fatalf("Claim: %v %v", got, err)
	}

	for started, want := range map[time.Duration]int{30 * time.Minute: 0, 2 * time.Hour: 1} {
		f.exec(t, `UPDATE jobs SET started_at = ? WHERE id = 'foreign'`, now.Add(-started))
		if jobs, err := f.store.ListOrphaned(t.Context(), now, 10); err != nil || len(jobs) != want {
			t.Errorf("started %v ago: listed %d %v", started, len(jobs), err)
		}
	}

	if err := f.store.BindRunnerInstance(t.Context(), "foreign", "i-x"); err != nil {
		t.Fatal(err)
	}

	if j := f.get(t, "foreign"); j.ForeignRunner {
		t.Error("still foreign after it was bound")
	}

	if err := f.store.MarkForeign(t.Context(), "foreign"); !errors.Is(err, ErrStatusConflict) {
		t.Errorf("bound job: want ErrStatusConflict, got %v", err)
	}

	if err := f.store.MarkForeign(t.Context(), "missing"); !errors.Is(err, ErrJobMissing) {
		t.Errorf("missing job: %v", err)
	}
}
