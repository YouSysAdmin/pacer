// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

// Package settings models the pacer-managed key-value config that
// lives in the database (as opposed to YAML-frozen config in
// env.Config). Today this is just the bootstrap API token. Future
// single-row settings live alongside under different keys.
package settings

import "time"

// KeyBootstrapAPIToken is the secret the bootstrap script presents in
// `Authorization: Bearer <token>` when calling /api/runner/bootstrap.
// Auto-generated on first pacer start. Rotatable via the Settings UI.
const KeyBootstrapAPIToken = "bootstrap_api_token"

// KeyAuditRetentionDays / KeyWebhookRetentionDays are operator
// overrides for the YAML retention.audit_days / retention.webhook_days
// defaults. Stored as decimal strings ("90"). The pruner reads them
// on every tick so a Settings UI change takes effect at the next
// daily sweep without a process restart. Missing key = use YAML
// default. A malformed value logs a warning and falls back too.
const (
	KeyAuditRetentionDays   = "audit_retention_days"
	KeyWebhookRetentionDays = "webhook_retention_days"

	// KeyJobLogRetentionDays bounds how long a failed job's captured
	// bootstrap log is kept. Clearing the log leaves the job row
	// intact, so stats keep their history.
	KeyJobLogRetentionDays = "job_log_retention_days"
)

// KeyWebhookScanSince is the RFC3339 time up to which every failed
// webhook delivery is known to be settled.
const KeyWebhookScanSince = "webhook_scan_since"

// Setting is one row in the settings table. Value is opaque to the
// store (semantics live in callers).
type Setting struct {
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	UpdatedAt time.Time `json:"updated_at"`
}
