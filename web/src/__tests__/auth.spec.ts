import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { _resetAuthForTests, installFetchAuth, useAuth } from '@/composables/useAuth'

describe('useAuth', () => {
  const realFetch = window.fetch
  let seen: RequestInit | undefined
  beforeEach(() => {
    seen = undefined
    window.fetch = vi.fn(async (_i: RequestInfo | URL, init?: RequestInit) => {
      seen = init
      return new Response('{}', { status: 200 })
    }) as typeof fetch
    installFetchAuth()
  })
  afterEach(() => {
    window.fetch = realFetch
    _resetAuthForTests()
  })

  it('adds the CSRF header to same-origin mutations only', async () => {
    _resetAuthForTests({ mode: 'oidc', authenticated: true, csrfToken: 'tok' })
    await fetch('/hosts', { method: 'POST' })
    expect(new Headers(seen?.headers).get('X-CSRF-Token')).toBe('tok')
    await fetch('/hosts')
    expect(new Headers(seen?.headers).get('X-CSRF-Token')).toBeNull()
  })

  it('derives role permissions', () => {
    _resetAuthForTests({
      mode: 'oidc',
      authenticated: true,
      identity: { username: 'v', role: 'viewer', method: 'session' }
    })
    const a = useAuth()
    expect(a.canOperate.value).toBe(false)
    _resetAuthForTests({ mode: 'none', authenticated: true })
    expect(a.isAdmin.value).toBe(true)
  })

  it('treats an unknown auth state as viewer', () => {
    _resetAuthForTests()
    const a = useAuth()
    expect(a.role.value).toBe('viewer')
  })

  it('does not send the CSRF token to a look-alike origin', async () => {
    _resetAuthForTests({ mode: 'oidc', authenticated: true, csrfToken: 'tok' })
    await fetch(window.location.origin + '.evil.example/x', { method: 'POST' })
    expect(new Headers(seen?.headers).get('X-CSRF-Token')).toBeNull()
  })
})
