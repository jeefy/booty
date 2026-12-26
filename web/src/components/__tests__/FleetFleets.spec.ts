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

  it('shows a blocked rollback and sends the typed override', async () => {
    const bodies: Array<Record<string, unknown>> = []
    const blocked = {
      image: 'quay.io/os:bad',
      state: 'done',
      startedAt: '2026-12-01T00:00:00Z',
      vulnerabilities: { counts: { CRITICAL: 1 }, total: 1 },
      signature: { checked: false, verified: false },
      decision: { blocked: true, reasons: ['1 vulnerabilities at or above CRITICAL'] },
      policy: {}
    }
    mockFetch((url, init) => {
      if (url === '/api/fleet/fleets')
        return jsonResponse({ items: [{ metadata: { name: 'bluefin' }, spec: {} }] })
      if (url === '/api/fleet/fleets/bluefin') return jsonResponse(detail)
      if (url === '/api/fleet/fleets/bluefin/templateversions')
        return jsonResponse({
          items: [
            { metadata: { name: 'v2' }, spec: { fleet: 'bluefin' } },
            { metadata: { name: 'v1' }, spec: { fleet: 'bluefin' } }
          ]
        })
      if (url === '/api/fleet/fleets/bluefin/rollback') {
        const b = requestBody(init) as Record<string, unknown>
        bodies.push(b)
        if (!b.imageCheckOverride)
          return jsonResponse({ error: 'image blocked', imageCheck: blocked }, 409)
        return jsonResponse({
          mode: 'patch',
          gitops: { resourceSync: 'rs', patch: 'x', message: 'm' }
        })
      }
      return jsonResponse({}, 404)
    })
    const w = mount(FleetFleets)
    await flushPromises()
    await w.find('[data-test="fleet-row"] button').trigger('click')
    await flushPromises()
    await w.find('[data-test="fleet-confirm"]').setValue('bluefin')
    await w.find('[data-test="fleet-rollback-to"]').setValue('v1')
    await w.find('[data-test="fleet-rollback"]').trigger('click')
    await flushPromises()
    expect(w.find('[data-test="image-check"]').exists()).toBe(true)
    await w.find('[data-test="fleet-rollout-override-input"]').setValue('quay.io/os:bad')
    await w.find('[data-test="fleet-rollback"]').trigger('click')
    await flushPromises()
    expect(bodies[1]).toEqual({
      confirm: 'bluefin',
      templateVersion: 'v1',
      imageCheckOverride: 'quay.io/os:bad'
    })
  })
})
