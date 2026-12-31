// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

import { afterEach, describe, expect, it, vi } from 'vitest'
import { opensRow } from './rowClick'

function selected(text: string) {
  vi.spyOn(window, 'getSelection').mockReturnValue({ toString: () => text } as Selection)
}

describe('opensRow', () => {
  afterEach(() => vi.restoreAllMocks())

  it('opens on a plain click', () => {
    selected('')
    expect(opensRow(new MouseEvent('click', { detail: 1 }))).toBe(true)
  })

  it('ignores the click that ends a text selection', () => {
    selected('i-0abc')
    expect(opensRow(new MouseEvent('click', { detail: 1 }))).toBe(false)
  })

  it('opens from the keyboard whatever is selected', () => {
    selected('i-0abc')
    expect(opensRow(new MouseEvent('click', { detail: 0 }))).toBe(true)
  })
})
