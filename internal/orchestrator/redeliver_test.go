// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/core/ghapp"
	"github.com/yousysadmin/pacer/internal/models/settings"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

// fakeHooks serves deliveries newest first, pageSize at a time.
type fakeHooks struct {
	list     []ghapp.HookDelivery
	pageSize int
	listErr  error
	sendErr  error
	pages    int
	sent     []int64
}

func (f *fakeHooks) HookDeliveries(_ context.Context, cursor string) ([]ghapp.HookDelivery, string, error) {
	f.pages++
	if f.listErr != nil {
		return nil, "", f.listErr
	}

	from, _ := strconv.Atoi(cursor)
	size := f.pageSize
	if size == 0 {
		size = 100
	}

	to := min(from+size, len(f.list))
	next := ""
	if to < len(f.list) {
		next = strconv.Itoa(to)
	}

	return f.list[from:to], next, nil
}

func (f *fakeHooks) RedeliverHook(_ context.Context, id int64) error {
	f.sent = append(f.sent, id)

	return f.sendErr
}

func delivery(id int64, guid string, code int, at time.Time) ghapp.HookDelivery {
	return ghapp.HookDelivery{ID: id, GUID: guid, StatusCode: code, DeliveredAt: at, Event: "workflow_job"}
}

func newRedeliverer(t *testing.T, gh hookAPI) *Redeliverer {
	t.Helper()
	r := NewRedeliverer(runtimeutil.NewRuntime(t, &env.Config{}))
	r.gh = gh

	return r
}

func mustTick(t *testing.T, r *Redeliverer, now time.Time) {
	t.Helper()
	if err := r.tick(t.Context(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}
}

func TestRedeliverer_PicksOnlyWhatWasLost(t *testing.T) {
	now := time.Now().UTC()
	ping := delivery(8, "ping", 503, now)
	ping.Event = "ping"
	gh := &fakeHooks{pageSize: 2, list: []ghapp.HookDelivery{
		delivery(9, "recovered", 200, now.Add(-1*time.Minute)),
		ping,
		delivery(7, "down", 0, now.Add(-2*time.Minute)),
		delivery(6, "bad-sig", 401, now.Add(-3*time.Minute)),
		delivery(5, "malformed", 400, now.Add(-4*time.Minute)),
		delivery(4, "recovered", 503, now.Add(-5*time.Minute)),
		delivery(3, "error", 500, now.Add(-6*time.Minute)),
		delivery(2, "too-old", 503, now.Add(-3*time.Hour)),
	}}
	mustTick(t, newRedeliverer(t, gh), now)
	if !slices.Equal(gh.sent, []int64{3, 7}) {
		t.Fatalf("want lost deliveries oldest first [3 7], got %v", gh.sent)
	}
}

func TestRedeliverer_BacksOffUntilDelivered(t *testing.T) {
	now := time.Now().UTC()
	first := delivery(1, "g", 503, now.Add(-time.Minute))
	gh := &fakeHooks{list: []ghapp.HookDelivery{first}}
	r := newRedeliverer(t, gh)

	mustTick(t, r, now)
	mustTick(t, r, now.Add(time.Minute))
	if len(gh.sent) != 1 {
		t.Fatalf("retried before the backoff: %v", gh.sent)
	}

	mustTick(t, r, now.Add(2*time.Minute))
	if len(gh.sent) != 2 {
		t.Fatalf("not retried after the backoff: %v", gh.sent)
	}

	gh.list = []ghapp.HookDelivery{delivery(2, "g", 200, now.Add(3*time.Minute)), first}
	mustTick(t, r, now.Add(time.Hour))
	if len(gh.sent) != 2 || len(r.pending) != 0 {
		t.Fatalf("delivered event still retried: sent=%v pending=%d", gh.sent, len(r.pending))
	}
}

// The scan position must cover the time pacer was down, and stay put
// while a delivery is unsettled.
func TestRedeliverer_ResumesAfterRestart(t *testing.T) {
	now := time.Now().UTC()
	gh := &fakeHooks{}
	r := newRedeliverer(t, gh)
	mustTick(t, r, now.Add(-10*time.Hour))

	lost := now.Add(-9 * time.Hour)
	gh.list = []ghapp.HookDelivery{delivery(1, "g", 503, lost)}
	for i := range 2 {
		restarted := &Redeliverer{Runtime: r.Runtime, gh: gh, pending: map[string]*pendingDelivery{}}
		mustTick(t, restarted, now)
		if len(gh.sent) != i+1 {
			t.Fatalf("restart %d: want %d requests, got %v", i, i+1, gh.sent)
		}
	}

	s, err := r.Runtime.Store.Settings.Get(t.Context(), settings.KeyWebhookScanSince)
	if err != nil || s == nil || s.Value != lost.Format(time.RFC3339Nano) {
		t.Fatalf("scan position: %+v %v", s, err)
	}
}

func TestRedeliverer_GivesUp(t *testing.T) {
	now := time.Now().UTC()
	gone := &fakeHooks{sendErr: &ghapp.APIError{StatusCode: 404}, list: []ghapp.HookDelivery{delivery(1, "g", 503, now)}}
	r := newRedeliverer(t, gone)
	mustTick(t, r, now)
	if len(r.pending) != 0 {
		t.Fatal("delivery GitHub no longer has is still pending")
	}

	r = newRedeliverer(t, &fakeHooks{list: []ghapp.HookDelivery{delivery(1, "g", 503, now)}})
	mustTick(t, r, now)
	r.gh = &fakeHooks{}
	mustTick(t, r, now.Add(25*time.Hour))
	if len(r.pending) != 0 {
		t.Fatal("day-old delivery is still pending")
	}
}

func TestRedeliverer_FailedScanKeepsPosition(t *testing.T) {
	now := time.Now().UTC()
	gh := &fakeHooks{listErr: errors.New("github down")}
	r := newRedeliverer(t, gh)
	if err := r.tick(t.Context(), now); err == nil {
		t.Fatal("want error")
	}

	gh.listErr = nil
	gh.list = []ghapp.HookDelivery{delivery(1, "g", 503, now.Add(-30*time.Minute))}
	mustTick(t, r, now.Add(20*time.Minute))
	if len(gh.sent) != 1 {
		t.Fatalf("delivery skipped after a failed scan: %v", gh.sent)
	}
}
