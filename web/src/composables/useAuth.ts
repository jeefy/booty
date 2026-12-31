import { computed, ref } from 'vue'

/** 'none' is a signed-in user no role mapping matched (the server answers 403). */
export type Role = 'none' | 'viewer' | 'operator' | 'admin'

export interface AuthIdentity {
  username: string
  email?: string
  groups?: string[]
  role: Role
  method: string
}

export interface AuthMe {
  mode: string
  authenticated: boolean
  identity?: AuthIdentity
  csrfToken?: string
}

const RANK: Record<Role, number> = { none: -1, viewer: 0, operator: 1, admin: 2 }
const me = ref<AuthMe | null>(null)
let csrfToken = ''

const MUTATING = new Set(['POST', 'PUT', 'PATCH', 'DELETE'])

export function readCookie(name: string): string {
  for (const part of document.cookie.split(';')) {
    const [k, ...v] = part.trim().split('=')
    if (k === name) return decodeURIComponent(v.join('='))
  }
  return ''
}

/** The CSRF token (cookie, else the one /auth/me returned). */
export function currentCSRF(): string {
  return readCookie('booty_csrf') || csrfToken
}

export function loginURL(): string {
  const ret = window.location.pathname + window.location.search + window.location.hash
  return `/auth/login?return=${encodeURIComponent(ret)}`
}

/** Where Log out lands. That page does not start a new login, so an IdP
 * that signs users in again silently cannot undo the logout. */
export const LOGGED_OUT_URL = '/ui/?loggedOut=1'

/** The login link of the logged-out page; it returns to the UI's home. */
export const LOGIN_AGAIN_URL = `/auth/login?return=${encodeURIComponent('/ui/')}`

/** Whether this is the page Log out lands on (LOGGED_OUT_URL). */
export function onLoggedOutPage(): boolean {
  return new URLSearchParams(window.location.search).has('loggedOut')
}

/** Page navigation, a seam for tests (jsdom cannot navigate). */
export const browser = {
  assign(url: string): void {
    window.location.assign(url)
  }
}

/** Wraps window.fetch: adds X-CSRF-Token to same-origin mutations and
 * sends the browser to the login page on a 401, except on the logged-out
 * page while signed out. */
export function installFetchAuth(): void {
  const orig = window.fetch.bind(window)
  window.fetch = async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = (init?.method ?? (input instanceof Request ? input.method : 'GET')).toUpperCase()
    const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
    let sameOrigin = false
    try {
      sameOrigin = new URL(url, window.location.href).origin === window.location.origin
    } catch {
      sameOrigin = false
    }
    if (sameOrigin && MUTATING.has(method)) {
      const token = readCookie('booty_csrf') || csrfToken
      if (token) {
        const headers = new Headers(
          init?.headers ?? (input instanceof Request ? input.headers : undefined)
        )
        headers.set('X-CSRF-Token', token)
        init = { ...init, headers }
      }
    }
    const res = await orig(input, init)
    if (
      res.status === 401 &&
      sameOrigin &&
      !url.includes('/auth/') &&
      me.value?.mode === 'oidc' &&
      !(onLoggedOutPage() && !me.value?.authenticated)
    ) {
      browser.assign(loginURL())
    }
    return res
  }
}

export async function loadAuth(): Promise<AuthMe | null> {
  try {
    const res = await fetch('/auth/me', { headers: { Accept: 'application/json' } })
    if (!res.ok) return null
    me.value = (await res.json()) as AuthMe
    csrfToken = me.value.csrfToken ?? ''
    if (me.value.mode === 'oidc' && !me.value.authenticated && !onLoggedOutPage()) {
      browser.assign(loginURL())
    }
  } catch {
    me.value = null
  }
  return me.value
}

/** Ends Booty's session (installFetchAuth adds the CSRF header) and goes to
 * the logged-out page. It does not end the IdP's own session. Returns an
 * error message when the server refuses. */
export async function logout(): Promise<string> {
  try {
    const res = await fetch('/auth/logout', { method: 'POST' })
    if (!res.ok) return `Log out failed (HTTP ${res.status})`
  } catch (e) {
    return `Log out failed: ${String(e)}`
  }
  browser.assign(LOGGED_OUT_URL)
  return ''
}

export function useAuth() {
  const role = computed<Role>(
    // Least privilege until /auth/me answers (or when it fails): the server
    // enforces roles anyway, but the UI must not flash admin controls.
    () => me.value?.identity?.role ?? (me.value && me.value.mode !== 'oidc' ? 'admin' : 'viewer')
  )
  const can = (needed: Role) => RANK[role.value] >= RANK[needed]
  return {
    me,
    role,
    can,
    canOperate: computed(() => can('operator')),
    isAdmin: computed(() => can('admin')),
    /** Class for the layout root; App.vue's CSS hides [data-requires] actions above it. */
    roleClass: computed(() => `booty-role-${role.value}`),
    authEnabled: computed(() => me.value?.mode === 'oidc')
  }
}

export function _resetAuthForTests(value: AuthMe | null = null): void {
  me.value = value
  csrfToken = value?.csrfToken ?? ''
}
