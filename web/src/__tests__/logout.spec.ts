import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter } from 'vue-router'
import App from '@/App.vue'
import * as useAuthModule from '@/composables/useAuth'
import { _resetAuthForTests, installFetchAuth, loadAuth } from '@/composables/useAuth'
import { flushPromises, jsonResponse } from './helpers'

// A2: Log out ends Booty's session with POST /auth/logout and lands on a
// page that does not start a new login (D-A2).
describe('log out', () => {
  const realFetch = window.fetch
  let calls: { url: string; init?: RequestInit }[]
  let me: useAuthModule.AuthMe
  let logoutStatus: number

  beforeEach(() => {
    calls = []
    me = { mode: 'oidc', authenticated: false }
    logoutStatus = 204
    window.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
      calls.push({ url, init })
      if (url === '/auth/logout') return new Response(null, { status: logoutStatus })
      if (url === '/auth/me') return jsonResponse(me)
      return jsonResponse({ error: 'authentication required' }, 401)
    }) as typeof fetch
    installFetchAuth()
  })
  afterEach(() => {
    window.fetch = realFetch
    _resetAuthForTests()
    window.history.replaceState({}, '', '/')
    vi.restoreAllMocks()
  })

  async function mountApp() {
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/', component: { template: '<p class="home">home</p>' } }]
    })
    await router.push('/')
    return mount(App, { global: { plugins: [router] } })
  }

  it('Log out POSTs /auth/logout with the CSRF token', async () => {
    _resetAuthForTests({
      mode: 'oidc',
      authenticated: true,
      csrfToken: 'tok',
      identity: { username: 'a', role: 'admin', method: 'session' }
    })
    const wrapper = await mountApp()
    const control = wrapper
      .findAll('.user-menu a, .user-menu button')
      .find((el) => el.text() === 'Log out')
    expect(control, 'no Log out control in the user menu').toBeDefined()
    const assign = vi.spyOn(useAuthModule.browser, 'assign').mockImplementation(() => {})
    ;(control!.element as HTMLElement).click()
    const post = calls.find((c) => c.url === '/auth/logout')
    expect(post?.init?.method, 'Log out sent no POST /auth/logout').toBe('POST')
    expect(new Headers(post?.init?.headers).get('X-CSRF-Token')).toBe('tok')
    await flushPromises()
    expect(assign).toHaveBeenCalledWith(useAuthModule.LOGGED_OUT_URL)
  })

  it('shows the error and stays when the server refuses Log out', async () => {
    logoutStatus = 403
    _resetAuthForTests({
      mode: 'oidc',
      authenticated: true,
      csrfToken: 'tok',
      identity: { username: 'a', role: 'admin', method: 'session' }
    })
    const wrapper = await mountApp()
    const control = wrapper
      .findAll('.user-menu a, .user-menu button')
      .find((el) => el.text() === 'Log out')
    expect(control, 'no Log out control in the user menu').toBeDefined()
    const assign = vi.spyOn(useAuthModule.browser, 'assign').mockImplementation(() => {})
    ;(control!.element as HTMLElement).click()
    await flushPromises()
    expect(wrapper.find('[role="alert"]').text()).toBe('Log out failed (HTTP 403)')
    expect(assign).not.toHaveBeenCalled()
  })

  it('keeps Log out outside the role-gated main, so role none can log out', async () => {
    _resetAuthForTests({
      mode: 'oidc',
      authenticated: true,
      identity: { username: 'n', role: 'none', method: 'session' }
    })
    const wrapper = await mountApp()
    expect(wrapper.find('.user-menu').text()).toContain('Log out')
    expect(wrapper.find('main .user-menu').exists()).toBe(false)
  })

  it('does not start a login on the logged-out page', async () => {
    const assign = vi.spyOn(useAuthModule.browser, 'assign').mockImplementation(() => {})
    window.history.replaceState({}, '', useAuthModule.LOGGED_OUT_URL)
    await loadAuth()
    await fetch('/hosts')
    expect(assign).not.toHaveBeenCalled()
    window.history.replaceState({}, '', '/ui/')
    await loadAuth()
    expect(assign).toHaveBeenCalledWith('/auth/login?return=%2Fui%2F')
  })

  it('sends a signed-in user on the logged-out URL to login on a 401', async () => {
    const assign = vi.spyOn(useAuthModule.browser, 'assign').mockImplementation(() => {})
    window.history.replaceState({}, '', '/ui/?loggedOut=1#/hosts')
    _resetAuthForTests({
      mode: 'oidc',
      authenticated: true,
      identity: { username: 'a', role: 'admin', method: 'session' }
    })
    await fetch('/hosts')
    expect(assign).toHaveBeenCalledWith(useAuthModule.loginURL())
  })

  it('shows Log in again on the logged-out page', async () => {
    vi.spyOn(useAuthModule.browser, 'assign').mockImplementation(() => {})
    window.history.replaceState({}, '', useAuthModule.LOGGED_OUT_URL)
    _resetAuthForTests(me)
    const wrapper = await mountApp()
    expect(wrapper.text()).toContain('Logged out.')
    expect(wrapper.find('a[href="/auth/login?return=%2Fui%2F"]').text()).toBe('Log in again')
    expect(wrapper.find('.home').exists()).toBe(false)
  })
})
