<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import {
  errorMessage,
  zfsApply,
  zfsCreateJob,
  zfsEvents,
  zfsList,
  zfsMetrics,
  zfsPreview,
  zfsSnapshotBrowse,
  zfsSnapshotDiff,
  zfsSnapshotList,
  zfsSnapshotURL,
  ApiError
} from '@/api'
import {
  ZFS_JOB_ACTIONS,
  formatBytes,
  type ZFSEvent,
  type ZFSObject,
  type ZFSPreview,
  type ZFSResource,
  type ZFSSample,
  type ZFSSnapshotDiff,
  type ZFSSnapshotEntry,
  type ZFSSnapshotList,
  type ZFSSnapshotListing,
  ZFS_DIFF_CHANGES,
  ZFS_DIFF_TYPES,
  joinSnapshotPath,
  parentSnapshotPath,
  sampleDevice,
  samplePipeline
} from '@/types'
import ErrorAlert from '@/components/ErrorAlert.vue'
import LoadingState from '@/components/LoadingState.vue'
import EmptyState from '@/components/EmptyState.vue'
import ZFSChangePreview from '@/components/ZFSChangePreview.vue'

type Tab = 'pools' | 'devices' | 'datasets' | 'protection' | 'snapshots' | 'jobs' | 'analytics'
const tabs: Array<{ id: Tab; label: string }> = [
  { id: 'pools', label: 'Pools' },
  { id: 'devices', label: 'Disks' },
  { id: 'datasets', label: 'Datasets' },
  { id: 'protection', label: 'Protection' },
  { id: 'snapshots', label: 'Snapshots' },
  { id: 'jobs', label: 'Jobs' },
  { id: 'analytics', label: 'Analytics' }
]
const tab = ref<Tab>('pools')

const resources: ZFSResource[] = ['pools', 'devices', 'datasets', 'policies', 'pipelines', 'jobs']
const objects = ref<Record<ZFSResource, ZFSObject[]>>({
  pools: [],
  devices: [],
  datasets: [],
  policies: [],
  pipelines: [],
  jobs: []
})
const events = ref<ZFSEvent[]>([])
const loading = ref(true)
const error = ref('')
const notice = ref('')

const KIND_RESOURCE: Record<string, ZFSResource> = {
  ZFSPool: 'pools',
  ZFSBlockDevice: 'devices',
  ZFSDataset: 'datasets',
  ZFSSnapshotPolicy: 'policies',
  ZFSReplicationPipeline: 'pipelines',
  ZFSJob: 'jobs'
}

async function load() {
  try {
    const lists = await Promise.all(resources.map((r) => zfsList(r)))
    resources.forEach((r, i) => (objects.value[r] = lists[i] ?? []))
    events.value = await zfsEvents()
    error.value = ''
  } catch (err) {
    error.value = errorMessage(err)
  } finally {
    loading.value = false
  }
}

// Live updates: /api/zfs/stream sends object deltas and Events.
let source: EventSource | null = null
function upsert(kind: string, type: string, obj: ZFSObject | undefined, ns: string, name: string) {
  const r = KIND_RESOURCE[kind]
  if (!r) return
  const list = objects.value[r].filter(
    (o) => !(o.metadata.name === name && (o.metadata.namespace ?? '') === ns)
  )
  if (type !== 'DELETED' && obj) list.push(obj)
  list.sort((a, b) => a.metadata.name.localeCompare(b.metadata.name))
  objects.value[r] = list
}
function connect() {
  if (typeof EventSource === 'undefined') return
  source = new EventSource('/api/zfs/stream')
  source.addEventListener('object', (e) => {
    const d = JSON.parse((e as MessageEvent).data)
    upsert(d.kind, d.type, d.object, d.namespace ?? '', d.name)
  })
  source.addEventListener('event', (e) => {
    const ev = JSON.parse((e as MessageEvent).data) as ZFSEvent
    events.value = [...events.value.filter((x) => x.uid !== ev.uid), ev].slice(-200)
  })
}
onMounted(() => {
  void load()
  connect()
})
onBeforeUnmount(() => source?.close())

function s(o: ZFSObject, k: string): string {
  const v = o.spec?.[k]
  return typeof v === 'string' ? v : v == null ? '' : String(v)
}
function st(o: ZFSObject, k: string): string {
  const v = o.status?.[k]
  return typeof v === 'string' ? v : v == null ? '' : String(v)
}
function n(o: ZFSObject, k: string): number {
  const v = o.status?.[k]
  return typeof v === 'number' ? v : 0
}
// jobProgress is a job's status.progressPct as a percentage, "" until the
// agent reports one.
function jobProgress(j: ZFSObject): string {
  const p = st(j, 'progressPct')
  return p ? `${p}%` : ''
}
function pct(o: ZFSObject): number {
  const size = n(o, 'sizeBytes')
  return size > 0 ? Math.round((n(o, 'allocBytes') / size) * 100) : 0
}
function healthClass(h: string): string {
  if (h === 'ONLINE' || h === 'Succeeded' || h === 'Ready') return 'text-bg-success'
  if (h === 'DEGRADED' || h === 'Running' || h === 'Pending') return 'text-bg-warning'
  if (!h) return 'text-bg-secondary'
  return 'text-bg-danger'
}
type Vdev = { class?: string; layout?: string; devices?: string[] }
function vdevs(o: ZFSObject): Vdev[] {
  const v = o.spec?.vdevs
  return Array.isArray(v) ? (v as Vdev[]) : []
}
// vdevLine is "<layout>: <devices>" for a data vdev and "<class> <layout>:
// <devices>" for the others (log, cache, special, dedup, spare). Empty
// fields are the CRD defaults, class data and layout stripe.
function vdevLine(v: Vdev): string {
  const layout = v.layout || 'stripe'
  const head = v.class && v.class !== 'data' ? `${v.class} ${layout}` : layout
  return `${head}: ${(v.devices ?? []).join(', ')}`
}
const destructiveJob = computed(() => preview.value?.destructive ?? false)

// --- Mutations: preview -> typed confirm -> submit -----------------------
const preview = ref<ZFSPreview | null>(null)
const busy = ref(false)
let submit: ((typed: string) => Promise<string>) | null = null

async function runPreview(p: Promise<ZFSPreview>, onConfirm: (typed: string) => Promise<string>) {
  notice.value = ''
  error.value = ''
  try {
    preview.value = await p
    submit = onConfirm
  } catch (err) {
    error.value = errorMessage(err)
  }
}
async function confirm(typed: string) {
  if (!submit) return
  busy.value = true
  try {
    notice.value = await submit(typed)
    preview.value = null
    await load()
  } catch (err) {
    if (err instanceof ApiError && err.details.preview) {
      preview.value = err.details.preview as ZFSPreview
    }
    error.value = errorMessage(err)
  } finally {
    busy.value = false
  }
}

// Job form
const jobKind = ref('ZFSPool')
const jobTarget = ref('')
const jobAction = ref('pool.scrub')
const jobParams = ref('')
const jobDryRun = ref(false)
function targetName(o: ZFSObject): string {
  return o.metadata.name
}
const jobTargets = computed(() => objects.value[KIND_RESOURCE[jobKind.value] ?? 'pools'])
function parseParams(): Record<string, string> {
  const out: Record<string, string> = {}
  for (const line of jobParams.value.split(/[\n,]/)) {
    const [k, ...rest] = line.split('=')
    if (k?.trim() && rest.length) out[k.trim()] = rest.join('=').trim()
  }
  return out
}
function startJob(kind: string, name: string, action: string) {
  jobKind.value = kind
  jobTarget.value = name
  jobAction.value = action
  tab.value = 'jobs'
  previewJob()
}
function previewJob() {
  const req = {
    action: jobAction.value,
    targetRef: { kind: jobKind.value, name: jobTarget.value },
    parameters: parseParams(),
    dryRun: jobDryRun.value
  }
  const obj = { kind: 'ZFSJob', spec: req }
  void runPreview(zfsPreview(obj), async (typed) => {
    const res = await zfsCreateJob({ ...req, confirm: typed })
    return `Created ZFSJob ${res.namespace}/${res.name}`
  })
}

// Desired-state editor (create/patch any ZFS object as JSON)
const editorText = ref('')
const editorGitOps = ref(false)
function editObject(o: ZFSObject) {
  const { apiVersion, kind, metadata, spec } = o
  editorText.value = JSON.stringify(
    { apiVersion, kind, metadata: { name: metadata.name, namespace: metadata.namespace }, spec },
    null,
    2
  )
}
function previewEdit() {
  let obj: Record<string, unknown>
  try {
    obj = JSON.parse(editorText.value)
  } catch (err) {
    error.value = `Invalid JSON: ${errorMessage(err)}`
    return
  }
  void runPreview(zfsPreview(obj, editorGitOps.value), async (typed) => {
    const res = await zfsApply(obj, typed, editorGitOps.value)
    if (res.mode === 'committed') return `Committed ${res.path} (${res.commit})`
    if (res.mode === 'patch') {
      return `Managed by ${res.preview.gitops?.instance}; nothing changed. Commit the patch to its source.`
    }
    return `Applied ${res.preview.kind} ${res.preview.name}`
  })
}

function editAndGo(o: ZFSObject) {
  editObject(o)
  tab.value = 'datasets'
}
function openSnapshots(d: ZFSObject) {
  snapDataset.value = s(d, 'path')
  tab.value = 'snapshots'
  void listSnapshots()
}
function pickSnapshot(sn: string) {
  snapName.value = sn.split('@').pop() ?? sn
  snapPath.value = '/'
  void browse()
}

// Snapshot browser
const snapDataset = ref('')
const snapList = ref<ZFSSnapshotList | null>(null)
const snapName = ref('')
const snapPath = ref('/')
const snapListing = ref<ZFSSnapshotListing | null>(null)
const snapDiffFrom = ref('')
const snapDiffTo = ref('')
const snapDiff = ref<ZFSSnapshotDiff | null>(null)
async function snapRun(fn: () => Promise<void>) {
  try {
    await fn()
    error.value = ''
  } catch (err) {
    error.value = errorMessage(err)
  }
}
const listSnapshots = () =>
  snapRun(async () => {
    snapList.value = await zfsSnapshotList(snapDataset.value)
  })
const browse = () =>
  snapRun(async () => {
    snapListing.value = await zfsSnapshotBrowse(snapDataset.value, snapName.value, snapPath.value)
    snapPath.value = snapListing.value.path
  })
function openEntry(e: ZFSSnapshotEntry) {
  if (e.type !== 'dir') return
  snapPath.value = joinSnapshotPath(snapListing.value?.path ?? snapPath.value, e.name)
  void browse()
}
function browseUp() {
  snapPath.value = parentSnapshotPath(snapListing.value?.path ?? snapPath.value)
  void browse()
}
const diff = () =>
  snapRun(async () => {
    snapDiff.value = await zfsSnapshotDiff(snapDataset.value, snapDiffFrom.value, snapDiffTo.value)
  })
function fileURL(e: ZFSSnapshotEntry): string {
  return zfsSnapshotURL('file', {
    dataset: snapDataset.value,
    snapshot: snapName.value,
    path: joinSnapshotPath(snapListing.value?.path ?? '/', e.name)
  })
}

// Analytics
const nodes = computed(() => {
  const set = new Set<string>()
  for (const r of resources)
    for (const o of objects.value[r]) if (s(o, 'nodeName')) set.add(s(o, 'nodeName'))
  return [...set].sort()
})
const metricsNode = ref('')
const samples = ref<ZFSSample[]>([])
async function loadMetrics() {
  try {
    samples.value = await zfsMetrics(metricsNode.value || nodes.value[0] || '')
    error.value = ''
  } catch (err) {
    error.value = errorMessage(err)
  }
}
const analytics = computed(() => {
  const by = (name: string) => samples.value.filter((x) => x.name === name)
  return {
    arcSize: by('booty_zfs_arc_size_bytes')[0]?.value ?? 0,
    arcMax: by('booty_zfs_arc_max_bytes')[0]?.value ?? 0,
    arcHits: by('booty_zfs_arc_hits_total')[0]?.value ?? 0,
    arcMisses: by('booty_zfs_arc_misses_total')[0]?.value ?? 0,
    temps: by('booty_zfs_disk_temperature_celsius'),
    lag: by('booty_zfs_replication_lag_seconds'),
    capacity: by('booty_zfs_pool_capacity_percent')
  }
})
const arcHitRatio = computed(() => {
  const t = analytics.value.arcHits + analytics.value.arcMisses
  return t > 0 ? Math.round((analytics.value.arcHits / t) * 1000) / 10 : 0
})
</script>

<template>
  <div class="container py-3">
    <h1 class="h3">ZFS</h1>
    <ErrorAlert v-if="error" :message="error" />
    <div v-if="notice" class="alert alert-success" data-test="zfs-notice">{{ notice }}</div>
    <ul class="nav nav-tabs mb-3">
      <li v-for="t in tabs" :key="t.id" class="nav-item">
        <button
          data-requires="viewer"
          class="nav-link"
          :class="{ active: tab === t.id }"
          :data-test="'tab-' + t.id"
          @click="tab = t.id"
        >
          {{ t.label }}
        </button>
      </li>
    </ul>

    <ZFSChangePreview
      :preview="preview"
      :busy="busy"
      :action-label="destructiveJob ? 'Run destructive change' : 'Apply'"
      @confirm="confirm"
      @cancel="preview = null"
    />

    <LoadingState v-if="loading" />
    <template v-else>
      <section v-if="tab === 'pools'">
        <EmptyState v-if="!objects.pools.length" title="No ZFSPools." />
        <div
          v-for="p in objects.pools"
          :key="p.metadata.name"
          class="card mb-2"
          data-test="zfs-pool"
        >
          <div class="card-body">
            <div class="d-flex justify-content-between">
              <div>
                <strong>{{ s(p, 'poolName') || p.metadata.name }}</strong>
                <span class="text-muted small ms-2">{{ s(p, 'nodeName') }}</span>
                <span class="badge ms-2" :class="healthClass(st(p, 'health'))">{{
                  st(p, 'health') || 'unknown'
                }}</span>
              </div>
              <div class="btn-group btn-group-sm">
                <button
                  data-requires="operator"
                  class="btn btn-outline-primary"
                  @click="startJob('ZFSPool', p.metadata.name, 'pool.scrub')"
                >
                  Scrub
                </button>
                <button
                  data-requires="operator"
                  class="btn btn-outline-secondary"
                  @click="editAndGo(p)"
                >
                  Edit
                </button>
              </div>
            </div>
            <div class="progress my-2" role="progressbar" :aria-valuenow="pct(p)">
              <div
                class="progress-bar"
                :class="{ 'bg-danger': pct(p) > 80 }"
                :style="{ width: pct(p) + '%' }"
              >
                {{ pct(p) }}%
              </div>
            </div>
            <div class="small text-muted">
              {{ formatBytes(n(p, 'allocBytes')) }} / {{ formatBytes(n(p, 'sizeBytes')) }}
            </div>
            <ul class="small mb-0 mt-2">
              <li v-for="(v, i) in vdevs(p)" :key="i">{{ vdevLine(v) }}</li>
            </ul>
          </div>
        </div>
      </section>

      <section v-if="tab === 'devices'">
        <EmptyState v-if="!objects.devices.length" title="No ZFSBlockDevices discovered." />
        <table v-else class="table table-sm">
          <thead>
            <tr>
              <th>Device</th>
              <th>Node</th>
              <th>Size</th>
              <th>Bus</th>
              <th>Pool</th>
              <th>SMART</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="d in objects.devices" :key="d.metadata.name" data-test="zfs-device">
              <td class="small">{{ s(d, 'byIdPath') }}</td>
              <td>{{ s(d, 'nodeName') }}</td>
              <td>{{ formatBytes(n(d, 'capacityBytes')) }}</td>
              <td>
                {{ st(d, 'busType')
                }}<span v-if="d.status?.isSMR" class="badge text-bg-warning ms-1">SMR</span>
              </td>
              <td>{{ st(d, 'poolAssignment') || '-' }}</td>
              <td>{{ st(d, 'smartHealth') || '-' }}</td>
              <td>
                <button
                  data-requires="operator"
                  class="btn btn-sm btn-outline-secondary"
                  @click="startJob('ZFSBlockDevice', d.metadata.name, 'disk.smartTest')"
                >
                  SMART test
                </button>
              </td>
            </tr>
          </tbody>
        </table>
      </section>

      <section v-if="tab === 'datasets'">
        <table class="table table-sm">
          <thead>
            <tr>
              <th>Path</th>
              <th>Node</th>
              <th>Used</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="d in objects.datasets" :key="d.metadata.name" data-test="zfs-dataset">
              <td>{{ s(d, 'path') }}</td>
              <td>{{ s(d, 'nodeName') }}</td>
              <td>{{ formatBytes(n(d, 'usedBytes')) }}</td>
              <td class="text-end">
                <button
                  data-requires="operator"
                  class="btn btn-sm btn-outline-secondary me-1"
                  @click="editObject(d)"
                >
                  Edit
                </button>
                <button
                  data-requires="viewer"
                  class="btn btn-sm btn-outline-secondary"
                  @click="openSnapshots(d)"
                >
                  Snapshots
                </button>
              </td>
            </tr>
          </tbody>
        </table>
        <h2 class="h6">Create or change an object</h2>
        <p class="small text-muted">
          JSON for any ZFS kind. Preview shows the host commands, guardrails and, for GitOps-managed
          objects, the Git patch.
        </p>
        <textarea
          v-model="editorText"
          class="form-control font-monospace small"
          rows="10"
          data-test="zfs-editor"
        ></textarea>
        <div class="form-check my-2">
          <input id="zfs-gitops" v-model="editorGitOps" class="form-check-input" type="checkbox" />
          <label class="form-check-label" for="zfs-gitops"
            >Commit new objects to Booty's GitOps repo</label
          >
        </div>
        <button
          data-requires="viewer"
          class="btn btn-primary btn-sm"
          data-test="zfs-editor-preview"
          @click="previewEdit"
        >
          Preview
        </button>
      </section>

      <section v-if="tab === 'protection'">
        <h2 class="h6">Snapshot policies</h2>
        <table class="table table-sm">
          <tbody>
            <tr v-for="p in objects.policies" :key="p.metadata.namespace + p.metadata.name">
              <td>{{ p.metadata.namespace }}/{{ p.metadata.name }}</td>
              <td class="small">{{ JSON.stringify((p.spec?.targetSelector as object) ?? {}) }}</td>
              <td>{{ st(p, 'lastRunTime') || '-' }}</td>
              <td>
                <button
                  data-requires="operator"
                  class="btn btn-sm btn-outline-secondary"
                  @click="editAndGo(p)"
                >
                  Edit
                </button>
              </td>
            </tr>
          </tbody>
        </table>
        <h2 class="h6">Replication pipelines</h2>
        <table class="table table-sm">
          <tbody>
            <tr
              v-for="p in objects.pipelines"
              :key="p.metadata.namespace + p.metadata.name"
              data-test="zfs-pipeline"
            >
              <td>{{ p.metadata.namespace }}/{{ p.metadata.name }}</td>
              <td>{{ st(p, 'state') || '-' }}</td>
              <td>{{ st(p, 'lastSyncTime') || '-' }}</td>
              <td>
                <button
                  data-requires="operator"
                  class="btn btn-sm btn-outline-secondary"
                  @click="editAndGo(p)"
                >
                  Edit
                </button>
              </td>
            </tr>
          </tbody>
        </table>
      </section>

      <section v-if="tab === 'snapshots'">
        <div class="input-group input-group-sm mb-2">
          <input
            v-model="snapDataset"
            class="form-control"
            placeholder="pool/dataset"
            data-test="snap-dataset"
          />
          <button
            data-requires="viewer"
            class="btn btn-outline-primary"
            data-test="snap-list"
            @click="listSnapshots"
          >
            List
          </button>
        </div>
        <table v-if="snapList" class="table table-sm small" data-test="snap-list-table">
          <thead>
            <tr>
              <th>Snapshot</th>
              <th>Created</th>
              <th>GUID</th>
            </tr>
          </thead>
          <tbody>
            <tr v-if="!snapList.snapshots.length">
              <td colspan="3" class="text-muted">No snapshots</td>
            </tr>
            <tr v-for="sn in snapList.snapshots" :key="sn.guid || sn.name" data-test="snap-row">
              <td>
                <a href="#" @click.prevent="pickSnapshot(sn.name)">{{ sn.name }}</a>
              </td>
              <td>{{ sn.creation }}</td>
              <td class="font-monospace">{{ sn.guid }}</td>
            </tr>
          </tbody>
        </table>
        <div class="input-group input-group-sm mb-2">
          <input v-model="snapName" class="form-control" placeholder="snapshot" />
          <input v-model="snapPath" class="form-control" placeholder="path" />
          <button
            data-requires="viewer"
            class="btn btn-outline-primary"
            data-test="snap-browse"
            @click="browse"
          >
            Browse
          </button>
        </div>
        <div v-if="snapListing" class="mb-3">
          <div class="small mb-1">
            <span class="font-monospace" data-test="snap-path"
              >{{ snapDataset }}@{{ snapName }}:{{ snapListing.path }}</span
            >
            <button
              v-if="snapListing.path !== '/'"
              data-requires="viewer"
              class="btn btn-link btn-sm"
              data-test="snap-up"
              @click="browseUp"
            >
              ..
            </button>
          </div>
          <table class="table table-sm small" data-test="snap-browse-table">
            <thead>
              <tr>
                <th>Name</th>
                <th>Type</th>
                <th class="text-end">Size</th>
                <th>Mode</th>
                <th>Modified</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!snapListing.entries.length">
                <td colspan="5" class="text-muted">Empty directory</td>
              </tr>
              <tr v-for="e in snapListing.entries" :key="e.name" data-test="snap-entry">
                <td>
                  <a v-if="e.type === 'dir'" href="#" @click.prevent="openEntry(e)"
                    >{{ e.name }}/</a
                  >
                  <a v-else-if="e.type === 'file'" :href="fileURL(e)" download>{{ e.name }}</a>
                  <span v-else>{{ e.name }}</span>
                  <span v-if="e.target" class="text-muted"> → {{ e.target }}</span>
                </td>
                <td>{{ e.type }}</td>
                <td class="text-end">{{ e.type === 'file' ? formatBytes(e.size) : '' }}</td>
                <td class="font-monospace">{{ e.mode }}</td>
                <td>{{ e.modTime }}</td>
              </tr>
            </tbody>
          </table>
          <div v-if="snapListing.truncated" class="text-warning small" data-test="snap-truncated">
            Listing truncated.
          </div>
        </div>
        <div class="input-group input-group-sm mb-2">
          <input v-model="snapDiffFrom" class="form-control" placeholder="from snapshot" />
          <input v-model="snapDiffTo" class="form-control" placeholder="to (empty: live)" />
          <button
            data-requires="viewer"
            class="btn btn-outline-primary"
            data-test="snap-diff"
            @click="diff"
          >
            Diff
          </button>
        </div>
        <div v-if="snapDiff">
          <table class="table table-sm small" data-test="snap-diff-table">
            <thead>
              <tr>
                <th>Change</th>
                <th>Type</th>
                <th>Path</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!snapDiff.entries.length">
                <td colspan="3" class="text-muted">No changes</td>
              </tr>
              <tr v-for="(d, i) in snapDiff.entries" :key="i" data-test="snap-diff-row">
                <td>{{ ZFS_DIFF_CHANGES[d.change] ?? d.change }}</td>
                <td>{{ ZFS_DIFF_TYPES[d.type] ?? d.type }}</td>
                <td class="font-monospace">
                  {{ d.path }}<template v-if="d.newPath"> → {{ d.newPath }}</template>
                </td>
              </tr>
            </tbody>
          </table>
          <div v-if="snapDiff.truncated" class="text-warning small">Diff truncated.</div>
        </div>
      </section>

      <section v-if="tab === 'jobs'">
        <div class="row g-2 align-items-end mb-3">
          <div class="col-auto">
            <select
              v-model="jobKind"
              class="form-select form-select-sm"
              @change="jobAction = ZFS_JOB_ACTIONS[jobKind]?.[0] ?? ''"
            >
              <option v-for="k in Object.keys(ZFS_JOB_ACTIONS)" :key="k">{{ k }}</option>
            </select>
          </div>
          <div class="col-auto">
            <select v-model="jobTarget" class="form-select form-select-sm" data-test="job-target">
              <option v-for="o in jobTargets" :key="o.metadata.name" :value="targetName(o)">
                {{ o.metadata.name }}
              </option>
            </select>
          </div>
          <div class="col-auto">
            <select v-model="jobAction" class="form-select form-select-sm" data-test="job-action">
              <option v-for="a in ZFS_JOB_ACTIONS[jobKind]" :key="a">{{ a }}</option>
            </select>
          </div>
          <div class="col">
            <input
              v-model="jobParams"
              class="form-control form-control-sm"
              placeholder="key=value, ..."
            />
          </div>
          <div class="col-auto form-check">
            <input id="job-dry" v-model="jobDryRun" type="checkbox" class="form-check-input" />
            <label for="job-dry" class="form-check-label small">dry run</label>
          </div>
          <div class="col-auto">
            <button
              data-requires="viewer"
              class="btn btn-sm btn-primary"
              data-test="job-preview"
              @click="previewJob"
            >
              Preview
            </button>
          </div>
        </div>
        <table class="table table-sm">
          <thead>
            <tr>
              <th>Job</th>
              <th>Action</th>
              <th>Target</th>
              <th>Phase</th>
              <th>Progress</th>
              <th>By</th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="j in objects.jobs"
              :key="j.metadata.namespace + j.metadata.name"
              data-test="zfs-job"
            >
              <td>{{ j.metadata.name }}</td>
              <td>{{ s(j, 'action') }}</td>
              <td>{{ JSON.stringify(j.spec?.targetRef ?? {}) }}</td>
              <td>
                <span class="badge" :class="healthClass(st(j, 'phase'))">{{
                  st(j, 'phase') || 'Pending'
                }}</span>
              </td>
              <td>{{ jobProgress(j) }}</td>
              <td>{{ j.metadata.annotations?.['storage.bluefin.io/requested-by'] ?? '' }}</td>
            </tr>
          </tbody>
        </table>
        <h2 class="h6">Events</h2>
        <ul class="small list-unstyled">
          <li v-for="e in [...events].reverse().slice(0, 50)" :key="e.uid">
            <span :class="e.type === 'Warning' ? 'text-danger' : 'text-muted'">{{
              e.lastTimestamp
            }}</span>
            {{ e.kind }}/{{ e.name }} {{ e.reason }}: {{ e.message }}
          </li>
        </ul>
      </section>

      <section v-if="tab === 'analytics'">
        <div class="input-group input-group-sm mb-3" style="max-width: 24rem">
          <select v-model="metricsNode" class="form-select">
            <option v-for="nd in nodes" :key="nd">{{ nd }}</option>
          </select>
          <button
            data-requires="viewer"
            class="btn btn-outline-primary"
            data-test="metrics-load"
            @click="loadMetrics"
          >
            Load
          </button>
        </div>
        <div v-if="samples.length" class="row g-3">
          <div class="col-md-4">
            <div class="card">
              <div class="card-body">
                <h3 class="h6">ARC</h3>
                {{ formatBytes(analytics.arcSize) }} / {{ formatBytes(analytics.arcMax) }}<br />
                hit ratio {{ arcHitRatio }}%
              </div>
            </div>
          </div>
          <div class="col-md-4">
            <div class="card">
              <div class="card-body">
                <h3 class="h6">Pool capacity</h3>
                <div v-for="c in analytics.capacity" :key="c.labels?.pool">
                  {{ c.labels?.pool }}: {{ c.value }}%
                </div>
              </div>
            </div>
          </div>
          <div class="col-md-4">
            <div class="card">
              <div class="card-body">
                <h3 class="h6">Disk temperatures</h3>
                <div v-for="t in analytics.temps" :key="JSON.stringify(t.labels)">
                  {{ sampleDevice(t) }}: {{ t.value }}°C
                </div>
              </div>
            </div>
          </div>
          <div class="col-md-6">
            <div class="card">
              <div class="card-body">
                <h3 class="h6">Replication lag</h3>
                <div v-for="l in analytics.lag" :key="JSON.stringify(l.labels)">
                  {{ samplePipeline(l) }}: {{ Math.round(l.value) }}s
                </div>
              </div>
            </div>
          </div>
        </div>
      </section>
    </template>
  </div>
</template>
