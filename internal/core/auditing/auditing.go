// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

// Package auditing centralizes the construction + write of an
// audit_log entry from an HTTP handler. Every domain endpoint used to
// carry its own four-line `audit(c, action, targetID, detail)`
// method, varying only by a fixed TargetType constant. This package
// exposes a single helper so call sites read as:
//
//	auditing.PutCtx(c, h.Runtime.Store.Audit, audit.ActionXxxYyy,
//	                "project", p.ID, detail)
//
// Errors are logged at warn level rather than returned. The audit log
// is structurally important but not load-bearing for any caller -
// every handler that calls Put has already finished its real work,
// and a 500 over a missing log row would be worse than the row gap.
package auditing

import (
	"context"
	"encoding/json"
	"log/slog"
	"reflect"
	"slices"
	"time"

	"uuid"

	"github.com/gofiber/fiber/v2"

	"github.com/yousysadmin/pacer/internal/core/authenticator"
	"github.com/yousysadmin/pacer/internal/models/audit"
	"github.com/yousysadmin/pacer/internal/models/user"
)

// Store is the subset of audit-store behavior this package needs.
// Kept narrow so the audit_log domain isn't pulled wholesale into
// every handler that wants to write a row.
type Store interface {
	Put(ctx context.Context, e *audit.Entry) error
}

// Put writes a single entry to the audit store. Errors are logged
// (warn level) but never returned - see package doc.
func Put(ctx context.Context, s Store, clientIP, action, targetType, targetID, detail string) {
	put(ctx, s, &audit.Entry{
		Action:     action,
		TargetType: targetType,
		TargetID:   targetID,
		Detail:     detail,
		ClientIP:   clientIP,
	})
}

// PutCtx is Put for a request: it takes the context, the client IP and
// the signed-in user from the *fiber.Ctx. With auth.disabled there is
// no user and the entry has no actor.
func PutCtx(c *fiber.Ctx, s Store, action, targetType, targetID, detail string) {
	e := &audit.Entry{
		Action:     action,
		TargetType: targetType,
		TargetID:   targetID,
		Detail:     detail,
		ClientIP:   c.IP(),
	}
	if u, ok := c.Locals(authenticator.UserLocalKey).(*user.User); ok && u != nil {
		e.ActorEmail = u.Email
		e.ActorUserID = u.ID
	}

	put(c.UserContext(), s, e)
}

func put(ctx context.Context, s Store, e *audit.Entry) {
	e.ID = uuid.New().String()
	e.OccurredAt = time.Now().UTC()
	if err := s.Put(ctx, e); err != nil {
		slog.Warn("audit put failed",
			"action", e.Action,
			"target_type", e.TargetType,
			"target_id", e.TargetID,
			"err", err,
		)
	}
}

// ChangedFields lists the JSON names of the fields that differ between
// two values of one struct type. Timestamps change on every save and are
// left out, as are the names in ignore.
func ChangedFields(before, after any, ignore ...string) []string {
	a, b := jsonFields(before), jsonFields(after)
	changed := []string{}
	for k := range b {
		if !reflect.DeepEqual(a[k], b[k]) && !(isEmpty(a[k]) && isEmpty(b[k])) {
			changed = append(changed, k)
		}
	}

	for k := range a {
		if _, ok := b[k]; !ok && !isEmpty(a[k]) {
			changed = append(changed, k)
		}
	}

	changed = slices.DeleteFunc(changed, func(k string) bool {
		return k == "created_at" || k == "updated_at" || slices.Contains(ignore, k)
	})
	slices.Sort(changed)

	return changed
}

func jsonFields(v any) map[string]any {
	b, _ := json.Marshal(v)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)

	return m
}

// isEmpty is true for the forms a missing list or map can take.
func isEmpty(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	default:
		return false
	}
}
