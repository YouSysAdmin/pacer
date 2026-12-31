// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

/**
 * Whether a click on a .row-clickable row should open it.
 *
 * Dragging across a row to copy an ID also ends in a click, so one that
 * leaves text selected does not count. Enter on a button inside the row
 * arrives with detail 0 and always does.
 */
export function opensRow(e: MouseEvent): boolean {
  return e.detail === 0 || !window.getSelection()?.toString()
}
