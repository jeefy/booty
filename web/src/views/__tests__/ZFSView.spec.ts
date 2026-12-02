import { afterEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import ZFSView from '@/views/ZFSView.vue'
import { jsonResponse, mockFetch, requestBody } from '@/__tests__/helpers'

enableAutoUnmount(afterEach)
afterEach(() => {
  vi.unstubAllGlobals()
})

const preview = {
  kind: 'ZFSJob',
  name: '',
  node: 'n1',
  cli: 'zpool scrub tank',
  findings: [{ severity: 'Warn', code: 'X', message: 'careful' }],
  blocked: false,
  destructive: false,
  confirmName: 'tank',
  exists: false,
  manifest: ''
}

describe('ZFSView', () => {
  it('lists pools and requires typed confirmation before creating a job', async () => {
    let jobBody: Record<string, unknown> | null = null
    mockFetch((url, init) => {
      if (url === '/api/zfs/pools') {
        return jsonResponse({
          items: [
            {
              metadata: { name: 'tank' },
              spec: { nodeName: 'n1', poolName: 'tank' },
              status: { health: 'ONLINE', sizeBytes: 100, allocBytes: 50 }
            }
          ]
        })
      }
      if (url.startsWith('/api/zfs/') && !init?.method) return jsonResponse({ items: [] })
      if (url === '/api/zfs/preview') return jsonResponse(preview)
      if (url === '/api/zfs/jobs') {
        jobBody = requestBody<Record<string, unknown>>(init)
        return jsonResponse({ namespace: 'booty-zfs', name: 'pool-scrub-abc', preview }, 201)
      }
      return jsonResponse({}, 404)
    })
    const w = mount(ZFSView)
    await flushPromises()
    expect(w.find('[data-test="zfs-pool"]').text()).toContain('tank')
    expect(w.text()).toContain('50%')

    await w.find('[data-test="zfs-pool"] button').trigger('click')
    await flushPromises()
    expect(w.find('[data-test="zfs-cli"]').text()).toBe('zpool scrub tank')
    expect(w.find('[data-test="zfs-warn"]').text()).toContain('careful')
    const btn = w.find('[data-test="zfs-confirm"]')
    expect(btn.attributes('disabled')).toBeDefined()
    await w.find('[data-test="zfs-confirm-input"]').setValue('tan')
    expect(btn.attributes('disabled')).toBeDefined()
    await w.find('[data-test="zfs-confirm-input"]').setValue('tank')
    expect(btn.attributes('disabled')).toBeUndefined()
    await btn.trigger('click')
    await flushPromises()
    expect(jobBody).toMatchObject({
      action: 'pool.scrub',
      targetRef: { kind: 'ZFSPool', name: 'tank' },
      confirm: 'tank'
    })
    expect(w.find('[data-test="zfs-notice"]').text()).toContain('pool-scrub-abc')
  })

  it('hides the confirm control for blocked previews', async () => {
    mockFetch((url) => {
      if (url === '/api/zfs/preview') {
        return jsonResponse({
          ...preview,
          blocked: true,
          findings: [{ severity: 'Block', code: 'B', message: 'no' }]
        })
      }
      return jsonResponse({ items: [] })
    })
    const w = mount(ZFSView)
    await flushPromises()
    await w.find('[data-test="tab-datasets"]').trigger('click')
    await w.find('[data-test="zfs-editor"]').setValue('{"kind":"ZFSPool","metadata":{"name":"p"}}')
    await w.find('[data-test="zfs-editor-preview"]').trigger('click')
    await flushPromises()
    expect(w.find('[data-test="zfs-block"]').exists()).toBe(true)
    expect(w.find('[data-test="zfs-confirm"]').exists()).toBe(false)
  })
})
