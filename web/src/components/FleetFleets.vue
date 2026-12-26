<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import {
  fleetCreate,
  fleetFleets,
  fleetGet,
  fleetReplace,
  fleetResume,
  fleetRollback,
  fleetVersions
} from '@/api'
import type {
  FleetDetail,
  FleetTemplateVersion,
  FleetWriteResult,
  FlightctlBatch,
  FlightctlFleet
} from '@/types'
import ErrorAlert from '@/components/ErrorAlert.vue'
import ImageCheckPanel from '@/components/ImageCheckPanel.vue'
import { ApiError, fleetImageCheck, fleetStatus, fleetTelemetryProvider } from '@/api'
import type { ImageCheckReport } from '@/types'
import { setTelemetry, hasTelemetry } from '@/utils/fleet'

/**
 * Fleets, their rollout progress per batch, template version history,
 * rollback/resume (typed confirmation) and a batch-sequence editor.
 * GitOps-managed fleets get a merge patch to commit instead of a write.
 */
const fleets = ref<FlightctlFleet[]>([])
const detail = ref<FleetDetail | null>(null)
const versions = ref<FleetTemplateVersion[]>([])
const error = ref('')
const notice = ref('')
const gitops = ref<FleetWriteResult['gitops'] | null>(null)
const busy = ref(false)
const confirmName = ref('')
const rollbackTo = ref('')
const threshold = ref('')

// Editor state.
const editing = ref(false)
const creating = ref(false)
const draft = ref('')
const batches = ref<Array<{ selector: string; limit: string; successThreshold: string }>>([])
const fleetThreshold = ref('')
// Image check of the edited OS image and the typed override.
const imageReport = ref<ImageCheckReport | null>(null)
const override = ref('')
const fleetDomain = ref('')
const telemetryOn = ref(false)

async function loadStatus() {
  try {
    const st = await fleetStatus()
    fleetDomain.value = st.telemetry ? (st.domain ?? '') : ''
  } catch {
    fleetDomain.value = ''
  }
}

function draftImage(): string {
  try {
    const f = JSON.parse(draft.value) as FlightctlFleet
    return (f.spec?.template?.spec?.os as { image?: string } | undefined)?.image ?? ''
  } catch {
    return ''
  }
}

async function checkImage() {
  const img = draftImage()
  if (!img) return
  try {
    const r = await fleetImageCheck(img)
    imageReport.value = r.report ?? null
  } catch (e) {
    error.value = String(e)
  }
}

async function toggleTelemetry() {
  try {
    const f = JSON.parse(draft.value) as FlightctlFleet
    const p = telemetryOn.value ? (await fleetTelemetryProvider()).provider : null
    setTelemetry(f, p)
    draft.value = JSON.stringify(f, null, 2)
  } catch (e) {
    error.value = 'fleet JSON: ' + String(e)
  }
}

async function load() {
  try {
    fleets.value = await fleetFleets()
  } catch (e) {
    error.value = String(e)
  }
}

async function open(name: string) {
  error.value = notice.value = ''
  gitops.value = null
  editing.value = creating.value = false
  confirmName.value = rollbackTo.value = threshold.value = ''
  try {
    const [d, v] = await Promise.all([fleetGet(name), fleetVersions(name)])
    detail.value = d
    versions.value = v
  } catch (e) {
    error.value = String(e)
  }
}

const name = computed(() => detail.value?.fleet.metadata.name ?? '')
const confirmed = computed(() => !!name.value && confirmName.value === name.value)
const older = computed(() =>
  versions.value.filter((v) => v.metadata.name !== detail.value?.rollout.templateVersion)
)

function image(v: FleetTemplateVersion): string {
  const os = v.status?.os as { image?: string } | undefined
  return os?.image ?? '-'
}

async function report(p: Promise<FleetWriteResult>, done: string) {
  busy.value = true
  error.value = notice.value = ''
  gitops.value = null
  try {
    const r = await p
    imageReport.value = r.imageCheck ?? null
    override.value = ''
    if (r.mode === 'patch') {
      gitops.value = r.gitops
    } else {
      notice.value = done
      await load()
      if (r.fleet) await open(r.fleet.metadata.name)
    }
  } catch (e) {
    if (e instanceof ApiError && e.details.imageCheck)
      imageReport.value = e.details.imageCheck as ImageCheckReport
    error.value = String(e)
  } finally {
    busy.value = false
  }
}

function rollback() {
  void report(
    fleetRollback(name.value, rollbackTo.value, override.value),
    `rolled back to ${rollbackTo.value}`
  )
}

function resume() {
  void report(fleetResume(name.value, threshold.value, override.value), 'rollout resumed')
}

function selectorString(b: FlightctlBatch): string {
  return Object.entries(b.selector?.matchLabels ?? {})
    .map(([k, v]) => `${k}=${v}`)
    .join(',')
}

function startEdit() {
  const f = detail.value!.fleet
  creating.value = false
  editing.value = true
  const rp = f.spec.rolloutPolicy
  fleetThreshold.value = rp?.successThreshold ?? ''
  batches.value = (rp?.deviceSelection?.sequence ?? []).map((b) => ({
    selector: selectorString(b),
    limit: b.limit === undefined ? '' : String(b.limit),
    successThreshold: b.successThreshold ?? ''
  }))
  const copy = { metadata: { ...f.metadata }, spec: { ...f.spec } }
  delete copy.spec.rolloutPolicy
  draft.value = JSON.stringify(copy, null, 2)
  telemetryOn.value = hasTelemetry(f)
  imageReport.value = null
}

function startCreate() {
  detail.value = null
  creating.value = editing.value = true
  batches.value = []
  fleetThreshold.value = ''
  draft.value = JSON.stringify(
    {
      metadata: { name: '' },
      spec: { selector: { matchLabels: { fleet: '' } }, template: { spec: { os: { image: '' } } } }
    },
    null,
    2
  )
}

function parseSelector(s: string): Record<string, string> {
  const out: Record<string, string> = {}
  for (const part of s.split(',').map((x) => x.trim())) {
    if (!part) continue
    const [k, v = ''] = part.split('=')
    out[(k ?? '').trim()] = v.trim()
  }
  return out
}

function save() {
  let f: FlightctlFleet
  try {
    f = JSON.parse(draft.value) as FlightctlFleet
  } catch (e) {
    error.value = 'fleet JSON: ' + String(e)
    return
  }
  f.spec = f.spec ?? {}
  if (batches.value.length || fleetThreshold.value) {
    f.spec.rolloutPolicy = { ...(detail.value?.fleet.spec.rolloutPolicy ?? {}) }
    delete f.spec.rolloutPolicy.deviceSelection
    if (batches.value.length)
      f.spec.rolloutPolicy.deviceSelection = {
        strategy: 'BatchSequence',
        sequence: batches.value.map((b) => {
          const out: FlightctlBatch = {}
          const sel = parseSelector(b.selector)
          if (Object.keys(sel).length) out.selector = { matchLabels: sel }
          if (b.limit) out.limit = /^\d+$/.test(b.limit) ? Number(b.limit) : b.limit
          if (b.successThreshold) out.successThreshold = b.successThreshold
          return out
        })
      }
    if (fleetThreshold.value) f.spec.rolloutPolicy.successThreshold = fleetThreshold.value
    else delete f.spec.rolloutPolicy.successThreshold
  } else {
    delete f.spec.rolloutPolicy
  }
  void report(
    creating.value ? fleetCreate(f, override.value) : fleetReplace(f, override.value),
    `saved ${f.metadata.name}`
  )
}

const stateClass: Record<string, string> = {
  Complete: 'text-bg-success',
  Active: 'text-bg-primary',
  Suspended: 'text-bg-warning',
  Pending: 'text-bg-secondary'
}

onMounted(() => {
  void load()
  void loadStatus()
})
defineExpose({ load })
</script>

<template>
  <div>
    <ErrorAlert v-if="error" :message="error" />
    <div v-if="notice" class="alert alert-success" data-test="fleets-notice">{{ notice }}</div>
    <div v-if="gitops" class="alert alert-info" data-test="fleets-gitops">
      <p class="mb-1">{{ gitops.message }}</p>
      <p v-if="gitops.repositoryURL" class="mb-1 small mono">
        {{ gitops.repositoryURL }} {{ gitops.targetRevision }} {{ gitops.path }}
      </p>
      <pre v-if="gitops.patch" class="small mb-0" data-test="fleets-patch">{{ gitops.patch }}</pre>
      <ImageCheckPanel v-if="imageReport" :report="imageReport" class="mt-2" />
    </div>

    <div class="d-flex justify-content-between mb-2">
      <h2 class="h6 mb-0">Fleets</h2>
      <button
        class="btn btn-sm btn-outline-primary"
        data-requires="operator"
        data-test="fleet-new"
        @click="startCreate"
      >
        New fleet
      </button>
    </div>
    <table class="table table-sm align-middle">
      <thead>
        <tr>
          <th>Name</th>
          <th>Image</th>
          <th>Version</th>
          <th>GitOps</th>
        </tr>
      </thead>
      <tbody>
        <tr v-for="f in fleets" :key="f.metadata.name" data-test="fleet-row">
          <td>
            <button
              data-requires="viewer"
              class="btn btn-link btn-sm p-0"
              @click="open(f.metadata.name)"
            >
              {{ f.metadata.name }}
            </button>
          </td>
          <td class="mono small">{{ f.osImage || '-' }}</td>
          <td>{{ f.metadata.annotations?.['fleet-controller/templateVersion'] ?? '-' }}</td>
          <td>{{ f.managedBy || '-' }}</td>
        </tr>
      </tbody>
    </table>

    <div v-if="detail && !editing" class="card card-body mb-3" data-test="fleet-detail">
      <div class="d-flex justify-content-between">
        <h3 class="h6 mono">{{ name }}</h3>
        <button
          class="btn btn-sm btn-outline-secondary"
          data-requires="operator"
          data-test="fleet-edit"
          @click="startEdit"
        >
          Edit
        </button>
      </div>
      <p v-if="detail.managedBy" class="small text-body-secondary">
        Synced from Git by ResourceSync {{ detail.managedBy }}: changes produce a patch to commit.
      </p>
      <p data-test="fleet-rollout-state">
        Rollout: <strong>{{ detail.rollout.state }}</strong>
        <span v-if="detail.rollout.batchName"> ({{ detail.rollout.batchName }})</span> · version
        {{ detail.rollout.templateVersion || '-' }} · {{ detail.rollout.upToDate }}/{{
          detail.rollout.devices
        }}
        up to date
      </p>
      <p v-if="detail.rollout.message" class="small">{{ detail.rollout.message }}</p>
      <p v-if="detail.rollout.lastBatchReport" class="small">
        Last batch {{ detail.rollout.lastBatchReport.batchName }}:
        {{ detail.rollout.lastBatchReport.successPercentage }}% ({{
          detail.rollout.lastBatchReport.successful
        }}/{{ detail.rollout.lastBatchReport.total }},
        {{ detail.rollout.lastBatchReport.failed }} failed,
        {{ detail.rollout.lastBatchReport.timedOut }} timed out)
      </p>
      <table v-if="detail.rollout.batches.length" class="table table-sm small">
        <thead>
          <tr>
            <th>Batch</th>
            <th>State</th>
            <th>Selector</th>
            <th>Limit</th>
            <th>Threshold</th>
            <th>Updated</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="b in detail.rollout.batches" :key="b.index" data-test="fleet-batch">
            <td>{{ b.name }}</td>
            <td>
              <span class="badge" :class="stateClass[b.state]">{{ b.state }}</span>
            </td>
            <td class="mono">{{ b.selector || '(all)' }}</td>
            <td>{{ b.limit || '-' }}</td>
            <td>{{ b.successThreshold }}</td>
            <td>
              <div class="progress" style="min-width: 6rem">
                <div
                  class="progress-bar"
                  :style="{ width: (b.matching ? (100 * b.updated) / b.matching : 0) + '%' }"
                >
                  {{ b.updated }}/{{ b.matching }}
                </div>
              </div>
            </td>
          </tr>
        </tbody>
      </table>

      <h4 class="h6">Template versions</h4>
      <ul class="small" data-test="fleet-versions">
        <li v-for="v in versions" :key="v.metadata.name">
          <span class="mono">{{ v.metadata.name }}</span> {{ image(v) }}
          <span v-if="v.metadata.name === detail.rollout.templateVersion" class="badge text-bg-info"
            >current</span
          >
        </li>
      </ul>

      <div class="row g-2 align-items-end" data-requires="operator">
        <div class="col-auto">
          <label class="form-label small">Type {{ name }} to confirm</label>
          <input
            v-model="confirmName"
            class="form-control form-control-sm"
            data-test="fleet-confirm"
          />
        </div>
        <div class="col-auto">
          <select
            v-model="rollbackTo"
            class="form-select form-select-sm"
            data-test="fleet-rollback-to"
          >
            <option value="">Roll back to…</option>
            <option v-for="v in older" :key="v.metadata.name" :value="v.metadata.name">
              {{ v.metadata.name }}
            </option>
          </select>
        </div>
        <div class="col-auto">
          <button
            data-requires="operator"
            class="btn btn-sm btn-danger"
            data-test="fleet-rollback"
            :disabled="!confirmed || !rollbackTo || busy"
            @click="rollback"
          >
            Roll back
          </button>
        </div>
        <div class="col-auto">
          <input
            v-model="threshold"
            class="form-control form-control-sm"
            placeholder="threshold (e.g. 50%)"
            data-test="fleet-threshold"
          />
        </div>
        <div class="col-auto">
          <button
            data-requires="operator"
            class="btn btn-sm btn-warning"
            data-test="fleet-resume"
            :disabled="!confirmed || !detail.rollout.canResume || busy"
            :title="detail.rollout.resumeReason"
            @click="resume"
          >
            Resume
          </button>
        </div>
      </div>
      <template v-if="!editing && imageReport">
        <ImageCheckPanel :report="imageReport" class="mt-2" />
        <div
          v-if="imageReport.decision.blocked || imageReport.state === 'error'"
          data-test="fleet-rollout-override"
        >
          <label class="form-label small">
            Type the image to roll back or resume onto it anyway (audited)
          </label>
          <input
            v-model="override"
            class="form-control form-control-sm mono"
            data-test="fleet-rollout-override-input"
          />
        </div>
      </template>
      <p class="small text-body-secondary mt-2 mb-0">
        Flight Control has no pause: batches advance while each meets its success threshold. A
        suspended batch resumes by lowering the fleet success threshold.
      </p>
    </div>

    <div v-if="editing" class="card card-body mb-3" data-test="fleet-editor">
      <h3 class="h6">{{ creating ? 'New fleet' : 'Edit ' + name }}</h3>
      <label class="form-label small">Fleet (JSON, without rolloutPolicy)</label>
      <textarea
        v-model="draft"
        rows="12"
        class="form-control mono small"
        data-test="fleet-draft"
      ></textarea>
      <div class="d-flex gap-2 align-items-center mt-2">
        <button
          class="btn btn-sm btn-outline-secondary"
          data-requires="operator"
          data-test="fleet-check-image"
          @click="checkImage"
        >
          Check image
        </button>
        <label v-if="fleetDomain" class="form-check-label small">
          <input
            v-model="telemetryOn"
            type="checkbox"
            class="form-check-input"
            data-test="fleet-telemetry"
            @change="void toggleTelemetry()"
          />
          Workstation telemetry (otelcol config)
        </label>
      </div>
      <ImageCheckPanel v-if="imageReport" :report="imageReport" class="mt-2" />
      <div v-if="imageReport && (imageReport.decision.blocked || imageReport.state === 'error')">
        <label class="form-label small"> Type the image to roll it out anyway (audited) </label>
        <input
          v-model="override"
          class="form-control form-control-sm mono"
          data-test="fleet-image-override"
        />
      </div>
      <h4 class="h6 mt-3">Rollout batches</h4>
      <div v-for="(b, i) in batches" :key="i" class="row g-2 mb-1" data-test="fleet-batch-edit">
        <div class="col">
          <input
            v-model="b.selector"
            class="form-control form-control-sm"
            placeholder="ring=canary"
          />
        </div>
        <div class="col-2">
          <input
            v-model="b.limit"
            class="form-control form-control-sm"
            placeholder="limit (5 or 20%)"
          />
        </div>
        <div class="col-2">
          <input
            v-model="b.successThreshold"
            class="form-control form-control-sm"
            placeholder="threshold %"
          />
        </div>
        <div class="col-auto">
          <button
            data-requires="operator"
            class="btn btn-sm btn-outline-danger"
            @click="batches.splice(i, 1)"
          >
            ×
          </button>
        </div>
      </div>
      <div class="d-flex gap-2 mt-1">
        <button
          data-requires="operator"
          class="btn btn-sm btn-outline-secondary"
          data-test="fleet-add-batch"
          @click="batches.push({ selector: '', limit: '', successThreshold: '' })"
        >
          Add batch
        </button>
        <input
          v-model="fleetThreshold"
          class="form-control form-control-sm w-auto"
          placeholder="fleet threshold (90%)"
          data-test="fleet-success-threshold"
        />
      </div>
      <p class="small text-body-secondary mt-2">
        Remaining devices form a final implicit batch. Changing batches restarts an in-progress
        rollout.
      </p>
      <div class="d-flex gap-2">
        <button
          data-requires="operator"
          class="btn btn-sm btn-primary"
          data-test="fleet-save"
          :disabled="busy"
          @click="save"
        >
          Save
        </button>
        <button data-requires="operator" class="btn btn-sm btn-secondary" @click="editing = false">
          Cancel
        </button>
      </div>
    </div>
  </div>
</template>
