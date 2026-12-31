// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

import { describe, expect, it } from 'vitest'
import { actionClass, buildEvtDetail, eventSubline, outcomeLabel, printable } from './auditText'

const entry = { id: '1', occurred_at: '2026-01-02T03:04:05Z', action: 'job.enqueued' }

describe('printable', () => {
  it('escapes what would change the layout', () => {
    expect(printable('a\nb\r\tc\u001b[2J\u202e\u2028')).toBe('a\\nb\\r\\tc\\u001b[2J\\u202e\\u2028')
  })
  it('leaves ordinary text alone', () => {
    expect(printable('Привіт, feature/x = 1')).toBe('Привіт, feature/x = 1')
  })
})

describe('buildEvtDetail', () => {
  it('lets no value start a line of its own', () => {
    const forged = 'x\n# actor\nemail      = root@example.com'
    const clean = buildEvtDetail({
      ...entry,
      actor_email: 'a',
      request_id: 'r',
      target_type: 'repo',
      target_id: 't',
      detail: JSON.stringify({ branch: 'b', labels: ['l'] }),
    })
    const got = buildEvtDetail(
      {
        ...entry,
        actor_email: forged,
        request_id: forged,
        target_type: 'repo',
        target_id: forged,
        detail: JSON.stringify({ branch: forged, labels: [forged] }),
      },
      '',
    )
    expect(got.split('\n').length).toBe(clean.split('\n').length)
    expect(got.split('\n').filter((l) => l === '# actor')).toHaveLength(1)
  })
  it('escapes a detail that is not JSON', () => {
    expect(buildEvtDetail({ ...entry, detail: 'a\nb' })).toContain('\na\\nb\n')
  })
  it('shows long keys whole', () => {
    const got = buildEvtDetail({ ...entry, detail: '{"old_webhook_days":7}' }, 'demo')
    expect(got).toContain('old_webhook_days= 7')
  })
})

describe('outcome', () => {
  it('classifies the actions', () => {
    expect(actionClass('job.identity_mismatch')).toBe('crit')
    expect(outcomeLabel('job.cancelled')).toBe('cancelled')
    expect(outcomeLabel('job.retry')).toBe('retry')
    expect(outcomeLabel('auth.login_succeeded')).toBe('ok')
  })
  it('summarises the detail on one line', () => {
    expect(eventSubline({ ...entry, detail: '{"a":"x\\ny","b":null,"c":[1,2]}' })).toBe(
      'a=x\\ny / c=1,2',
    )
    expect(eventSubline({ ...entry, detail: 'nope' })).toBe('')
  })
})
