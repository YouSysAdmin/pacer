// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { auth } from '@/api'
import { useAuthStore } from './auth'

vi.mock('@/api', () => ({ auth: { me: vi.fn(), logout: vi.fn() } }))

describe('logout', () => {
  beforeEach(() => setActivePinia(createPinia()))

  it('forgets the user once the server ended the session', async () => {
    vi.mocked(auth.logout).mockResolvedValueOnce(null)
    const store = useAuthStore()
    store.user = { email: 'a@example.com' }
    await store.logout()
    expect(store.user).toBeNull()
  })

  it('keeps the user and reports when the server did not', async () => {
    vi.mocked(auth.logout).mockRejectedValueOnce(new Error('boom'))
    const store = useAuthStore()
    store.user = { email: 'a@example.com' }
    await expect(store.logout()).rejects.toThrow('boom')
    expect(store.user).toEqual({ email: 'a@example.com' })
  })
})
