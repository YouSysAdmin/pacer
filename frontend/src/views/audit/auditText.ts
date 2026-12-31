// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

// How an audit entry reads as text: its outcome, the one-line summary
// and the expanded block.

export interface AuditEntry {
  id: string
  occurred_at: string
  action: string
  actor_email?: string
  actor_user_id?: string
  client_ip?: string
  request_id?: string
  target_type?: string
  target_id?: string
  detail?: string
}

// Control characters, line separators, and the marks that reorder text.
const UNPRINTABLE =
  /[\u0000-\u001f\u007f-\u009f\u061c\u200b-\u200f\u2028-\u202e\u2060-\u2069\ufeff]/g

/** Shows characters that would change the layout as escapes. */
export function printable(s: string): string {
  return s.replace(UNPRINTABLE, (c) => {
    if (c === '\n') return '\\n'
    if (c === '\r') return '\\r'
    if (c === '\t') return '\\t'
    return '\\u' + c.charCodeAt(0).toString(16).padStart(4, '0')
  })
}

// Class mapping kept in sync with the Go-side audit action taxonomy.
// Drives both the Outcome badge and the KPI failure count.
export function actionClass(a: string): 'crit' | 'warn' | 'ok' | 'info' {
  if (
    a.endsWith('.failed') ||
    a.endsWith('.reaped') ||
    a.endsWith('.exhausted') ||
    a.endsWith('.no_pool_match') ||
    a.endsWith('.identity_mismatch') ||
    a === 'auth.login_failed' ||
    a === 'auth.oidc.login_denied' ||
    a === 'auth.oidc.login_failed'
  ) {
    return 'crit'
  }
  if (a.endsWith('.retry') || a.endsWith('.cancelled')) return 'warn'
  if (
    a.endsWith('.completed') ||
    a.endsWith('.launched') ||
    a.endsWith('.registered') ||
    a.endsWith('.created') ||
    a.endsWith('.bound') ||
    a === 'auth.oidc.login_succeeded' ||
    a === 'auth.login_succeeded'
  ) {
    return 'ok'
  }
  return 'info'
}

export function outcomeLabel(a: string): string {
  if (a.endsWith('.cancelled')) return 'cancelled'
  const c = actionClass(a)
  return c === 'crit' ? 'fail' : c === 'warn' ? 'retry' : c === 'ok' ? 'ok' : 'info'
}

// Compact one-line summary of the detail JSON for the Event cell:
// a few key=value pairs, object values skipped, full JSON on expand.
export function eventSubline(e: AuditEntry): string {
  const parts: string[] = []
  if (e.detail) {
    try {
      const o = JSON.parse(e.detail) as Record<string, unknown>
      for (const [k, v] of Object.entries(o)) {
        if (v == null || v === '') continue
        let s: string
        if (Array.isArray(v)) {
          if (v.length === 0) continue
          s = v.join(',')
        } else if (typeof v === 'object') {
          continue
        } else {
          s = String(v)
        }
        if (s.length > 40) s = s.slice(0, 37) + '...'
        parts.push(`${k}=${s}`)
        if (parts.length >= 3) break
      }
    } catch {
      // detail wasn't JSON - fall through to the empty subline
    }
  }
  return printable(parts.join(' / '))
}

// Structured detail block, sectioned by # action / # actor / # target
// / # detail / # timestamp. Rendered in a pre so the columns line up.
//
// Values come from webhooks and login attempts, so each one is kept on
// its own line. Otherwise a branch name could add lines of its own.
export function buildEvtDetail(e: AuditEntry, targetName = ''): string {
  const lines: string[] = []
  lines.push('# action')
  lines.push(`${e.action}  outcome=${outcomeLabel(e.action)}`)
  lines.push('')
  lines.push('# actor')
  if (e.actor_email) lines.push('email      = ' + e.actor_email)
  if (e.actor_user_id) lines.push('user_id    = ' + e.actor_user_id)
  if (!e.actor_email && !e.actor_user_id) lines.push('--           system')
  if (e.client_ip) lines.push('ip         = ' + e.client_ip)
  if (e.request_id) lines.push('request_id = ' + e.request_id)
  if (e.target_type || e.target_id) {
    lines.push('')
    lines.push('# target')
    if (e.target_type) lines.push('type       = ' + e.target_type)
    if (e.target_id) lines.push('id         = ' + e.target_id)
    if (targetName) lines.push('name       = ' + targetName)
  }
  if (e.detail) {
    let parsed: Record<string, unknown> | null = null
    try {
      parsed = JSON.parse(e.detail) as Record<string, unknown>
    } catch {
      // detail wasn't JSON - fall through to the raw rendering
    }
    if (parsed && typeof parsed === 'object' && Object.keys(parsed).length > 0) {
      lines.push('')
      lines.push('# detail')
      for (const [k, v] of Object.entries(parsed)) {
        const padded = k.padEnd(12)
        let s: string
        if (v == null) s = 'null'
        else if (Array.isArray(v)) s = '[' + v.join(', ') + ']'
        else if (typeof v === 'object') s = JSON.stringify(v)
        else s = String(v)
        lines.push(padded + '= ' + s)
      }
    } else if (!parsed) {
      lines.push('')
      lines.push('# detail (raw)')
      lines.push(e.detail)
    }
  }
  lines.push('')
  lines.push('# timestamp')
  lines.push(e.occurred_at || '')
  return lines.map(printable).join('\n')
}
