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

  it('prints each vdev layout, with the class for non-data vdevs', async () => {
    mockFetch((url) => {
      if (url === '/api/zfs/pools') {
        return jsonResponse({
          items: [
            {
              metadata: { name: 'tank' },
              spec: {
                nodeName: 'n1',
                poolName: 'tank',
                vdevs: [
                  { class: 'data', layout: 'mirror', devices: ['a', 'b'] },
                  { devices: ['c'] },
                  { class: 'log', layout: 'mirror', devices: ['d', 'e'] },
                  { class: 'cache', devices: ['f'] }
                ]
              }
            }
          ]
        })
      }
      return jsonResponse({ items: [] })
    })
    const w = mount(ZFSView)
    await flushPromises()
    expect(w.findAll('[data-test="zfs-pool"] li').map((li) => li.text())).toEqual([
      'mirror: a, b',
      'stripe: c',
      'log mirror: d, e',
      'cache stripe: f'
    ])
  })

  it('shows job progress', async () => {
    mockFetch((url) => {
      if (url === '/api/zfs/jobs') {
        return jsonResponse({
          items: [
            {
              metadata: { name: 'pool-scrub-abc', namespace: 'booty-zfs' },
              spec: { action: 'pool.scrub', targetRef: { kind: 'ZFSPool', name: 'tank' } },
              status: { phase: 'Running', progressPct: '42.50' }
            },
            {
              metadata: { name: 'pool-scrub-new', namespace: 'booty-zfs' },
              spec: { action: 'pool.scrub', targetRef: { kind: 'ZFSPool', name: 'tank' } },
              status: { phase: 'Pending' }
            }
          ]
        })
      }
      return jsonResponse({ items: [] })
    })
    const w = mount(ZFSView)
    await flushPromises()
    await w.find('[data-test="tab-jobs"]').trigger('click')
    // Columns: Job, Action, Target, Phase, Progress, By.
    const progress = w.findAll('[data-test="zfs-job"]').map((r) => r.findAll('td')[4]!.text())
    expect(progress).toEqual(['42.50%', ''])
  })

  it('shows each replication pipeline state and last sync', async () => {
    mockFetch((url) => {
      if (url === '/api/zfs/pipelines') {
        return jsonResponse({
          items: [
            {
              metadata: { name: 'offsite', namespace: 'booty-zfs' },
              spec: { source: { nodeName: 'n1', dataset: 'tank/data' } },
              status: { state: 'Idle', lastSyncTime: '2026-12-01T00:00:00Z' }
            },
            { metadata: { name: 'fresh', namespace: 'booty-zfs' }, spec: {} }
          ]
        })
      }
      return jsonResponse({ items: [] })
    })
    const w = mount(ZFSView)
    await flushPromises()
    await w.find('[data-test="tab-protection"]').trigger('click')
    const rows = w.findAll('[data-test="zfs-pipeline"]').map((r) =>
      r
        .findAll('td')
        .slice(0, 3)
        .map((td) => td.text())
    )
    expect(rows).toEqual([
      ['booty-zfs/offsite', 'Idle', '2026-12-01T00:00:00Z'],
      ['booty-zfs/fresh', '-', '-']
    ])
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

  it('renders snapshot list, directory listing and diff as tables', async () => {
    const urls: string[] = []
    mockFetch((url) => {
      urls.push(url)
      if (url.startsWith('/api/zfs/snapshots/list')) {
        return jsonResponse({
          dataset: 'tank/data',
          snapshots: [{ name: 'daily', guid: '42', creation: '2026-12-01T00:00:00Z' }]
        })
      }
      if (url.startsWith('/api/zfs/snapshots/browse')) {
        const path = new URL(url, 'http://x').searchParams.get('path')
        if (path === '/etc') {
          return jsonResponse({
            path: '/etc',
            entries: [
              {
                name: 'hosts',
                type: 'file',
                size: 2048,
                mode: '-rw-r--r--',
                modTime: '2026-12-01T00:00:00Z'
              }
            ],
            truncated: false
          })
        }
        return jsonResponse({
          path: '/',
          entries: [
            { name: 'etc', type: 'dir', size: 0, mode: 'drwxr-xr-x', modTime: '' },
            { name: 'l', type: 'symlink', size: 0, mode: 'L', modTime: '', target: 'etc' }
          ],
          truncated: true
        })
      }
      if (url.startsWith('/api/zfs/snapshots/diff')) {
        return jsonResponse({
          dataset: 'tank/data',
          from: 'daily',
          to: '',
          entries: [
            { time: 1, change: 'M', type: 'F', path: '/etc/hosts' },
            { time: 2, change: 'R', type: '/', path: '/a', newPath: '/b' }
          ],
          truncated: false
        })
      }
      return jsonResponse({ items: [] })
    })
    const w = mount(ZFSView)
    await flushPromises()
    await w.find('[data-test="tab-snapshots"]').trigger('click')
    await w.find('[data-test="snap-dataset"]').setValue('tank/data')
    await w.find('[data-test="snap-list"]').trigger('click')
    await flushPromises()
    const rows = w.findAll('[data-test="snap-row"]')
    expect(rows).toHaveLength(1)
    expect(rows[0]!.text()).toContain('daily')

    await rows[0]!.find('a').trigger('click')
    await flushPromises()
    const ents = w.findAll('[data-test="snap-entry"]')
    expect(ents).toHaveLength(2)
    expect(ents[1]!.text()).toContain('→ etc')
    expect(w.find('[data-test="snap-truncated"]').exists()).toBe(true)

    await ents[0]!.find('a').trigger('click')
    await flushPromises()
    expect(w.find('[data-test="snap-path"]').text()).toBe('tank/data@daily:/etc')
    const file = w.find('[data-test="snap-entry"] a')
    expect(file.attributes('href')).toBe(
      '/api/zfs/snapshots/file?dataset=tank%2Fdata&snapshot=daily&path=%2Fetc%2Fhosts'
    )
    expect(w.find('[data-test="snap-entry"]').text()).toContain('2.00 KiB')

    await w.find('[data-test="snap-diff"]').trigger('click')
    await flushPromises()
    const d = w.findAll('[data-test="snap-diff-row"]')
    expect(d[0]!.text()).toContain('modified')
    expect(d[0]!.text()).toContain('file')
    expect(d[1]!.text()).toContain('renamed')
    expect(d[1]!.text()).toContain('/a → /b')
    expect(
      urls.some((u) => u.startsWith('/api/zfs/snapshots/browse') && u.includes('path=%2Fetc'))
    ).toBe(true)
  })

  it('labels analytics samples with the agent label names', async () => {
    mockFetch((url) => {
      if (url === '/api/zfs/pools') {
        return jsonResponse({ items: [{ metadata: { name: 'tank' }, spec: { nodeName: 'n1' } }] })
      }
      if (url.startsWith('/api/zfs/metrics')) {
        return jsonResponse({
          samples: [
            {
              name: 'booty_zfs_disk_temperature_celsius',
              labels: { node: 'n1', device: 'ata-X', bus: 'sata', pool: 'tank' },
              value: 35
            },
            {
              name: 'booty_zfs_replication_lag_seconds',
              labels: { node: 'n1', namespace: 'default', pipeline: 'offsite' },
              value: 12.4
            }
          ]
        })
      }
      return jsonResponse({ items: [] })
    })
    const w = mount(ZFSView)
    await flushPromises()
    await w.find('[data-test="tab-analytics"]').trigger('click')
    await w.find('[data-test="metrics-load"]').trigger('click')
    await flushPromises()
    expect(w.text()).toContain('ata-X: 35°C')
    expect(w.text()).toContain('default/offsite: 12s')
  })
})
