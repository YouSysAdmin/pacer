// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"strings"
	"testing"
	"time"

	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/core/health"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

// Both seeded jobs are 'running', and job-B has no runner on record:
// the state in which jobs used to be lost without a sign.
func TestQueueMonitor_AlertsAndClears(t *testing.T) {
	rt := runtimeutil.NewRuntime(t, &env.Config{Alerts: env.AlertsConfig{QueueWaitMinutes: 30}})
	rt.Health = health.New()
	seedCrossedPair(t, rt)
	if _, err := rt.DB.DB().ExecContext(t.Context(),
		`UPDATE jobs SET runner_instance_id = NULL WHERE id = 'job-B'`); err != nil {
		t.Fatal(err)
	}

	m := NewQueueMonitor(rt)
	now := time.Now().UTC()
	check := func(at time.Time, want bool) {
		t.Helper()
		if err := m.tick(t.Context(), at); err != nil {
			t.Fatalf("tick: %v", err)
		}

		msg, got := rt.Health.Get(queueHealthComponent)
		if got != want || (want && !strings.Contains(msg, "octocat/hello-world")) {
			t.Fatalf("alert=%v %q, want %v", got, msg, want)
		}
	}

	check(now.Add(29*time.Minute), false)
	check(now.Add(31*time.Minute), true)
	since := rt.Health.Snapshot()[0].Since
	check(now.Add(40*time.Minute), true)
	if !rt.Health.Snapshot()[0].Since.Equal(since) {
		t.Fatal("alert start time moved while the same job waits")
	}

	if err := rt.Store.Job.BindRunnerInstance(t.Context(), "job-B", "i-aaa"); err != nil {
		t.Fatal(err)
	}

	check(now.Add(41*time.Minute), false)
}

func TestQueueMonitor_StoreErrorKeepsAlert(t *testing.T) {
	rt := runtimeutil.NewRuntime(t, &env.Config{Alerts: env.AlertsConfig{QueueWaitMinutes: 30}})
	rt.Health = health.New()
	rt.Health.Set(queueHealthComponent, "waiting")
	_ = rt.DB.Close()
	if err := NewQueueMonitor(rt).tick(t.Context(), time.Now()); err == nil {
		t.Fatal("want error")
	}

	if _, ok := rt.Health.Get(queueHealthComponent); !ok {
		t.Fatal("a failed check must not clear the alert")
	}
}
