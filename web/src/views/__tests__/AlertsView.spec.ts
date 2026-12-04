import { afterEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import AlertsView from '@/views/AlertsView.vue'
import { jsonResponse, mockFetch, requestBody } from '@/__tests__/helpers'

enableAutoUnmount(afterEach)
afterEach(() => {
  vi.unstubAllGlobals()
})

describe('AlertsView', () => {
  it('adds a Discord receiver, switches monitoring profile, and sends a test alert', async () => {
    let receivers: Array<Record<string, unknown>> = []
    let lastConfig: Record<string, unknown> | null = null
    let testCalled = false

    mockFetch((url, init) => {
      if (url === '/platform/status') {
        return jsonResponse({
          state: { mode: 'solo', cni: 'cilium', monitoring: 'lite', exposure: 'lan' }
        })
      }
      if (url === '/platform/config' && init?.method === 'POST') {
        lastConfig = requestBody<Record<string, unknown>>(init)
        return jsonResponse({ state: lastConfig })
      }
      if (url === '/alerts/receivers' && (!init?.method || init.method === 'GET')) {
        return jsonResponse({ receivers })
      }
      if (url === '/alerts/receivers' && init?.method === 'POST') {
        const body = requestBody<Record<string, unknown>>(init)
        receivers = [...receivers, { id: 'rec-1', ...body }]
        return jsonResponse({ receiver: receivers[receivers.length - 1] }, 201)
      }
      if (url === '/alerts/test' && init?.method === 'POST') {
        testCalled = true
        return jsonResponse({ sent: receivers.length })
      }
      if (url === '/alerts/active') return jsonResponse({ alerts: [] })
      if (url === '/alerts/silences') return jsonResponse({ silences: [] })
      if (url === '/alerts/rules') {
        return jsonResponse({
          rules: [
            {
              id: 'cluster-health',
              name: 'Cluster Health',
              description: 'Node & pod health',
              enabled: true
            }
          ]
        })
      }
      return jsonResponse({ error: `unexpected ${url}` }, 500)
    })

    const wrapper = mount(AlertsView)
    await flushPromises()

    expect(wrapper.find('[data-testid="rule-packs-panel"]').text()).toContain('Cluster Health')

    // Switch monitoring from lite -> prometheus
    await wrapper.find('[data-testid="profile-prometheus"]').trigger('click')
    await flushPromises()
    expect(lastConfig).toEqual({ monitoring: 'prometheus' })

    // Add Discord receiver
    await wrapper.find('[data-testid="add-receiver-btn"]').trigger('click')
    const form = wrapper.find('[data-testid="receiver-form"]')
    expect(form.exists()).toBe(true)
    await form.find('input[placeholder="Homelab Discord"]').setValue('My Discord')
    await form.find('input[type="password"]').setValue('https://discord.com/api/webhooks/123/abc')
    await form.find('form').trigger('submit')
    await flushPromises()

    expect(wrapper.find('[data-testid="receivers-panel"]').text()).toContain('My Discord')
    expect(wrapper.find('[data-testid="receivers-panel"]').text()).toContain('discord')

    // Send test alert
    await wrapper.find('[data-testid="test-all-alerts-btn"]').trigger('click')
    await flushPromises()
    expect(testCalled).toBe(true)
    expect(wrapper.text()).toContain('Test alert delivered to 1 receiver(s).')
  })
})
