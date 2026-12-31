// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

import { describe, expect, it } from 'vitest'
import { waitSub, waitValue } from './queueWait'

const waiting = (s: number) => ({ waiting: 1, oldest: { repo_full_name: 'o/r', wait_seconds: s } })

describe('queue wait tile', () => {
  it.each([
    [0, '<1m'],
    [59, '<1m'],
    [60, '1m'],
    [3599, '59m'],
    [3600, '1h 0m'],
    [90000, '25h 0m'],
  ])('%s s reads as %s', (seconds, want) => {
    expect(waitValue(waiting(seconds))).toBe(want)
    expect(waitSub(waiting(seconds))).toBe('o/r')
  })

  it('tells an empty queue from one not loaded yet', () => {
    expect(waitValue({ waiting: 0, oldest: null })).toBe('-')
    expect(waitSub({ waiting: 0, oldest: null })).toBe('no job is waiting')
    expect(waitValue(null)).toBe('-')
    expect(waitSub(null)).toBe('')
  })
})
