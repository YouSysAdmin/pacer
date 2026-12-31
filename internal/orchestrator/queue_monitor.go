// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/yousysadmin/pacer/internal/core/env"
)

const (
	// QueueCheckInterval is how often the oldest waiting job is checked.
	QueueCheckInterval = time.Minute

	// queueHealthComponent is the Health key of the wait alert.
	queueHealthComponent = "queue"
)

// QueueMonitor raises a health issue while any job has waited for a
// runner longer than alerts.queue_wait_minutes. It has its own loop so
// a stuck orchestrator or reaper cannot silence it.
type QueueMonitor struct {
	Runtime *env.Runtime

	// alertedJob is the job already logged, to log each one once.
	alertedJob string
}

func NewQueueMonitor(rt *env.Runtime) *QueueMonitor {
	return &QueueMonitor{Runtime: rt}
}

// Run checks every QueueCheckInterval until ctx is cancelled.
func (m *QueueMonitor) Run(ctx context.Context) {
	if m.Runtime.Config.Alerts.QueueWaitMinutes == 0 {
		return
	}

	t := time.NewTicker(QueueCheckInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			slog.Info("queue monitor stopping")

			return
		case <-t.C:
			err := safeTick(m.Runtime, queueHealthComponent, func() error {
				return m.tick(ctx, time.Now().UTC())
			})
			if err != nil && ctx.Err() == nil {
				slog.Error("queue monitor: check failed", "err", err)
			}
		}
	}
}

func (m *QueueMonitor) tick(ctx context.Context, now time.Time) error {
	limit := time.Duration(m.Runtime.Config.Alerts.QueueWaitMinutes) * time.Minute
	q, err := m.Runtime.Store.Stats.Queue(ctx, now, "")
	if err != nil {
		return fmt.Errorf("read queue: %w", err)
	}

	if q.Oldest == nil || now.Sub(q.Oldest.QueuedAt) < limit {
		if m.alertedJob != "" {
			slog.Info("queue monitor: no job is over the wait limit any more")
			m.alertedJob = ""
		}

		m.Runtime.Health.Clear(queueHealthComponent)

		return nil
	}

	// No running duration in the text, so the issue keeps its start
	// time while the same job is waiting.
	m.Runtime.Health.Set(queueHealthComponent, fmt.Sprintf(
		"a job of %s has waited for a runner since %s, over the %d min limit",
		q.Oldest.RepoFullName, q.Oldest.QueuedAt.UTC().Format("2006-01-02 15:04 UTC"),
		m.Runtime.Config.Alerts.QueueWaitMinutes))
	if m.alertedJob != q.Oldest.ID {
		m.alertedJob = q.Oldest.ID
		slog.Warn("queue monitor: job waits too long for a runner",
			"job_id", q.Oldest.ID, "repo", q.Oldest.RepoFullName,
			"wait", now.Sub(q.Oldest.QueuedAt).Round(time.Second).String(), "waiting_jobs", q.Waiting)
	}

	return nil
}
