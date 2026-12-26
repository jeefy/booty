<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import {
  errorMessage,
  fleetCreateBundle,
  fleetDecide,
  fleetDevice,
  fleetDevices,
  fleetEnrollments,
  fleetEvents,
  fleetFleets,
  fleetSetDeviceLabels,
  fleetResumeDevice,
  fleetDecommissionDevice,
  fleetRendered,
  type FleetRenderedView
} from '@/api'
import {
  FLEET_LABEL_KEYS,
  deviceStateFrom,
  labelList,
  summaryBadge,
  type EnrollmentBundle,
  type EnrollmentRequest,
  type FleetDeviceState,
  type FlightctlDevice,
  type FlightctlEvent,
  type FlightctlFleet
} from '@/types'
import ErrorAlert from '@/components/ErrorAlert.vue'
import EmptyState from '@/components/EmptyState.vue'
import DeviceConsole from '../components/DeviceConsole.vue'
import { fleetDeviceHealth } from '@/api'
import type { DeviceHealth } from '@/types'
import FleetFleets from '@/components/FleetFleets.vue'

type Tab = 'enrollments' | 'devices' | 'fleets' | 'bundle' | 'events'
const tabs: Array<{ id: Tab; label: string }> = [
  { id: 'enrollments', label: 'Enrollments' },
  { id: 'devices', label: 'Devices' },
  { id: 'fleets', label: 'Fleets & rollouts' },
  { id: 'bundle', label: 'Enroll a device' },
  { id: 'events', label: 'Events' }
]
const tab = ref<Tab>('enrollments')
const error = ref('')
const notice = ref('')
const busy = ref(false)

const pending = ref<EnrollmentRequest[]>([])
const devices = ref<FleetDeviceState[]>([])
const fleets = ref<FlightctlFleet[]>([])
const events = ref<FlightctlEvent[]>([])

// Approval form, one at a time.
const approving = ref<string | null>(null)
const form = reactive<Record<string, string>>({ fleet: '', extra: '' })
for (const k of FLEET_LABEL_KEYS) form[k] = ''

function parseExtra(s: string): Record<string, string> {
  const out: Record<string, string> = {}
  for (const kv of s.split(',')) {
    const [k, ...v] = kv.trim().split('=')
    if (k) out[k] = v.join('=')
  }
  return out
}

function openApprove(name: string) {
  approving.value = name
  form.fleet = ''
  form.extra = ''
  for (const k of FLEET_LABEL_KEYS) form[k] = ''
}

async function run(fn: () => Promise<unknown>, ok: string) {
  busy.value = true
  error.value = ''
  try {
    await fn()
    notice.value = ok
  } catch (e) {
    error.value = errorMessage(e)
  } finally {
    busy.value = false
  }
}

async function confirmApprove() {
  const name = approving.value
  if (!name) return
  const labels = parseExtra(form.extra ?? '')
  for (const k of FLEET_LABEL_KEYS) if (form[k]) labels[k] = form[k]!
  await run(
    () => fleetDecide(name, true, { labels, fleet: form.fleet || undefined }),
    `Approved ${name}`
  )
  if (!error.value) {
    approving.value = null
    pending.value = pending.value.filter((e) => e.metadata.name !== name)
  }
}

async function denyRequest(name: string) {
  await run(() => fleetDecide(name, false), `Denied ${name}`)
  if (!error.value) pending.value = pending.value.filter((e) => e.metadata.name !== name)
}

// Device inventory.
const filter = reactive({ text: '', status: '' })
const shown = computed(() =>
  devices.value.filter(
    (d) =>
      (!filter.status || d.summary === filter.status) &&
      (!filter.text ||
        d.name.includes(filter.text) ||
        labelList(d.labels).some((l) => l.includes(filter.text)))
  )
)
const rendered = ref<FleetRenderedView | null>(null)
const decomTarget = ref<'Unenroll' | 'FactoryReset'>('Unenroll')
const decomConfirm = ref('')
const deviceMsg = ref('')
const showConsole = ref(false)

async function loadRendered(name: string) {
  try {
    rendered.value = await fleetRendered(name)
  } catch {
    rendered.value = null
  }
}

async function resumeDevice() {
  if (!selected.value) return
  const r = await fleetResumeDevice(selected.value.metadata.name)
  deviceMsg.value = `Resumed ${r.resumed} device(s).`
  await loadRendered(selected.value.metadata.name)
}

async function decommission() {
  const d = selected.value
  if (!d || decomConfirm.value !== d.metadata.name) return
  try {
    await fleetDecommissionDevice(d.metadata.name, decomTarget.value, decomConfirm.value)
    deviceMsg.value = `Decommission (${decomTarget.value}) requested.`
    decomConfirm.value = ''
  } catch (e) {
    deviceMsg.value = String(e)
  }
}

const selected = ref<FlightctlDevice | null>(null)
const deviceEvents = ref<FlightctlEvent[]>([])
const labelEdit = ref('')
const health = ref<DeviceHealth | null>(null)

function pct(v?: number): string {
  return v === undefined ? '—' : `${v.toFixed(0)}%`
}

async function showDevice(name: string) {
  try {
    selected.value = await fleetDevice(name)
    showConsole.value = false
    deviceMsg.value = ''
    void loadRendered(name)
    health.value = null
    fleetDeviceHealth(name)
      .then((h) => (health.value = h))
      .catch(() => (health.value = null))
    labelEdit.value = labelList(selected.value.metadata.labels).join(',')
    deviceEvents.value = await fleetEvents({ device: name })
  } catch (e) {
    error.value = errorMessage(e)
  }
}

async function saveLabels() {
  const d = selected.value
  if (!d) return
  await run(async () => {
    selected.value = await fleetSetDeviceLabels(d.metadata.name, parseExtra(labelEdit.value))
    const s = deviceStateFrom(selected.value)
    devices.value = devices.value.map((x) => (x.name === s.name ? s : x))
  }, `Labels saved on ${d.metadata.name}`)
}

// Bundle generator.
const bundleForm = reactive({ ttl: '7d', labels: '' })
const bundle = ref<EnrollmentBundle | null>(null)
async function createBundle() {
  await run(async () => {
    bundle.value = await fleetCreateBundle(bundleForm.ttl, parseExtra(bundleForm.labels))
  }, 'Enrollment bundle created')
}

// Events tab.
const eventQuery = reactive({ device: '', reason: '', since: '24h' })
async function loadEvents() {
  try {
    events.value = await fleetEvents({ ...eventQuery })
  } catch (e) {
    error.value = errorMessage(e)
  }
}

async function load() {
  try {
    const [p, d, f] = await Promise.all([fleetEnrollments(), fleetDevices(), fleetFleets()])
    pending.value = p
    devices.value = d.map(deviceStateFrom)
    fleets.value = f
  } catch (e) {
    error.value = errorMessage(e)
  }
}

let source: EventSource | null = null
function connect() {
  if (typeof EventSource === 'undefined') return
  source = new EventSource('/api/fleet/stream')
  source.addEventListener('enrollments', (e) => {
    pending.value = JSON.parse((e as MessageEvent).data).items ?? []
  })
  source.addEventListener('devices', (e) => {
    devices.value = JSON.parse((e as MessageEvent).data).items ?? []
  })
  source.addEventListener('error', (e) => {
    const data = (e as MessageEvent).data
    if (data) error.value = JSON.parse(data).error ?? String(data)
  })
}
onMounted(() => {
  void load()
  connect()
})
onBeforeUnmount(() => source?.close())
</script>

<template>
  <div class="container py-3">
    <h1 class="h3">Fleet devices</h1>
    <ErrorAlert v-if="error" :message="error" />
    <div v-if="notice" class="alert alert-success" data-test="fleet-notice">{{ notice }}</div>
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
          <span v-if="t.id === 'enrollments' && pending.length" class="badge text-bg-warning">
            {{ pending.length }}
          </span>
        </button>
      </li>
    </ul>

    <section v-if="tab === 'enrollments'">
      <EmptyState v-if="!pending.length" title="No pending enrollment requests." />
      <table v-else class="table table-sm align-middle">
        <thead>
          <tr>
            <th>Device</th>
            <th>Requested</th>
            <th>Agent labels</th>
            <th></th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="e in pending" :key="e.metadata.name" data-test="fleet-er">
            <td class="mono small">{{ e.metadata.name }}</td>
            <td class="small">{{ e.metadata.creationTimestamp }}</td>
            <td class="small">{{ labelList(e.spec.labels).join(', ') || '—' }}</td>
            <td class="text-end">
              <button
                data-requires="operator"
                class="btn btn-sm btn-primary me-1"
                data-test="fleet-approve"
                @click="openApprove(e.metadata.name)"
              >
                Approve…
              </button>
              <button
                data-requires="operator"
                class="btn btn-sm btn-outline-danger"
                data-test="fleet-deny"
                :disabled="busy"
                @click="denyRequest(e.metadata.name)"
              >
                Deny
              </button>
            </td>
          </tr>
        </tbody>
      </table>
      <form
        v-if="approving"
        class="card card-body"
        data-test="fleet-approve-form"
        @submit.prevent="confirmApprove"
      >
        <h2 class="h6">Approve {{ approving }}</h2>
        <div class="row g-2">
          <div class="col-md-4">
            <label class="form-label small" for="fleet-target">Fleet</label>
            <select
              id="fleet-target"
              v-model="form.fleet"
              class="form-select form-select-sm"
              data-test="fleet-target"
            >
              <option value="">(none)</option>
              <option v-for="f in fleets" :key="f.metadata.name" :value="f.metadata.name">
                {{ f.metadata.name }}
              </option>
            </select>
          </div>
          <div v-for="k in FLEET_LABEL_KEYS" :key="k" class="col-md-2">
            <label class="form-label small" :for="'fleet-l-' + k">{{ k }}</label>
            <input
              :id="'fleet-l-' + k"
              v-model="form[k]"
              class="form-control form-control-sm"
              :data-test="'fleet-label-' + k"
            />
          </div>
          <div class="col-12">
            <label class="form-label small" for="fleet-extra">Other labels (k=v,k2=v2)</label>
            <input id="fleet-extra" v-model="form.extra" class="form-control form-control-sm" />
          </div>
        </div>
        <div class="mt-2">
          <button
            data-requires="operator"
            type="submit"
            class="btn btn-sm btn-primary me-1"
            data-test="fleet-approve-confirm"
            :disabled="busy"
          >
            Approve
          </button>
          <button
            data-requires="viewer"
            type="button"
            class="btn btn-sm btn-outline-secondary"
            @click="approving = null"
          >
            Cancel
          </button>
        </div>
      </form>
    </section>

    <section v-if="tab === 'devices'">
      <div class="row g-2 mb-2">
        <div class="col-md-6">
          <input
            v-model="filter.text"
            class="form-control form-control-sm"
            placeholder="Filter by name or label"
            aria-label="Filter devices"
            data-test="fleet-filter"
          />
        </div>
        <div class="col-md-3">
          <select v-model="filter.status" class="form-select form-select-sm" aria-label="Status">
            <option value="">Any status</option>
            <option
              v-for="s in ['Online', 'Degraded', 'Error', 'Rebooting', 'PoweredOff', 'Unknown']"
              :key="s"
            >
              {{ s }}
            </option>
          </select>
        </div>
      </div>
      <EmptyState v-if="!shown.length" title="No devices." />
      <table v-else class="table table-sm align-middle">
        <thead>
          <tr>
            <th>Device</th>
            <th>Status</th>
            <th>Updated</th>
            <th>Last seen</th>
            <th>Labels</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="d in shown" :key="d.name" data-test="fleet-device">
            <td>
              <button
                data-requires="viewer"
                class="btn btn-link btn-sm p-0 mono"
                @click="showDevice(d.name)"
              >
                {{ d.name }}
              </button>
            </td>
            <td>
              <span class="badge" :class="summaryBadge(d.summary)">{{ d.summary || '—' }}</span>
            </td>
            <td>
              <span class="badge" :class="summaryBadge(d.updated)">{{ d.updated || '—' }}</span>
            </td>
            <td class="small">{{ d.lastSeen || '—' }}</td>
            <td class="small">{{ labelList(d.labels).join(', ') }}</td>
          </tr>
        </tbody>
      </table>
      <div v-if="selected" class="card card-body" data-test="fleet-device-detail">
        <h2 class="h6 mono">{{ selected.metadata.name }}</h2>
        <dl class="row small mb-2">
          <dt class="col-3">OS image</dt>
          <dd class="col-9 mono">{{ selected.status?.os?.image || '—' }}</dd>
          <dt class="col-3">Owner</dt>
          <dd class="col-9">{{ selected.metadata.owner || '—' }}</dd>
        </dl>
        <div v-if="health" class="mb-2 small" data-test="fleet-device-health">
          <div v-if="!health.available" class="text-body-secondary">{{ health.message }}</div>
          <dl v-else class="row mb-0">
            <dt class="col-3">Last report</dt>
            <dd class="col-9" :class="health.stale ? 'text-danger' : ''">
              {{ health.lastReport || 'never' }}<span v-if="health.stale"> (stale)</span>
            </dd>
            <dt class="col-3">CPU / memory / disk</dt>
            <dd class="col-9">
              {{ pct(health.cpuPercent) }} / {{ pct(health.memoryPercent) }} /
              {{ pct(health.diskPercent) }}
            </dd>
            <dt class="col-3">Battery / temperature</dt>
            <dd class="col-9">
              {{ pct(health.batteryPercent) }} /
              {{ health.temperatureC === undefined ? '—' : health.temperatureC.toFixed(0) + ' °C' }}
            </dd>
          </dl>
        </div>
        <form class="input-group input-group-sm mb-2" @submit.prevent="saveLabels">
          <input
            v-model="labelEdit"
            class="form-control"
            aria-label="Labels"
            data-test="fleet-labels"
          />
          <button
            data-requires="operator"
            type="submit"
            class="btn btn-outline-primary"
            data-test="fleet-labels-save"
            :disabled="busy"
          >
            Save labels
          </button>
        </form>
        <div v-if="rendered" class="small mb-2" data-test="fleet-drift">
          <strong>Rendered spec</strong>
          ({{ rendered.base
          }}<template v-if="rendered.templateVersion"> {{ rendered.templateVersion }}</template
          >)
          <span v-if="rendered.outdated" class="badge text-bg-warning"
            >fleet is at {{ rendered.fleetTemplateVersion }}</span
          >
          <span v-if="rendered.conflictPaused" class="badge text-bg-danger">paused</span>
          <span v-if="!rendered.diff.length"> — no drift</span>
          <ul v-else class="mono mb-0">
            <li v-for="c in rendered.diff" :key="c.path">
              {{ c.op }} {{ c.path }}<em v-if="c.parameterized"> (parameterized)</em>
            </li>
          </ul>
        </div>
        <div class="d-flex flex-wrap gap-2 mb-2">
          <button
            data-requires="operator"
            type="button"
            class="btn btn-sm btn-outline-primary"
            data-test="fleet-resume"
            @click="resumeDevice"
          >
            Resume
          </button>
          <button
            data-requires="operator"
            type="button"
            class="btn btn-sm btn-outline-secondary"
            data-test="fleet-console-toggle"
            @click="showConsole = !showConsole"
          >
            Console
          </button>
          <form class="input-group input-group-sm w-auto" @submit.prevent="decommission">
            <select v-model="decomTarget" class="form-select" aria-label="Decommission target">
              <option value="Unenroll">Unenroll</option>
              <option value="FactoryReset">FactoryReset</option>
            </select>
            <input
              v-model="decomConfirm"
              class="form-control"
              :placeholder="`type ${selected.metadata.name}`"
              aria-label="Confirm device name"
              data-test="fleet-decom-confirm"
            />
            <button
              data-requires="operator"
              type="submit"
              class="btn btn-outline-danger"
              data-test="fleet-decommission"
              :disabled="decomConfirm !== selected.metadata.name"
            >
              Decommission
            </button>
          </form>
        </div>
        <p v-if="deviceMsg" class="small" data-test="fleet-device-msg">{{ deviceMsg }}</p>
        <DeviceConsole v-if="showConsole" :device="selected.metadata.name" class="mb-2" />
        <ul class="small mb-0">
          <li v-for="(e, i) in deviceEvents" :key="i">
            {{ e.metadata.creationTimestamp }} {{ e.reason }}: {{ e.message }}
          </li>
        </ul>
      </div>
    </section>

    <section v-if="tab === 'fleets'">
      <FleetFleets />
    </section>

    <section v-if="tab === 'bundle'">
      <form class="row g-2 mb-3" @submit.prevent="createBundle">
        <div class="col-md-2">
          <label class="form-label small" for="bundle-ttl">Valid for</label>
          <input id="bundle-ttl" v-model="bundleForm.ttl" class="form-control form-control-sm" />
        </div>
        <div class="col-md-6">
          <label class="form-label small" for="bundle-labels">Default labels (k=v,…)</label>
          <input
            id="bundle-labels"
            v-model="bundleForm.labels"
            class="form-control form-control-sm"
          />
        </div>
        <div class="col-md-2 d-flex align-items-end">
          <button
            data-requires="operator"
            type="submit"
            class="btn btn-sm btn-primary"
            data-test="fleet-bundle-create"
            :disabled="busy"
          >
            Create bundle
          </button>
        </div>
      </form>
      <div v-if="bundle" data-test="fleet-bundle">
        <p class="small">Certificate {{ bundle.csrName }} expires {{ bundle.expiresAt }}.</p>
        <div class="row">
          <div class="col-md-4 text-center">
            <img
              :src="'data:image/png;base64,' + bundle.qrPNG"
              alt="QR code of the install command"
              class="img-fluid"
            />
            <p class="small">Single use, expires {{ bundle.installExpiresAt }}</p>
          </div>
          <div class="col-md-8">
            <h3 class="h6">Install command</h3>
            <pre class="small mono" data-test="fleet-install">{{ bundle.installCommand }}</pre>
            <h3 class="h6">/etc/flightctl/config.yaml</h3>
            <pre class="small mono">{{ bundle.configYAML }}</pre>
            <h3 class="h6">Ignition</h3>
            <pre class="small mono">{{ bundle.ignition }}</pre>
          </div>
        </div>
      </div>
    </section>

    <section v-if="tab === 'events'">
      <form class="row g-2 mb-2" @submit.prevent="loadEvents">
        <div class="col-md-3">
          <input
            v-model="eventQuery.device"
            class="form-control form-control-sm"
            placeholder="Device"
            aria-label="Device"
          />
        </div>
        <div class="col-md-3">
          <input
            v-model="eventQuery.reason"
            class="form-control form-control-sm"
            placeholder="Reason"
            aria-label="Reason"
          />
        </div>
        <div class="col-md-2">
          <input
            v-model="eventQuery.since"
            class="form-control form-control-sm"
            aria-label="Since"
          />
        </div>
        <div class="col-md-2">
          <button
            data-requires="viewer"
            type="submit"
            class="btn btn-sm btn-outline-secondary search-btn"
            data-test="fleet-events-load"
          >
            Search
          </button>
        </div>
      </form>
      <table class="table table-sm small">
        <tbody>
          <tr v-for="(e, i) in events" :key="i" data-test="fleet-event">
            <td>{{ e.metadata.creationTimestamp }}</td>
            <td>{{ e.involvedObject.kind }}/{{ e.involvedObject.name }}</td>
            <td>{{ e.reason }}</td>
            <td>{{ e.message }}</td>
          </tr>
        </tbody>
      </table>
    </section>
  </div>
</template>
