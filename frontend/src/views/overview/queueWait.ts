// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

/** GET /api/stats/queue. Jobs GitHub has not started yet. */
export interface QueueSnapshot {
  waiting: number
  oldest: { repo_full_name: string; wait_seconds: number } | null
}

/** The longest wait as a short duration, or '-' when nothing waits. */
export function waitValue(q: QueueSnapshot | null): string {
  if (!q?.oldest) return '-'
  const minutes = Math.floor(q.oldest.wait_seconds / 60)
  if (minutes < 1) return '<1m'
  if (minutes < 60) return `${minutes}m`
  return `${Math.floor(minutes / 60)}h ${minutes % 60}m`
}

export function waitSub(q: QueueSnapshot | null): string {
  if (!q) return ''
  return q.oldest ? q.oldest.repo_full_name : 'no job is waiting'
}
