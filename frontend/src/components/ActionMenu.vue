<script setup lang="ts">
// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

// The row actions of a table, folded into one button. The slot takes
// .action-menu-item buttons with role="menuitem".
//
// Teleported to body, because a table wrapper scrolls sideways and
// would clip the menu. Scrolling or resizing closes it.
import { nextTick, onBeforeUnmount, ref, watch } from 'vue'

withDefaults(defineProps<{ label?: string }>(), { label: 'Actions' })

const open = ref(false)
const trigger = ref<HTMLButtonElement | null>(null)
const sheet = ref<HTMLElement | null>(null)
const style = ref({ top: '0px', left: '0px' })
let placedAt = { x: 0, y: 0 }

// Right edges aligned, below the trigger, or above it when the menu
// would run off the bottom of the viewport.
function place() {
  const t = trigger.value?.getBoundingClientRect()
  const s = sheet.value?.getBoundingClientRect()
  if (!t || !s) return
  placedAt = { x: t.x, y: t.y }
  const top = t.bottom + 4 + s.height > window.innerHeight ? t.top - 4 - s.height : t.bottom + 4
  style.value = { top: `${top}px`, left: `${Math.max(8, t.right - s.width)}px` }
}

function close() {
  open.value = false
}

// A scroll event arrives after the scroll itself, so one can still be
// due when the menu opens. Only a trigger that moved closes it.
function onScroll() {
  const t = trigger.value?.getBoundingClientRect()
  if (!t || t.x !== placedAt.x || t.y !== placedAt.y) close()
}

function closeAndRefocus() {
  close()
  trigger.value?.focus({ preventScroll: true })
}

function onDocumentClick(e: MouseEvent) {
  const n = e.target as Node
  if (!trigger.value?.contains(n) && !sheet.value?.contains(n)) close()
}

function items(): HTMLElement[] {
  return [...(sheet.value?.querySelectorAll<HTMLElement>('[role="menuitem"]') ?? [])]
}

function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape' || e.key === 'Tab') return closeAndRefocus()
  if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return
  e.preventDefault()
  const all = items()
  const at = all.indexOf(document.activeElement as HTMLElement)
  const step = e.key === 'ArrowDown' ? 1 : -1
  all[(at + step + all.length) % all.length]?.focus({ preventScroll: true })
}

function unlisten() {
  document.removeEventListener('click', onDocumentClick, true)
  document.removeEventListener('keydown', onKey)
  window.removeEventListener('scroll', onScroll, true)
  window.removeEventListener('resize', close)
}

watch(open, async (is) => {
  if (!is) return unlisten()
  await nextTick()
  if (!sheet.value) return
  place()
  items()[0]?.focus({ preventScroll: true })
  document.addEventListener('click', onDocumentClick, true)
  document.addEventListener('keydown', onKey)
  window.addEventListener('scroll', onScroll, true)
  window.addEventListener('resize', close)
})

onBeforeUnmount(unlisten)
</script>

<template>
  <div class="action-menu-trigger">
    <button
      ref="trigger"
      type="button"
      class="btn btn-secondary btn-sm"
      :aria-expanded="open"
      aria-haspopup="menu"
      @click="open = !open"
    >
      {{ label }}
      <svg
        width="12"
        height="12"
        viewBox="0 0 16 16"
        fill="none"
        stroke="currentColor"
        stroke-width="1.5"
        stroke-linecap="round"
        stroke-linejoin="round"
        aria-hidden="true"
      >
        <path d="M4 6l4 4 4-4" />
      </svg>
    </button>

    <Teleport to="body">
      <div
        v-if="open"
        ref="sheet"
        class="action-menu"
        role="menu"
        :style="style"
        @click="closeAndRefocus"
      >
        <slot />
      </div>
    </Teleport>
  </div>
</template>
