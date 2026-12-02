import { afterEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import FleetFleets from '@/components/FleetFleets.vue'
import { jsonResponse, mockFetch, requestBody } from '@/__tests__/helpers'

enableAutoUnmount(afterEach)
afterEach(() => vi.unstubAllGlobals())

const detail = {
  fleet: {
    metadata: { name: 'bluefin', owner: 'ResourceSync/rs' },
    spec: { template: { spec: {} } }
  },
  managedBy: 'rs',
  rollout: {
    state: 'Suspended',
    templateVersion: 'v2',
    approved: false,
    devices: 2,
    upToDate: 1,
    canResume: true,
    batches: [
      {
        index: 0,
        name: 'batch 1',
        selector: 'ring=canary',
        successThreshold: '90%',
        state: 'Suspended',
        matching: 2,
        selected: 2,
        updated: 1
      }
    ]
  }
}

describe('FleetFleets', () => {
  it('shows batches and returns a GitOps patch on rollback', async () => {
    let body: Record<string, unknown> | null = null
    mockFetch((url, init) => {
      if (url === '/api/fleet/fleets')
        return jsonResponse({
          items: [{ metadata: { name: 'bluefin' }, spec: {}, managedBy: 'rs' }]
        })
      if (url === '/api/fleet/fleets/bluefin') return jsonResponse(detail)
      if (url === '/api/fleet/fleets/bluefin/templateversions')
        return jsonResponse({
          items: [
            { metadata: { name: 'v2' }, spec: { fleet: 'bluefin' } },
            { metadata: { name: 'v1' }, spec: { fleet: 'bluefin' } }
          ]
        })
      if (url === '/api/fleet/fleets/bluefin/rollback') {
        body = requestBody(init)
        return jsonResponse({
          mode: 'patch',
          gitops: { resourceSync: 'rs', patch: 'spec: {}\n', message: 'commit this' }
        })
      }
      return jsonResponse({}, 404)
    })
    const w = mount(FleetFleets)
    await flushPromises()
    await w.find('[data-test="fleet-row"] button').trigger('click')
    await flushPromises()
    expect(w.find('[data-test="fleet-batch"]').text()).toContain('Suspended')
    expect(w.find('[data-test="fleet-rollback"]').attributes('disabled')).toBeDefined()
    await w.find('[data-test="fleet-confirm"]').setValue('bluefin')
    await w.find('[data-test="fleet-rollback-to"]').setValue('v1')
    await w.find('[data-test="fleet-rollback"]').trigger('click')
    await flushPromises()
    expect(body).toEqual({ confirm: 'bluefin', templateVersion: 'v1' })
    expect(w.find('[data-test="fleets-gitops"]').text()).toContain('commit this')
  })
})
