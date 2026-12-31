// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/core/ghapp"
	settingsmodel "github.com/yousysadmin/pacer/internal/models/settings"
)

const (
	// RedeliverInterval is how often failed deliveries are looked for.
	RedeliverInterval = 2 * time.Minute

	// redeliverStartDelay lets the HTTP listener come up first.
	redeliverStartDelay = 15 * time.Second

	// redeliverOverlap re-reads a bit of the previous window, since
	// deliveries can show up in the list late.
	redeliverOverlap = 5 * time.Minute

	// redeliverFirstLookback applies when no scan was ever recorded.
	redeliverFirstLookback = time.Hour

	// redeliverMaxAge matches how long GitHub keeps a self-hosted job
	// queued. An older event has nothing left to start.
	redeliverMaxAge = 24 * time.Hour

	// redeliverMaxPages and redeliverBatch bound the API calls of one
	// sweep.
	redeliverMaxPages = 500
	redeliverBatch    = 100

	redeliverHealthComponent = "redeliverer"
)

// hookAPI is the slice of the GitHub client the redeliverer uses.
type hookAPI interface {
	HookDeliveries(ctx context.Context, cursor string) ([]ghapp.HookDelivery, string, error)
	RedeliverHook(ctx context.Context, id int64) error
}

// pendingDelivery is a failed delivery not yet seen to succeed.
type pendingDelivery struct {
	id          int64
	guid        string
	deliveredAt time.Time
	attempts    int
	next        time.Time
}

// Redeliverer recovers workflow_job events that never reached pacer.
//
// GitHub does not retry a failed delivery, so one lost to a restart
// would leave its job queued with no row here to notice it.
type Redeliverer struct {
	Runtime *env.Runtime
	gh      hookAPI
	since   time.Time
	pending map[string]*pendingDelivery
}

func NewRedeliverer(rt *env.Runtime) *Redeliverer {
	return &Redeliverer{Runtime: rt, gh: rt.GHApp, pending: map[string]*pendingDelivery{}}
}

// Run sweeps shortly after start, then every RedeliverInterval, until
// ctx is cancelled.
func (r *Redeliverer) Run(ctx context.Context) {
	t := time.NewTimer(redeliverStartDelay)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			slog.Info("redeliverer stopping")

			return
		case <-t.C:
			err := safeTick(r.Runtime, redeliverHealthComponent, func() error {
				return r.tick(ctx, time.Now().UTC())
			})
			if err != nil && ctx.Err() == nil {
				slog.Warn("redeliverer: sweep failed, will retry", "err", err)
			}

			t.Reset(RedeliverInterval)
		}
	}
}

func (r *Redeliverer) tick(ctx context.Context, now time.Time) error {
	if r.since.IsZero() {
		since, err := r.loadSince(ctx, now)
		if err != nil {
			return err
		}

		r.since = since
	}

	if err := r.scan(ctx, now); err != nil {
		return err
	}

	r.since = now
	r.redeliverDue(ctx, now)

	return r.saveSince(ctx, now)
}

// scan reads the deliveries made since the last sweep and updates
// pending from them.
func (r *Redeliverer) scan(ctx context.Context, now time.Time) error {
	cutoff := r.since.Add(-redeliverOverlap)
	if oldest := now.Add(-redeliverMaxAge); cutoff.Before(oldest) {
		cutoff = oldest
	}

	delivered := map[string]bool{}
	failed := map[string]ghapp.HookDelivery{}
	cursor := ""
	for page := 1; ; page++ {
		list, next, err := r.gh.HookDeliveries(ctx, cursor)
		if err != nil {
			return err
		}

		done := false
		for _, d := range list {
			if d.DeliveredAt.Before(cutoff) {
				done = true
				break
			}

			switch {
			case d.Event != "workflow_job":
			case d.StatusCode >= 200 && d.StatusCode < 300:
				delivered[d.GUID] = true
			case d.StatusCode == http.StatusBadRequest || d.StatusCode == http.StatusUnauthorized:
				// Pacer itself refused it and would again.
			default:
				// Newest first, so the earliest attempt is kept.
				failed[d.GUID] = d
			}
		}

		if done || next == "" {
			break
		}

		if page == redeliverMaxPages {
			slog.Warn("redeliverer: too many deliveries, older ones were not checked",
				"pages", page, "cutoff", cutoff)
			break
		}

		cursor = next
	}

	for guid := range delivered {
		delete(r.pending, guid)
	}

	for guid, d := range failed {
		if delivered[guid] || r.pending[guid] != nil {
			continue
		}

		r.pending[guid] = &pendingDelivery{id: d.ID, guid: guid, deliveredAt: d.DeliveredAt, next: now}
	}

	return nil
}

// redeliverDue requests every pending delivery whose backoff passed,
// oldest first. An entry stays until a scan sees it succeed.
func (r *Redeliverer) redeliverDue(ctx context.Context, now time.Time) {
	var due []*pendingDelivery
	for guid, p := range r.pending {
		if now.Sub(p.deliveredAt) >= redeliverMaxAge {
			slog.Warn("redeliverer: giving up on a delivery", "delivery", guid, "attempts", p.attempts)
			delete(r.pending, guid)
			continue
		}

		if !p.next.After(now) {
			due = append(due, p)
		}
	}

	slices.SortFunc(due, func(a, b *pendingDelivery) int {
		return cmp.Or(a.deliveredAt.Compare(b.deliveredAt), cmp.Compare(a.id, b.id))
	})
	if len(due) > redeliverBatch {
		due = due[:redeliverBatch]
	}

	for _, p := range due {
		if ctx.Err() != nil {
			return
		}

		err := r.gh.RedeliverHook(ctx, p.id)
		if apiErr, ok := errors.AsType[*ghapp.APIError](err); ok && apiErr.StatusCode == http.StatusNotFound {
			slog.Warn("redeliverer: delivery no longer on GitHub", "delivery", p.guid)
			delete(r.pending, p.guid)
			continue
		}

		p.attempts++
		p.next = now.Add(redeliverBackoff(p.attempts))
		if err != nil {
			slog.Warn("redeliverer: request failed", "delivery", p.guid, "err", err)
			continue
		}

		slog.Info("redeliverer: asked github to redeliver",
			"delivery", p.guid, "delivered_at", p.deliveredAt, "attempts", p.attempts)
	}
}

// redeliverBackoff doubles from one interval up to half an hour.
func redeliverBackoff(attempts int) time.Duration {
	return min(RedeliverInterval<<min(attempts-1, 4), 30*time.Minute)
}

// loadSince returns where the previous process left off.
func (r *Redeliverer) loadSince(ctx context.Context, now time.Time) (time.Time, error) {
	s, err := r.Runtime.Store.Settings.Get(ctx, settingsmodel.KeyWebhookScanSince)
	if err != nil {
		return time.Time{}, fmt.Errorf("load scan position: %w", err)
	}

	if s == nil {
		return now.Add(-redeliverFirstLookback), nil
	}

	t, err := time.Parse(time.RFC3339Nano, s.Value)
	if err != nil {
		slog.Warn("redeliverer: bad scan position, starting over", "value", s.Value)

		return now.Add(-redeliverFirstLookback), nil
	}

	return t, nil
}

// saveSince records the scan position, held back by the oldest pending
// delivery because pending itself does not survive a restart.
func (r *Redeliverer) saveSince(ctx context.Context, now time.Time) error {
	since := now
	for _, p := range r.pending {
		if p.deliveredAt.Before(since) {
			since = p.deliveredAt
		}
	}

	if err := r.Runtime.Store.Settings.Put(ctx, settingsmodel.KeyWebhookScanSince,
		since.UTC().Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("save scan position: %w", err)
	}

	return nil
}
