import { describe, expect, it, vi, afterEach } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import FleetCard from '../FleetCard.vue'

afterEach(() => vi.unstubAllGlobals())

function stub(body: unknown) {
  vi.stubGlobal(
    'fetch',
    vi.fn(
      async () =>
        new Response(JSON.stringify(body), {
          status: 200,
          headers: { 'Content-Type': 'application/json' }
        })
    )
  )
}

describe('FleetCard', () => {
  it('is hidden while the addon is off', async () => {
    stub({ enabled: false })
    const w = mount(FleetCard)
    await flushPromises()
    expect(w.find('[data-testid="fleet-card"]').exists()).toBe(false)
  })
  it('shows version, devices and errors', async () => {
    stub({
      enabled: true,
      apiURL: 'https://api.fleet.lan',
      version: 'v1.4.1',
      devices: 3,
      error: ''
    })
    const w = mount(FleetCard)
    await flushPromises()
    expect(w.get('[data-testid="fleet-version"]').text()).toBe('v1.4.1')
    expect(w.get('[data-testid="fleet-devices"]').text()).toBe('3')
    expect(w.find('[data-testid="fleet-error"]').exists()).toBe(false)
  })
})
