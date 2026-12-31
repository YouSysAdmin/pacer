// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package job

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	jobmodel "github.com/yousysadmin/pacer/internal/models/job"
	"github.com/yousysadmin/pacer/internal/testutil"
)

// fixture is a project + pool inserted into the test DB. The helpers
// below stamp the FK columns onto every test job so Job.Claim's
// project/pool joins succeed.
type fixture struct {
	store     *Store
	db        *sql.DB
	projectID string
	poolID    string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db := testutil.OpenTestDB(t)
	f := &fixture{
		store:     NewStore(db),
		db:        db,
		projectID: "p-" + t.Name(),
		poolID:    "po-" + t.Name(),
	}
	insertProject(t, db, f.projectID, "proj", 0, false)
	insertPool(t, db, f.poolID, f.projectID, "default", 5, false)
	bindRepo(t, db, "octocat/hello-world", f.projectID)

	return f
}

func TestJob_Claim_PicksOldestQueued(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()

	// Insert two queued jobs. Older one wins.
	mustPut(t, f, "job-old", jobmodel.StatusQueued, now.Add(-1*time.Minute), nil, 0)
	mustPut(t, f, "job-new", jobmodel.StatusQueued, now, nil, 0)

	got, err := f.store.Claim(ctx, now.Add(time.Second))
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	if got == nil {
		t.Fatal("expected to claim a job, got nil")
	}

	if got.ID != "job-old" {
		t.Fatalf("expected job-old, got %q", got.ID)
	}

	if got.Status != jobmodel.StatusClaimed {
		t.Fatalf("expected status claimed, got %q", got.Status)
	}

	if got.ClaimedAt == nil {
		t.Fatal("ClaimedAt should be set after Claim")
	}
}

func TestJob_Claim_NothingToClaim(t *testing.T) {
	f := newFixture(t)
	got, err := f.store.Claim(t.Context(), time.Now())
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	if got != nil {
		t.Fatalf("expected nil on empty queue, got %v", got)
	}
}

func TestJob_Claim_SkipsRowsBeyondPoolCap(t *testing.T) {
	f := newFixture(t)
	// Pool cap is 5 (set in newFixture). Fill 5 active slots, queue a sixth.
	now := time.Now().UTC()
	for i := range 5 {
		mustPut(t, f, idN("running", i), jobmodel.StatusRunning, now.Add(-time.Hour), nil, 0)
	}

	mustPut(t, f, "queued-blocked", jobmodel.StatusQueued, now, nil, 0)

	got, err := f.store.Claim(t.Context(), now.Add(time.Second))
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	if got != nil {
		t.Fatalf("expected nil (pool at cap), got job %q", got.ID)
	}

	// Free a slot by completing one running job. Now Claim should succeed.
	if _, err := f.db.ExecContext(t.Context(),
		`UPDATE jobs SET status='completed' WHERE id=?`, idN("running", 0)); err != nil {
		t.Fatalf("free a slot: %v", err)
	}

	got, err = f.store.Claim(t.Context(), now.Add(time.Second))
	if err != nil {
		t.Fatalf("Claim after free: %v", err)
	}

	if got == nil || got.ID != "queued-blocked" {
		t.Fatalf("expected queued-blocked, got %v", got)
	}
}

func TestJob_Claim_RespectsProjectCeiling(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	// Tighten the project ceiling to 2 (pool cap stays 5 - project wins).
	if _, err := f.db.ExecContext(ctx,
		`UPDATE projects SET max_concurrent_runners=2 WHERE id=?`, f.projectID); err != nil {
		t.Fatalf("tighten project: %v", err)
	}

	now := time.Now().UTC()
	mustPut(t, f, "active-1", jobmodel.StatusRunning, now.Add(-time.Hour), nil, 0)
	mustPut(t, f, "active-2", jobmodel.StatusRunning, now.Add(-time.Hour), nil, 0)
	mustPut(t, f, "blocked", jobmodel.StatusQueued, now, nil, 0)

	got, err := f.store.Claim(ctx, now.Add(time.Second))
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	if got != nil {
		t.Fatalf("project ceiling should block claim, got %q", got.ID)
	}

	// 0 means no project ceiling. Pool cap 5 leaves room.
	if _, err := f.db.ExecContext(ctx,
		`UPDATE projects SET max_concurrent_runners=0 WHERE id=?`, f.projectID); err != nil {
		t.Fatalf("relax project: %v", err)
	}

	got, err = f.store.Claim(ctx, now.Add(time.Second))
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	if got == nil || got.ID != "blocked" {
		t.Fatalf("expected blocked to be claimed after relax, got %v", got)
	}
}

func TestJob_Claim_RespectsRepoCap(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	// Bind the repo every test job uses, with a per-repo cap of 1.
	// Pool cap stays 5 and no project ceiling - the repo must be the
	// binding constraint.
	if _, err := f.db.ExecContext(ctx, `
		UPDATE repos SET max_concurrent_runners = 1
		WHERE full_name = 'octocat/hello-world'`); err != nil {
		t.Fatalf("bind repo: %v", err)
	}

	now := time.Now().UTC()
	mustPut(t, f, "active-1", jobmodel.StatusRunning, now.Add(-time.Hour), nil, 0)
	mustPut(t, f, "blocked", jobmodel.StatusQueued, now, nil, 0)

	got, err := f.store.Claim(ctx, now.Add(time.Second))
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	if got != nil {
		t.Fatalf("repo cap should block claim, got %q", got.ID)
	}

	// 0 means no repo cap.
	if _, err := f.db.ExecContext(ctx,
		`UPDATE repos SET max_concurrent_runners=0 WHERE full_name='octocat/hello-world'`); err != nil {
		t.Fatalf("relax repo: %v", err)
	}

	got, err = f.store.Claim(ctx, now.Add(time.Second))
	if err != nil {
		t.Fatalf("Claim after relax: %v", err)
	}

	if got == nil || got.ID != "blocked" {
		t.Fatalf("expected blocked to be claimed after relax, got %v", got)
	}
}

func TestJob_Claim_NullRepoCapDoesNotBlock(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	// repos.max_concurrent_runners is nullable. A bound repo with NULL
	// cap must behave like "no cap", not exclude the row from Claim.
	if _, err := f.db.ExecContext(ctx, `
		UPDATE repos SET max_concurrent_runners = NULL
		WHERE full_name = 'octocat/hello-world'`); err != nil {
		t.Fatalf("bind repo: %v", err)
	}

	now := time.Now().UTC()
	mustPut(t, f, "ready", jobmodel.StatusQueued, now, nil, 0)

	got, err := f.store.Claim(ctx, now.Add(time.Second))
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	if got == nil || got.ID != "ready" {
		t.Fatalf("NULL repo cap must not block claim, got %v", got)
	}
}

func TestJob_FinalizeCost_NoOpWithoutTerminatedAt(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()

	mustPut(t, f, "j-1", jobmodel.StatusRunning, now.Add(-time.Hour), nil, 0)
	if _, err := f.db.ExecContext(ctx,
		`UPDATE jobs SET instance_id='i-1', estimated_cost_usd=0.42 WHERE id='j-1'`); err != nil {
		t.Fatalf("stamp cost: %v", err)
	}

	// Instance exists with a price but no terminated_at yet.
	if _, err := f.db.ExecContext(ctx, `
		INSERT INTO instances (id, job_id, project_id, pool_id, state, spot, price_per_hour, launched_at)
		VALUES ('i-1', 'j-1', ?, ?, 'running', 0, 0.5, ?)`,
		f.projectID, f.poolID, now.Add(-time.Hour)); err != nil {
		t.Fatalf("seed instance: %v", err)
	}

	if err := f.store.FinalizeCost(ctx, "i-1"); err != nil {
		t.Fatalf("FinalizeCost: %v", err)
	}

	j, _ := f.store.Get(ctx, "j-1")
	if j.EstimatedCostUSD == nil || *j.EstimatedCostUSD != 0.42 {
		t.Fatalf("cost clobbered: want 0.42 untouched, got %v", j.EstimatedCostUSD)
	}

	// Once terminated_at lands, FinalizeCost recomputes for real.
	if _, err := f.db.ExecContext(ctx,
		`UPDATE instances SET terminated_at=? WHERE id='i-1'`, now); err != nil {
		t.Fatalf("stamp terminated_at: %v", err)
	}

	if err := f.store.FinalizeCost(ctx, "i-1"); err != nil {
		t.Fatalf("FinalizeCost after terminate: %v", err)
	}

	j, _ = f.store.Get(ctx, "j-1")
	if j.EstimatedCostUSD == nil {
		t.Fatal("cost should be recomputed once terminated_at is set")
	}

	// ~1h at 0.5/h = ~0.5, generous tolerance for the substr-second slicing.
	if *j.EstimatedCostUSD < 0.4 || *j.EstimatedCostUSD > 0.6 {
		t.Fatalf("recomputed cost out of range: %v", *j.EstimatedCostUSD)
	}
}

func TestJob_FinalizeCost_NoOpWithoutPrice(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()

	mustPut(t, f, "j-1", jobmodel.StatusRunning, now.Add(-time.Hour), nil, 0)
	if _, err := f.db.ExecContext(ctx,
		`UPDATE jobs SET instance_id='i-1', estimated_cost_usd=0.42 WHERE id='j-1'`); err != nil {
		t.Fatalf("stamp cost: %v", err)
	}

	// Terminated but the spawn-time pricing fetch failed (price NULL).
	if _, err := f.db.ExecContext(ctx, `
		INSERT INTO instances (id, job_id, project_id, pool_id, state, spot, price_per_hour, launched_at, terminated_at)
		VALUES ('i-1', 'j-1', ?, ?, 'terminated', 0, NULL, ?, ?)`,
		f.projectID, f.poolID, now.Add(-time.Hour), now); err != nil {
		t.Fatalf("seed instance: %v", err)
	}

	if err := f.store.FinalizeCost(ctx, "i-1"); err != nil {
		t.Fatalf("FinalizeCost: %v", err)
	}

	j, _ := f.store.Get(ctx, "j-1")
	if j.EstimatedCostUSD == nil || *j.EstimatedCostUSD != 0.42 {
		t.Fatalf("cost clobbered: want 0.42 untouched, got %v", j.EstimatedCostUSD)
	}
}

func TestJob_Claim_SkipsDisabledProjectAndPool(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()

	t.Run("disabled project", func(t *testing.T) {
		f := newFixture(t)
		if _, err := f.db.ExecContext(ctx,
			`UPDATE projects SET disabled=1 WHERE id=?`, f.projectID); err != nil {
			t.Fatalf("disable project: %v", err)
		}

		mustPut(t, f, "j1", jobmodel.StatusQueued, now, nil, 0)

		got, err := f.store.Claim(ctx, now.Add(time.Second))
		if err != nil {
			t.Fatalf("Claim: %v", err)
		}

		if got != nil {
			t.Fatalf("disabled project should block claim, got %q", got.ID)
		}
	})

	t.Run("disabled pool", func(t *testing.T) {
		f := newFixture(t)
		if _, err := f.db.ExecContext(ctx,
			`UPDATE pools SET disabled=1 WHERE id=?`, f.poolID); err != nil {
			t.Fatalf("disable pool: %v", err)
		}

		mustPut(t, f, "j1", jobmodel.StatusQueued, now, nil, 0)

		got, err := f.store.Claim(ctx, now.Add(time.Second))
		if err != nil {
			t.Fatalf("Claim: %v", err)
		}

		if got != nil {
			t.Fatalf("disabled pool should block claim, got %q", got.ID)
		}
	})
}

func TestJob_Claim_NextRetryAtGatesClaim(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()
	future := now.Add(5 * time.Minute)

	mustPut(t, f, "rescheduled", jobmodel.StatusQueued, now.Add(-time.Hour), &future, 1)
	mustPut(t, f, "ready", jobmodel.StatusQueued, now, nil, 0)

	// Now is before NextRetryAt - only `ready` is claimable, despite being newer.
	got, err := f.store.Claim(ctx, now)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	if got == nil || got.ID != "ready" {
		t.Fatalf("expected ready, got %v", got)
	}

	// Advance past NextRetryAt. The rescheduled job is now visible.
	got, err = f.store.Claim(ctx, future.Add(time.Second))
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	if got == nil || got.ID != "rescheduled" {
		t.Fatalf("expected rescheduled, got %v", got)
	}
}

func TestJob_Reschedule_FlipsBackToQueued(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()

	mustPut(t, f, "j1", jobmodel.StatusQueued, now, nil, 0)
	claimed, err := f.store.Claim(ctx, now)
	if err != nil || claimed == nil {
		t.Fatalf("setup Claim: %v %v", claimed, err)
	}

	retryAt := now.Add(30 * time.Second)
	if err := f.store.Reschedule(ctx, claimed.ID, 1, retryAt); err != nil {
		t.Fatalf("Reschedule: %v", err)
	}

	got, err := f.store.Get(ctx, claimed.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if got.Status != jobmodel.StatusQueued {
		t.Fatalf("status: want queued, got %q", got.Status)
	}

	if got.Attempts != 1 {
		t.Fatalf("Attempts: want 1, got %d", got.Attempts)
	}

	if got.NextRetryAt == nil || !got.NextRetryAt.Equal(retryAt) {
		t.Fatalf("NextRetryAt: want %v, got %v", retryAt, got.NextRetryAt)
	}

	if got.ClaimedAt != nil {
		t.Fatalf("ClaimedAt should clear on reschedule, got %v", got.ClaimedAt)
	}
}

func TestJob_UpdatePayloadIfRunning_OnlyUpdatesRunningRows(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()

	mustPut(t, f, "j-run", jobmodel.StatusRunning, now, nil, 0)
	mustPut(t, f, "j-done", jobmodel.StatusCompleted, now, nil, 0)

	fresh := []byte(`{"action":"in_progress","workflow_job":{"steps":[1,2,3]}}`)

	if err := f.store.UpdatePayloadIfRunning(ctx, "j-run", fresh); err != nil {
		t.Fatalf("UpdatePayloadIfRunning(running): %v", err)
	}

	if err := f.store.UpdatePayloadIfRunning(ctx, "j-done", fresh); err != nil {
		// Zero rows affected isn't an error - the WHERE just skipped.
		t.Fatalf("UpdatePayloadIfRunning(completed): %v", err)
	}

	gotRun, err := f.store.Get(ctx, "j-run")
	if err != nil {
		t.Fatalf("Get(j-run): %v", err)
	}

	if string(gotRun.Payload) != string(fresh) {
		t.Fatalf("running row should have new payload, got %q", string(gotRun.Payload))
	}

	gotDone, err := f.store.Get(ctx, "j-done")
	if err != nil {
		t.Fatalf("Get(j-done): %v", err)
	}

	if string(gotDone.Payload) == string(fresh) {
		t.Fatalf("completed row payload should NOT have been overwritten, got %q", string(gotDone.Payload))
	}
}

// TestJob_ListCountPaginate_Consistent locks in the pagination
// contract the jobs-page pager relies on: List+Offset returns
// non-overlapping subsets, Count agrees with List ignoring pagination,
// and the filter is applied symmetrically to both.
func TestJob_ListCountPaginate_Consistent(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	base := time.Now().UTC().Truncate(time.Second)

	// 10 jobs: 6 completed, 4 failed. Older queued_at first so the
	// DESC order on queued_at produces a deterministic sequence.
	for i := range 6 {
		mustPut(t, f, "c-"+idN("", i), jobmodel.StatusCompleted, base.Add(time.Duration(i)*time.Second), nil, 0)
	}

	for i := range 4 {
		mustPut(t, f, "f-"+idN("", i), jobmodel.StatusFailed, base.Add(time.Duration(i+6)*time.Second), nil, 0)
	}

	// Filter: completed only. Count = 6.
	filt := jobmodel.ListFilter{Status: jobmodel.StatusCompleted}
	n, err := f.store.Count(ctx, filt)
	if err != nil {
		t.Fatalf("Count: %v", err)
	}

	if n != 6 {
		t.Fatalf("Count: want 6, got %d", n)
	}

	// Two pages of size 4 - pages must concat to Count, no overlap.
	page1, err := f.store.List(ctx, jobmodel.ListFilter{Status: filt.Status, Limit: 4, Offset: 0})
	if err != nil {
		t.Fatalf("List page 1: %v", err)
	}

	page2, err := f.store.List(ctx, jobmodel.ListFilter{Status: filt.Status, Limit: 4, Offset: 4})
	if err != nil {
		t.Fatalf("List page 2: %v", err)
	}

	if len(page1)+len(page2) != n {
		t.Fatalf("pagination drift: page1=%d + page2=%d != count=%d",
			len(page1), len(page2), n)
	}

	seen := map[string]bool{}
	for _, j := range page1 {
		seen[j.ID] = true
		if j.Status != jobmodel.StatusCompleted {
			t.Errorf("filter leak on page1: %s status=%s", j.ID, j.Status)
		}
	}

	for _, j := range page2 {
		if seen[j.ID] {
			t.Errorf("duplicate across pages: %s", j.ID)
		}

		if j.Status != jobmodel.StatusCompleted {
			t.Errorf("filter leak on page2: %s status=%s", j.ID, j.Status)
		}
	}

	// Offset past the end returns empty, not error.
	tail, err := f.store.List(ctx, jobmodel.ListFilter{Status: filt.Status, Limit: 4, Offset: 100})
	if err != nil {
		t.Fatalf("List past end: %v", err)
	}

	if len(tail) != 0 {
		t.Fatalf("past-end list: want 0, got %d", len(tail))
	}

	// No-filter Count covers every row.
	all, err := f.store.Count(ctx, jobmodel.ListFilter{})
	if err != nil {
		t.Fatalf("Count(all): %v", err)
	}

	if all != 10 {
		t.Fatalf("Count(all): want 10, got %d", all)
	}
}

// --- helpers ---

func idN(prefix string, i int) string {
	return prefix + "-" + string(rune('0'+i))
}

func mustPut(t *testing.T, f *fixture, id string, st jobmodel.Status, queuedAt time.Time, nextRetry *time.Time, attempts int) {
	t.Helper()
	j := &jobmodel.Job{
		ID:             id,
		GHJobID:        time.Now().UnixNano() + int64(len(id)), // unique
		GHRunID:        1,
		InstallationID: 1,
		RepoFullName:   "octocat/hello-world",
		ProjectID:      f.projectID,
		PoolID:         f.poolID,
		Status:         st,
		QueuedAt:       queuedAt,
		NextRetryAt:    nextRetry,
		Attempts:       attempts,
		Payload:        []byte("{}"),
	}
	if err := f.store.Put(t.Context(), j); err != nil {
		t.Fatalf("Put %q: %v", id, err)
	}
}

func bindRepo(t *testing.T, db *sql.DB, fullName, projectID string) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `
		INSERT INTO repos (full_name, project_id) VALUES (?, ?)
		ON CONFLICT(full_name) DO UPDATE SET project_id = excluded.project_id`, fullName, projectID); err != nil {
		t.Fatalf("bindRepo: %v", err)
	}
}

func insertProject(t *testing.T, db *sql.DB, id, name string, ceiling int, disabled bool) {
	t.Helper()
	d := 0
	if disabled {
		d = 1
	}

	_, err := db.ExecContext(t.Context(), `
		INSERT INTO projects (id, name, max_concurrent_runners, tags, scope, org_name, runner_group_id, disabled)
		VALUES (?, ?, ?, '{}', 'repo', '', 0, ?)`,
		id, name, ceiling, d)
	if err != nil {
		t.Fatalf("insertProject: %v", err)
	}
}

func insertPool(t *testing.T, db *sql.DB, id, projectID, name string, cap int, disabled bool) {
	t.Helper()
	d := 0
	if disabled {
		d = 1
	}

	_, err := db.ExecContext(t.Context(), `
		INSERT INTO pools (
			id, project_id, name, is_default, priority,
			ami_id, instance_types, subnet_ids, security_group_ids,
			iam_instance_profile, root_volume_gb, max_runtime_minutes,
			max_concurrent_runners, spot, spawn_method, allocation_strategy,
			extra_labels, tags, runner_version, runner_user, disabled
		)
		VALUES (?, ?, ?, 1, 100,
			'ami-test', '["t3.large"]', '["subnet-1"]', '["sg-1"]',
			'', 30, 60, ?, 1, 'fleet', 'cost',
			'[]', '{}', '', '', ?)`,
		id, projectID, name, cap, d)
	if err != nil {
		t.Fatalf("insertPool: %v", err)
	}
}

func TestJob_ReclaimStale_RequeuesOnlyStaleUnstampedClaims(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()

	// Three claimed jobs: stale without instance, stale with instance,
	// fresh without instance. Only the first must flip back to queued.
	mustPut(t, f, "stale-free", jobmodel.StatusQueued, now.Add(-3*time.Minute), nil, 0)
	mustPut(t, f, "stale-stamped", jobmodel.StatusQueued, now.Add(-2*time.Minute), nil, 0)
	mustPut(t, f, "fresh", jobmodel.StatusQueued, now.Add(-1*time.Minute), nil, 0)
	for range 3 {
		if j, err := f.store.Claim(ctx, now); err != nil || j == nil {
			t.Fatalf("setup Claim: %v %v", j, err)
		}
	}

	if err := f.store.StampSpawn(ctx, "stale-stamped", "i-1", "hash", "boot"); err != nil {
		t.Fatal(err)
	}

	old := now.Add(-20 * time.Minute)
	for _, id := range []string{"stale-free", "stale-stamped"} {
		if _, err := f.db.ExecContext(ctx, `UPDATE jobs SET claimed_at = ? WHERE id = ?`, old, id); err != nil {
			t.Fatal(err)
		}
	}

	n, err := f.store.ReclaimStale(ctx, now.Add(-15*time.Minute))
	if err != nil {
		t.Fatalf("ReclaimStale: %v", err)
	}

	if n != 1 {
		t.Fatalf("want 1 reclaimed, got %d", n)
	}

	want := map[string]jobmodel.Status{
		"stale-free":    jobmodel.StatusQueued,
		"stale-stamped": jobmodel.StatusClaimed,
		"fresh":         jobmodel.StatusClaimed,
	}
	for id, st := range want {
		got, err := f.store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}

		if got.Status != st {
			t.Errorf("%s: want %q, got %q", id, st, got.Status)
		}
	}

	// The requeued job is claimable again.
	if j, err := f.store.Claim(ctx, now); err != nil || j == nil || j.ID != "stale-free" {
		t.Fatalf("re-Claim: %v %v", j, err)
	}
}

func TestJob_ReclaimStale_CancelledContext(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.store.ReclaimStale(ctx, time.Now()); err == nil {
		t.Fatal("expected error on cancelled ctx")
	}
}

func TestJob_MarkTransitions_AtomicStatusGates(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()

	// MarkRunning only from pre-run states. Second call conflicts.
	mustPut(t, f, "r1", jobmodel.StatusQueued, now, nil, 0)
	if err := f.store.MarkRunning(ctx, "r1", "i-1", now); err != nil {
		t.Fatalf("first MarkRunning: %v", err)
	}

	if err := f.store.MarkRunning(ctx, "r1", "i-1", now); !errors.Is(err, ErrStatusConflict) {
		t.Fatalf("second MarkRunning: want ErrStatusConflict, got %v", err)
	}

	// Terminal marks refuse to overwrite a terminal row.
	mustPut(t, f, "t1", jobmodel.StatusQueued, now, nil, 0)
	if err := f.store.MarkReaped(ctx, "t1", now); err != nil {
		t.Fatal(err)
	}

	for name, fn := range map[string]func() error{
		"completed": func() error { return f.store.MarkCompleted(ctx, "t1", now) },
		"failed":    func() error { return f.store.MarkFailed(ctx, "t1", "github", "x", now) },
		"cancelled": func() error { return f.store.MarkCancelled(ctx, "t1", "github", "x", now) },
		"failedlog": func() error { return f.store.MarkFailedWithLog(ctx, "t1", "bootstrap", "x", "log", now) },
		"running":   func() error { return f.store.MarkRunning(ctx, "t1", "", now) },
	} {
		if err := fn(); !errors.Is(err, ErrStatusConflict) {
			t.Errorf("%s on reaped row: want ErrStatusConflict, got %v", name, err)
		}
	}

	got, _ := f.store.Get(ctx, "t1")
	if got.Status != jobmodel.StatusReaped {
		t.Fatalf("reaped row was overwritten: %q", got.Status)
	}

	// Missing row is reported distinctly.
	if err := f.store.MarkCompleted(ctx, "nope", now); !errors.Is(err, ErrJobMissing) {
		t.Fatalf("missing row: want ErrJobMissing, got %v", err)
	}
}

func TestJob_NonUTCTimes_NormalizedBeforeCompare(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	loc := time.FixedZone("UTC+3", 3*3600)
	nowLocal := time.Now().In(loc)

	// A retry gate written in local time must still compare against a
	// UTC "now" in Claim. Before normalization the two text formats
	// differed and the gate misfired.
	mustPut(t, f, "j1", jobmodel.StatusQueued, nowLocal, nil, 0)
	if j, err := f.store.Claim(ctx, nowLocal); err != nil || j == nil {
		t.Fatalf("Claim: %v %v", j, err)
	}

	if err := f.store.Reschedule(ctx, "j1", 1, nowLocal.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}

	if j, _ := f.store.Claim(ctx, nowLocal.UTC()); j != nil {
		t.Fatal("job in backoff must not be claimable")
	}

	if j, err := f.store.Claim(ctx, nowLocal.Add(11*time.Minute)); err != nil || j == nil {
		t.Fatalf("after backoff Claim: %v %v", j, err)
	}

	got, _ := f.store.Get(ctx, "j1")
	if got.QueuedAt.Location() != time.UTC {
		t.Fatalf("queued_at not stored as UTC: %v", got.QueuedAt)
	}
}

func TestJob_MarkReaped_DoesNotOverwriteWebhookFinalizedRow(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()
	mustPut(t, f, "r1", jobmodel.StatusQueued, now, nil, 0)
	if err := f.store.MarkCompleted(ctx, "r1", now); err != nil {
		t.Fatal(err)
	}

	if err := f.store.MarkReaped(ctx, "r1", now.Add(time.Hour)); !errors.Is(err, ErrStatusConflict) {
		t.Fatalf("want ErrStatusConflict, got %v", err)
	}

	got, _ := f.store.Get(ctx, "r1")
	if got.Status != jobmodel.StatusCompleted {
		t.Fatalf("status overwritten: %q", got.Status)
	}

	// A running job is still reapable.
	mustPut(t, f, "r2", jobmodel.StatusQueued, now, nil, 0)
	if err := f.store.MarkRunning(ctx, "r2", "i-1", now); err != nil {
		t.Fatal(err)
	}

	if err := f.store.MarkReaped(ctx, "r2", now); err != nil {
		t.Fatalf("reap running: %v", err)
	}
}

func TestJob_Claim_NegativeRepoCapDoesNotWedgeTheQueue(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	// A count is never less than a negative bound, so a repo row that
	// somehow carries one would hold every job it owns in the queue
	// forever with nothing logged to explain it. Treat it as "no cap",
	// same as 0 and NULL.
	if _, err := f.db.ExecContext(ctx, `
		UPDATE repos SET max_concurrent_runners = -1
		WHERE full_name = 'octocat/hello-world'`); err != nil {
		t.Fatalf("bind repo: %v", err)
	}

	now := time.Now().UTC()
	mustPut(t, f, "ready", jobmodel.StatusQueued, now, nil, 0)

	got, err := f.store.Claim(ctx, now.Add(time.Second))
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	if got == nil || got.ID != "ready" {
		t.Fatalf("negative repo cap must not block claim, got %v", got)
	}
}

func TestJob_Claim_NegativeProjectCeilingDoesNotWedgeTheQueue(t *testing.T) {
	db := testutil.OpenTestDB(t)
	f := &fixture{store: NewStore(db), db: db, projectID: "p-neg", poolID: "po-neg"}
	insertProject(t, db, f.projectID, "proj", -5, false)
	insertPool(t, db, f.poolID, f.projectID, "default", 5, false)
	bindRepo(t, db, "octocat/hello-world", f.projectID)

	now := time.Now().UTC()
	mustPut(t, f, "ready", jobmodel.StatusQueued, now, nil, 0)

	got, err := f.store.Claim(t.Context(), now.Add(time.Second))
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	if got == nil || got.ID != "ready" {
		t.Fatalf("negative project ceiling must not block claim, got %v", got)
	}
}

func TestJob_Reschedule_ClearsBootstrapToken(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()

	mustPut(t, f, "j1", jobmodel.StatusQueued, now, nil, 0)
	claimed, err := f.store.Claim(ctx, now)
	if err != nil || claimed == nil {
		t.Fatalf("setup Claim: %v %v", claimed, err)
	}

	if err := f.store.StampSpawn(ctx, claimed.ID, "i-abc", "hash", "raw-token"); err != nil {
		t.Fatalf("StampSpawn: %v", err)
	}

	if err := f.store.Reschedule(ctx, claimed.ID, 1, now.Add(30*time.Second)); err != nil {
		t.Fatalf("Reschedule: %v", err)
	}

	// The next attempt mints its own token, so the abandoned one must
	// not stay redeemable on a queued row.
	var tok sql.NullString
	if err := f.db.QueryRowContext(ctx,
		`SELECT bootstrap_token FROM jobs WHERE id = ?`, claimed.ID).Scan(&tok); err != nil {
		t.Fatalf("read bootstrap_token: %v", err)
	}

	if tok.Valid && tok.String != "" {
		t.Fatalf("bootstrap_token should clear on reschedule, got %q", tok.String)
	}

	if _, _, err := f.store.ConsumeBootstrap(ctx, "i-abc", time.Hour, now); !errors.Is(err, ErrBootstrapUnavailable) {
		t.Fatalf("ConsumeBootstrap after reschedule: want ErrBootstrapUnavailable, got %v", err)
	}
}

func TestJob_List_OmitsBulkColumns(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()

	mustPut(t, f, "j1", jobmodel.StatusQueued, now, nil, 0)
	if err := f.store.MarkFailedWithLog(ctx, "j1", "bootstrap", "boom", "line one\nline two", now); err != nil {
		t.Fatalf("MarkFailedWithLog: %v", err)
	}

	// Get is the detail read: it carries everything.
	full, err := f.store.Get(ctx, "j1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if full.FailureLog == "" {
		t.Fatal("Get must return failure_log")
	}

	if len(full.Payload) == 0 {
		t.Fatal("Get must return payload")
	}

	// List is the table read: the bulky columns are left on disk.
	rows, err := f.store.List(ctx, jobmodel.ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(rows) != 1 {
		t.Fatalf("List: want 1 row, got %d", len(rows))
	}

	if rows[0].FailureLog != "" {
		t.Fatalf("List must not carry failure_log, got %q", rows[0].FailureLog)
	}

	if len(rows[0].Payload) != 0 {
		t.Fatalf("List must not carry payload, got %q", rows[0].Payload)
	}

	// Everything the table renders still has to survive the trim.
	if rows[0].FailureStage != "bootstrap" || rows[0].FailureMessage != "boom" {
		t.Fatalf("List dropped failure metadata: stage=%q msg=%q", rows[0].FailureStage, rows[0].FailureMessage)
	}

	if rows[0].Status != jobmodel.StatusFailed || rows[0].CompletedAt == nil {
		t.Fatalf("List dropped lifecycle columns: %+v", rows[0])
	}
}
