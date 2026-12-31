import { afterEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import FleetView from '@/views/FleetView.vue'
import { jsonResponse, mockFetch, requestBody } from '@/__tests__/helpers'

enableAutoUnmount(afterEach)
afterEach(() => vi.unstubAllGlobals())

describe('FleetView', () => {
  it('approves a pending request with labels and a fleet', async () => {
    let body: Record<string, unknown> | null = null
    mockFetch((url, init) => {
      if (url.startsWith('/api/fleet/enrollmentrequests?'))
        return jsonResponse({
          items: [{ metadata: { name: 'dev1' }, spec: { labels: { hw: 'x' } }, state: 'Pending' }]
        })
      if (url === '/api/fleet/enrollmentrequests/dev1/approve') {
        body = requestBody(init)
        return jsonResponse({ approved: true })
      }
      if (url === '/api/fleet/fleets')
        return jsonResponse({ items: [{ metadata: { name: 'bluefin' }, spec: {} }] })
      if (url === '/api/fleet/devices')
        return jsonResponse({
          items: [
            {
              metadata: { name: 'ws1', labels: { ring: 'canary' } },
              status: { summary: { status: 'Online' }, updated: { status: 'UpToDate' } }
            }
          ]
        })
      return jsonResponse({}, 404)
    })
    const w = mount(FleetView)
    await flushPromises()
    expect(w.find('[data-test="fleet-er"]').text()).toContain('dev1')
    await w.find('[data-test="fleet-approve"]').trigger('click')
    await w.find('[data-test="fleet-target"]').setValue('bluefin')
    await w.find('[data-test="fleet-label-ring"]').setValue('canary')
    await w.find('[data-test="fleet-approve-form"]').trigger('submit')
    await flushPromises()
    expect(body).toEqual({ labels: { ring: 'canary' }, fleet: 'bluefin' })
    expect(w.find('[data-test="fleet-er"]').exists()).toBe(false)

    await w.find('[data-test="tab-devices"]').trigger('click')
    expect(w.find('[data-test="fleet-device"]').text()).toContain('Online')
    await w.find('[data-test="fleet-filter"]').setValue('ring=stable')
    expect(w.find('[data-test="fleet-device"]').exists()).toBe(false)
  })

  it('creates an enrollment bundle', async () => {
    mockFetch((url) => {
      if (url === '/api/fleet/enrollment-bundles')
        return jsonResponse({
          csrName: 'c',
          installCommand: 'curl -fsSL x | sudo sh',
          configYAML: 'a: b',
          ignition: '{}',
          qrPNG: 'AA=='
        })
      return jsonResponse({ items: [] })
    })
    const w = mount(FleetView)
    await flushPromises()
    await w.find('[data-test="tab-bundle"]').trigger('click')
    await w.find('form').trigger('submit')
    await flushPromises()
    expect(w.find('[data-test="fleet-install"]').text()).toContain('sudo sh')
  })
})
