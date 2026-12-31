import { afterEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import AppsView from '@/views/AppsView.vue'
import { jsonResponse, mockFetch, requestBody } from '@/__tests__/helpers'

enableAutoUnmount(afterEach)
afterEach(() => {
  vi.unstubAllGlobals()
})

describe('AppsView', () => {
  it('lists installed apps and curated presets and installs a preset via GitOps', async () => {
    let installedApps = [
      {
        name: 'homepage',
        namespace: 'homepage',
        repoURL: 'https://jameswynn.github.io/helm-charts',
        chart: 'homepage',
        version: '2.0.1',
        expose: true,
        hostname: 'home.homelab.local',
        healthStatus: 'Healthy',
        syncStatus: 'Synced',
        readyPods: 1,
        totalPods: 1,
        openPRs: []
      }
    ]
    const curatedApps = [
      {
        id: 'jellyfin',
        name: 'Jellyfin',
        category: 'Media',
        description: 'Open-source media server',
        repoURL: 'https://jellyfin.github.io/jellyfin-helm',
        chart: 'jellyfin',
        version: '2.0.0',
        namespace: 'jellyfin',
        serviceName: 'jellyfin',
        servicePort: 8096,
        stateful: true,
        defaultValues: 'persistence:\n  config:\n    enabled: true\n'
      }
    ]
    const installedPayloads: Array<Record<string, unknown>> = []

    mockFetch((url, init) => {
      if (url === '/apps' && (!init?.method || init.method === 'GET')) {
        return jsonResponse({ apps: installedApps })
      }
      if (url === '/apps' && init?.method === 'POST') {
        const body = requestBody<Record<string, unknown>>(init)
        installedPayloads.push(body)
        installedApps = [
          ...installedApps,
          {
            name: String(body.name),
            namespace: String(body.namespace),
            repoURL: String(body.repoURL),
            chart: String(body.chart),
            version: String(body.version),
            expose: true,
            hostname: 'jellyfin.homelab.local',
            healthStatus: 'Progressing',
            syncStatus: 'Synced',
            readyPods: 0,
            totalPods: 1,
            openPRs: []
          }
        ]
        return jsonResponse({ app: body }, 201)
      }
      if (url === '/apps/catalog') return jsonResponse({ apps: curatedApps })
      if (url === '/apps/repos') return jsonResponse({ repos: [] })
      return jsonResponse({ error: `unexpected ${url}` }, 500)
    })

    const wrapper = mount(AppsView)
    await flushPromises()

    expect(wrapper.find('[data-testid="installed-apps"]').text()).toContain('homepage')
    expect(wrapper.find('[data-testid="installed-apps"]').text()).toContain('Healthy')

    await wrapper.find('[data-testid="tab-curated"]').trigger('click')
    expect(wrapper.find('[data-testid="curated-catalog"]').text()).toContain('Jellyfin')

    await wrapper.find('[data-testid="curated-catalog"] button').trigger('click')
    expect(wrapper.find('[data-testid="app-install-form"]').exists()).toBe(true)

    await wrapper.find('[data-testid="app-install-form"] form').trigger('submit')
    await flushPromises()

    expect(installedPayloads).toHaveLength(1)
    expect(installedPayloads[0]?.name).toBe('jellyfin')
    expect(wrapper.find('[data-testid="installed-apps"]').text()).toContain('jellyfin')
  })

  it('searches Artifact Hub charts', async () => {
    mockFetch((url) => {
      if (url === '/apps') return jsonResponse({ apps: [] })
      if (url === '/apps/catalog') return jsonResponse({ apps: [] })
      if (url === '/apps/repos') return jsonResponse({ repos: [] })
      if (url.startsWith('/apps/catalog/search?q=immich')) {
        return jsonResponse({
          results: [
            {
              packageId: 'pkg-1',
              name: 'immich',
              normalizedName: 'immich',
              displayName: 'Immich',
              description: 'Self-hosted photo and video management',
              version: '0.9.0',
              repoName: 'immich-charts',
              repoURL: 'https://immich-app.github.io/immich-charts',
              official: true,
              stars: 500
            }
          ]
        })
      }
      return jsonResponse({ error: `unexpected ${url}` }, 500)
    })

    const wrapper = mount(AppsView)
    await flushPromises()

    await wrapper.find('[data-testid="tab-artifacthub"]').trigger('click')
    await wrapper.find('[data-testid="artifacthub-query"]').setValue('immich')
    await wrapper.find('[data-testid="artifacthub-panel"] form').trigger('submit')
    await flushPromises()

    expect(wrapper.find('[data-testid="artifacthub-panel"]').text()).toContain('Immich')
    expect(wrapper.find('[data-testid="artifacthub-panel"]').text()).toContain('Official')
  })
})
