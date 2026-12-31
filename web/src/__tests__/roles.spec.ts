import { afterEach, describe, expect, it } from 'vitest'
import { _resetAuthForTests, useAuth } from '@/composables/useAuth'

// Every action in every view and component must declare the role it needs
// with data-requires; App.vue hides the ones above the user's role.
const sources = import.meta.glob(['../views/*.vue', '../components/*.vue', '../App.vue'], {
  query: '?raw',
  import: 'default',
  eager: true
}) as Record<string, string>

const ROLES = new Set(['viewer', 'operator', 'admin'])
// Handlers whose name says they change state; a button calling one may not
// be marked viewer.
const MUTATING =
  /(?<![\w'])(save|delete|remove|uninstall|install|start|toggle(?:Simple|Rule)|send|clear|set[A-Z]|mint|run(?:Bootstrap)|promote|register|silence|confirm|edit|open(?:Install|Edit|Secrets|NewReceiver|Promote|Storage)|scrub|addSecretRow|emit\('confirm')/

function tags(src: string, tag: string): string[] {
  const template = src.slice(src.indexOf('<template>'))
  return [...template.matchAll(new RegExp(`<${tag}\\b[^>]*>`, 'gs'))].map((m) =>
    m[0].replace(/\s+/g, ' ')
  )
}

describe('role-gated actions', () => {
  afterEach(() => _resetAuthForTests())

  it('found the views', () => {
    const names = Object.keys(sources).join(' ')
    for (const v of ['AppsView', 'AlertsView', 'HomeView', 'HostsView', 'ZFSView', 'ConfigView']) {
      expect(names).toContain(v)
    }
  })

  for (const [file, src] of Object.entries(sources)) {
    it(`${file}: every button declares data-requires`, () => {
      for (const b of tags(src, 'button')) {
        const role = /data-requires="(\w+)"/.exec(b)?.[1]
        expect(role, b).toBeDefined()
        expect(ROLES.has(role!), b).toBe(true)
        const handler = /@click(?:\.\w+)*="([^"]*)"/.exec(b)?.[1] ?? ''
        // Submits save something, except read-only searches.
        if (b.includes('type="submit"') && !b.includes('search-btn')) {
          expect(role, `submit ${b}`).not.toBe('viewer')
        }
        if (MUTATING.test(handler)) {
          expect(role, `mutating ${b}`).not.toBe('viewer')
        }
      }
    })

    it(`${file}: inputs with change handlers declare data-requires`, () => {
      for (const el of [...tags(src, 'input'), ...tags(src, 'select')]) {
        const handler = /@change="([^"]*)"/.exec(el)?.[1] ?? ''
        if (MUTATING.test(handler)) {
          expect(el).toMatch(/data-requires="(operator|admin)"/)
        }
      }
    })
  }

  it('App.vue hides actions above the role', () => {
    const app = sources['../App.vue']!
    expect(app).toContain(':class="roleClass"')
    expect(app).toContain(".booty-role-viewer [data-requires='operator']")
    expect(app).toContain(".booty-role-operator [data-requires='admin']")
    expect(app).toContain(".booty-role-none [data-requires='operator']")
    expect(app).toContain(".booty-role-none [data-requires='admin']")
  })

  it('App.vue hides operator and admin actions from role none', () => {
    // App.vue's unscoped <style> block holds the role rules.
    const css = /<style>([\s\S]*?)<\/style>/.exec(sources['../App.vue']!)?.[1]
    expect(css).toBeDefined()
    const style = document.createElement('style')
    style.textContent = css!
    document.head.appendChild(style)
    document.body.innerHTML = `
      <main class="booty-role-none">
        <button data-requires="operator">o</button>
        <button data-requires="admin">a</button>
        <button data-requires="viewer">v</button>
        <input data-requires="operator" type="checkbox">
        <input data-requires="admin" type="checkbox">
        <input type="text">
      </main>
      <main class="booty-role-viewer"><button data-requires="operator">v</button></main>`
    try {
      const none = document.querySelector('.booty-role-none')!
      for (const b of none.querySelectorAll(
        'button[data-requires=operator], button[data-requires=admin]'
      )) {
        expect(getComputedStyle(b).display, b.outerHTML).toBe('none')
      }
      // Inputs stay displayed: those above the role are made inert instead.
      for (const input of none.querySelectorAll('input')) {
        expect(getComputedStyle(input).display, input.outerHTML).not.toBe('none')
      }
      expect(
        getComputedStyle(none.querySelector('input[data-requires=operator]')!).pointerEvents
      ).toBe('none')
      expect(
        getComputedStyle(none.querySelector('input[data-requires=admin]')!).pointerEvents
      ).toBe('none')
      // A viewer action stays visible to role none.
      expect(getComputedStyle(none.querySelector('[data-requires=viewer]')!).display).not.toBe(
        'none'
      )
      // Control: the viewer rule applies in this DOM too.
      expect(getComputedStyle(document.querySelector('.booty-role-viewer button')!).display).toBe(
        'none'
      )
    } finally {
      style.remove()
      document.body.innerHTML = ''
    }
  })

  it('roleClass follows the identity', () => {
    const { roleClass } = useAuth()
    _resetAuthForTests({
      mode: 'oidc',
      authenticated: true,
      identity: { username: 'v', role: 'viewer', method: 'session' }
    })
    expect(roleClass.value).toBe('booty-role-viewer')
    _resetAuthForTests({
      mode: 'oidc',
      authenticated: true,
      identity: { username: 'o', role: 'operator', method: 'session' }
    })
    expect(roleClass.value).toBe('booty-role-operator')
    _resetAuthForTests({
      mode: 'oidc',
      authenticated: true,
      identity: { username: 'n', role: 'none', method: 'session' }
    })
    expect(roleClass.value).toBe('booty-role-none')
    expect(useAuth().can('viewer')).toBe(false)
    _resetAuthForTests({ mode: 'none', authenticated: true })
    expect(roleClass.value).toBe('booty-role-admin')
  })
})
