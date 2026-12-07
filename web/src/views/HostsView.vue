<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { apiGet, apiPost, getBootyData, getInfo, getPowerStatus, errorMessage } from '@/api'
import type { FleetTokenResponse, PlatformMode, PlatformStatusResponse } from '@/types/platform'
import {
  AUTOPILOT_HOST_LABEL,
  autopilotHostState,
  fleetTargets,
  hostReporting,
  hostTarget,
  normalizeBootyData,
  normalizeHost,
  registerPayload,
  versionMatch,
  type BootyData,
  type FleetTargets,
  type Host,
  type HostPower,
  type PowerCapabilities,
  type RegisterResponse,
  type StatusResponse,
  type UnknownHost
} from '@/types'
import { formatAbsolute, formatRelative } from '@/utils/time'
import {
  HOST_STATUS_LABEL,
  hostStatus,
  ignitionPreviewUrl,
  splitRunning,
  type RunningLabel
} from '@/utils/fleet'
import ErrorAlert from '@/components/ErrorAlert.vue'
import LoadingState from '@/components/LoadingState.vue'
import EmptyState from '@/components/EmptyState.vue'
import HostForm from '@/components/HostForm.vue'
import PowerBadge from '@/components/PowerBadge.vue'
import PowerActions from '@/components/PowerActions.vue'
import NoAgentBadge from '@/components/NoAgentBadge.vue'
import { isLastUpWorker } from '@/utils/power'

const hostData = ref<BootyData>(normalizeBootyData(null))
const targets = ref<FleetTargets>({})
const now = ref(new Date())
const loading = ref(true)
const error = ref('')

const drafts = reactive<Record<string, Host>>({})
const rowErrors = reactive<Record<string, string>>({})
const busy = reactive<Record<string, boolean>>({})
const confirmingDelete = reactive<Record<string, boolean>>({})
const confirmingPower = reactive<Record<string, boolean>>({})
const powerCapabilities = ref<PowerCapabilities | null>(null)
const platformMode = ref<PlatformMode | ''>('')
const tokenBusy = ref(false)
const tokenError = ref('')
const mintedToken = ref<FleetTokenResponse | null>(null)
const joinCopied = ref(false)

async function loadPlatformMode() {
  try {
    const res = await apiGet<PlatformStatusResponse>('/platform/status')
    platformMode.value = res.state?.mode ?? ''
  } catch {
    platformMode.value = ''
  }
}

async function mintJoinToken() {
  tokenBusy.value = true
  tokenError.value = ''
  joinCopied.value = false
  try {
    mintedToken.value = await apiPost<FleetTokenResponse>('/fleet/token', {
      ttl: '1h',
      note: 'Web UI'
    })
  } catch (err) {
    tokenError.value = errorMessage(err)
  } finally {
    tokenBusy.value = false
  }
}

async function copyJoinCommand() {
  const cmd = mintedToken.value?.joinCommand
  if (!cmd || !navigator.clipboard) return
  try {
    await navigator.clipboard.writeText(cmd)
    joinCopied.value = true
  } catch {
    // ignore clipboard failures in headless environments
  }
}

const hosts = computed(() =>
  Object.entries(hostData.value.hosts).sort(([, a], [, b]) =>
    (a.hostname || a.mac).localeCompare(b.hostname || b.mac)
  )
)
const unknownHosts = computed(() =>
  Object.entries(hostData.value.unknownHosts).sort(
    ([, a], [, b]) => new Date(b.lastSeen).getTime() - new Date(a.lastSeen).getTime()
  )
)

function clearRowState(mac: string) {
  delete drafts[mac]
  delete rowErrors[mac]
  delete busy[mac]
  delete confirmingDelete[mac]
  delete confirmingPower[mac]
}

async function loadPower() {
  try {
    powerCapabilities.value = (await getPowerStatus()).capabilities
  } catch {
    powerCapabilities.value = null
  }
}

async function loadTargets() {
  try {
    targets.value = fleetTargets(await getInfo())
  } catch {
    targets.value = {}
  }
}

async function load() {
  loading.value = true
  error.value = ''
  now.value = new Date()
  const power = loadPower()
  const info = loadTargets()
  try {
    hostData.value = await getBootyData()
  } catch (err) {
    error.value = errorMessage(err)
  } finally {
    loading.value = false
  }
  await Promise.all([power, info])
}

const hostList = computed(() => Object.values(hostData.value.hosts))

function lastUpWorker(host: Host): boolean {
  return isLastUpWorker(host, hostList.value)
}

function powerUpdated(mac: string, power: HostPower) {
  const host = hostData.value.hosts[mac]
  if (!host) return
  hostData.value = {
    ...hostData.value,
    hosts: { ...hostData.value.hosts, [mac]: { ...host, power } }
  }
}

function startEdit(mac: string, host: Host) {
  delete rowErrors[mac]
  delete confirmingDelete[mac]
  drafts[mac] = { ...host, mac }
}

function startRegister(mac: string, unknown: UnknownHost) {
  delete rowErrors[mac]
  drafts[mac] = {
    mac,
    hostname: '',
    ip: unknown.ip,
    booted: '',
    ignitionFile: '',
    os: '',
    ostreeImage: '',
    installDisk: '',
    doInstall: false,
    running: '',
    lastCheck: '',
    rebootPending: false
  }
}

function cancel(mac: string) {
  clearRowState(mac)
}

async function save(mac: string) {
  const draft = drafts[mac]
  if (!draft) return
  busy[mac] = true
  rowErrors[mac] = ''
  try {
    const { host } = await apiPost<RegisterResponse>('/register', registerPayload(draft))
    const saved = normalizeHost(host ?? draft)
    const nextHosts = { ...hostData.value.hosts }
    if (mac !== saved.mac) delete nextHosts[mac]
    nextHosts[saved.mac] = saved
    const nextUnknown = { ...hostData.value.unknownHosts }
    delete nextUnknown[mac]
    delete nextUnknown[saved.mac]
    hostData.value = { hosts: nextHosts, unknownHosts: nextUnknown }
    clearRowState(mac)
  } catch (err) {
    rowErrors[mac] = errorMessage(err)
    busy[mac] = false
  }
}

async function remove(mac: string) {
  busy[mac] = true
  rowErrors[mac] = ''
  try {
    await apiPost<StatusResponse>('/unregister', { mac })
    const nextHosts = { ...hostData.value.hosts }
    delete nextHosts[mac]
    hostData.value = { ...hostData.value, hosts: nextHosts }
    clearRowState(mac)
  } catch (err) {
    rowErrors[mac] = errorMessage(err)
    busy[mac] = false
    delete confirmingDelete[mac]
  }
}

const runningLabels = computed(() => {
  const labels: Record<string, RunningLabel> = {}
  for (const [mac, host] of hosts.value) {
    const label = splitRunning(host.running)
    if (label) labels[mac] = label
  }
  return labels
})

const reporting = computed(() => {
  const states: Record<string, ReturnType<typeof hostReporting>> = {}
  for (const [mac, host] of hosts.value) states[mac] = hostReporting(host, now.value)
  return states
})

interface HostMatch {
  match: ReturnType<typeof versionMatch>
  target: string
}

const NO_MATCH: HostMatch = { match: 'unknown', target: '' }

const matches = computed(() => {
  const result: Record<string, HostMatch> = {}
  for (const [mac, host] of hosts.value) {
    result[mac] = {
      match: versionMatch(host, targets.value),
      target: hostTarget(host, targets.value)
    }
  }
  return result
})

function matchFor(mac: string): HostMatch {
  return matches.value[mac] ?? NO_MATCH
}

onMounted(() => {
  void load()
  void loadPlatformMode()
})
</script>

<template>
  <div>
    <div class="page-header">
      <h2>Hosts</h2>
      <button
        data-requires="viewer"
        type="button"
        class="btn btn-sm btn-outline-secondary"
        :disabled="loading"
        @click="load"
      >
        Refresh
      </button>
    </div>

    <ErrorAlert v-if="error" :message="error" @retry="load" />
    <LoadingState v-if="loading" label="Loading hosts…" />

    <template v-else>
      <div
        v-if="platformMode === 'fleet'"
        class="panel mb-3 fade-in"
        data-testid="fleet-enrollment-panel"
      >
        <div class="d-flex flex-wrap justify-content-between align-items-center gap-2">
          <div>
            <h5 class="mb-1">Join a Linux Node to This Fleet</h5>
            <p class="small text-secondary mb-0">
              Generate a one-time enrollment token and run the command on any Ubuntu, Debian,
              Fedora, Arch, Flatcar, or CoreOS host.
            </p>
          </div>
          <button
            data-requires="operator"
            type="button"
            class="btn btn-sm btn-primary"
            :disabled="tokenBusy"
            data-testid="mint-token-btn"
            @click="mintJoinToken"
          >
            {{ tokenBusy ? 'Generating…' : 'Generate Join Command' }}
          </button>
        </div>
        <div v-if="tokenError" class="alert alert-danger py-2 small mt-2 mb-0">
          {{ tokenError }}
        </div>
        <div v-if="mintedToken" class="mt-3 p-2 bg-body-tertiary rounded border">
          <div class="d-flex justify-content-between align-items-center gap-2">
            <code class="small text-break" data-testid="join-command">{{
              mintedToken.joinCommand
            }}</code>
            <button
              data-requires="viewer"
              type="button"
              class="btn btn-sm btn-outline-secondary text-nowrap"
              @click="copyJoinCommand"
            >
              {{ joinCopied ? 'Copied' : 'Copy' }}
            </button>
          </div>
          <div class="small text-secondary mt-1">
            Expires at {{ mintedToken.expiresAt }} (single-use; consumed on successful enrollment)
          </div>
        </div>
      </div>

      <div class="section-title">Registered</div>
      <div class="panel table-panel fade-in">
        <table v-if="hosts.length" class="table table-hover align-middle" data-testid="hosts-table">
          <thead>
            <tr>
              <th scope="col">MAC</th>
              <th scope="col">Host</th>
              <th scope="col">IP</th>
              <th scope="col">OS</th>
              <th scope="col">Running</th>
              <th scope="col">Last check</th>
              <th scope="col">Last boot</th>
              <th scope="col">Power</th>
              <th scope="col" class="text-end">Actions</th>
            </tr>
          </thead>
          <tbody>
            <template v-for="[mac, host] in hosts" :key="mac">
              <tr :data-mac="mac" :class="{ 'table-active': drafts[mac] }">
                <td>
                  <a
                    class="mono"
                    :href="ignitionPreviewUrl(mac)"
                    target="_blank"
                    rel="noopener noreferrer"
                    title="Open merged Ignition preview (builtin + user config)"
                    data-preview="merged"
                  >
                    {{ mac }}
                  </a>
                  <div class="preview-parts small">
                    <a
                      :href="ignitionPreviewUrl(mac, 'user')"
                      target="_blank"
                      rel="noopener noreferrer"
                      title="Preview only the user's Ignition config"
                      data-preview="user"
                      >user config</a
                    >
                    <span aria-hidden="true">·</span>
                    <a
                      :href="ignitionPreviewUrl(mac, 'builtin')"
                      target="_blank"
                      rel="noopener noreferrer"
                      title="Preview only Booty's builtin Ignition fragment"
                      data-preview="builtin"
                      >builtin</a
                    >
                  </div>
                </td>
                <td>
                  <div class="host-name">
                    <span>{{ host.hostname || '—' }}</span>
                    <span
                      v-if="reporting[mac] !== 'never'"
                      class="badge"
                      :class="HOST_STATUS_LABEL[hostStatus(host)].badge"
                      :data-status="hostStatus(host)"
                      data-testid="host-status"
                    >
                      {{ HOST_STATUS_LABEL[hostStatus(host)].text }}
                    </span>
                    <PowerBadge :power="host.power" />
                  </div>
                  <div class="host-config small text-secondary" data-testid="host-config">
                    <span class="mono" title="Ignition file">{{
                      host.ignitionFile || 'default ignition'
                    }}</span>
                    <span
                      v-if="host.ostreeImage"
                      class="mono truncate ostree"
                      :title="`OSTree image: ${host.ostreeImage}`"
                    >
                      {{ host.ostreeImage }}
                    </span>
                    <span
                      v-if="host.installDisk"
                      class="mono install-disk"
                      :title="`Install disk: ${host.installDisk} (wiped on install)`"
                      data-testid="host-install-disk"
                    >
                      disk {{ host.installDisk }}
                    </span>
                    <span v-if="host.doInstall" class="badge text-bg-warning">Install</span>
                    <span
                      v-if="host.role === 'control-plane'"
                      class="badge text-bg-light border"
                      title="Cluster role"
                      data-testid="host-role"
                    >
                      control-plane
                    </span>
                    <span
                      v-if="host.canary"
                      class="badge text-bg-light border"
                      title="Autopilot canary: gets a new Bluefin release first under --autopilot=full"
                      data-testid="host-canary"
                    >
                      canary
                    </span>
                    <span
                      v-if="host.autopilot && autopilotHostState(host.autopilot) !== 'idle'"
                      class="badge"
                      :class="AUTOPILOT_HOST_LABEL[autopilotHostState(host.autopilot)].badge"
                      :title="`Autopilot: ${host.autopilot.state}${host.autopilot.attempt ? `, attempt ${host.autopilot.attempt}` : ''}${host.autopilot.class ? ` (${host.autopilot.class})` : ''}${host.autopilot.target ? ` into ${host.autopilot.target}` : ''}`"
                      :data-state="autopilotHostState(host.autopilot)"
                      data-testid="host-autopilot"
                    >
                      {{ AUTOPILOT_HOST_LABEL[autopilotHostState(host.autopilot)].text
                      }}<template v-if="host.autopilot.attempt">
                        #{{ host.autopilot.attempt }}</template
                      >
                    </span>
                  </div>
                </td>
                <td class="mono">{{ host.ip || '—' }}</td>
                <td>
                  <div class="os-cell">
                    <span v-if="host.os" class="badge text-bg-light border">{{ host.os }}</span>
                    <span v-else class="text-secondary">default</span>
                    <span
                      v-if="host.secureBoot"
                      class="badge text-bg-light border secure-boot"
                      title="Last boot script fetched through the Secure Boot path (UEFI HTTP Boot, signed iPXE)"
                      data-testid="host-secure-boot"
                    >
                      <svg
                        class="secure-boot-icon"
                        viewBox="0 0 16 16"
                        aria-hidden="true"
                        focusable="false"
                      >
                        <path
                          d="M8 .5 2 2.8v4.4c0 3.6 2.6 6.6 6 7.8 3.4-1.2 6-4.2 6-7.8V2.8L8 .5Zm2.7 5.2-3.2 3.6a.6.6 0 0 1-.9 0L5.3 8a.6.6 0 1 1 .9-.8l.9.9 2.7-3.1a.6.6 0 1 1 .9.7Z"
                        />
                      </svg>
                      Secure Boot
                    </span>
                  </div>
                </td>
                <td data-testid="host-running" :data-reporting="reporting[mac]">
                  <NoAgentBadge v-if="reporting[mac] === 'never'" />
                  <template v-else-if="runningLabels[mac]">
                    <div class="running-line">
                      <span class="mono truncate running" :title="host.running">
                        {{ runningLabels[mac].image }}
                      </span>
                      <span
                        v-if="matchFor(mac).match === 'match'"
                        class="version-match version-match--ok"
                        :title="`Running the target release ${matchFor(mac).target}`"
                        data-testid="host-version-match"
                        data-match="match"
                        aria-label="on target"
                        >✓</span
                      >
                      <span
                        v-else-if="matchFor(mac).match === 'behind'"
                        class="badge text-bg-warning version-behind"
                        :title="`Target release is ${matchFor(mac).target}; the host runs ${host.running}`"
                        data-testid="host-version-match"
                        data-match="behind"
                      >
                        behind {{ matchFor(mac).target }}
                      </span>
                    </div>
                    <div
                      v-if="runningLabels[mac].digest"
                      class="mono small text-secondary"
                      :title="runningLabels[mac].digest"
                    >
                      @{{ runningLabels[mac].shortDigest }}
                    </div>
                    <div
                      v-if="reporting[mac] === 'stale'"
                      class="small version-stale"
                      :title="`Last check-in ${formatAbsolute(host.lastCheck)}; the agent reports every 10 min`"
                      data-testid="host-stale"
                    >
                      last seen {{ formatRelative(host.lastCheck, now) }}
                    </div>
                  </template>
                  <span v-else class="text-secondary" title="Reporting, but no version yet">—</span>
                </td>
                <td data-testid="host-last-check">
                  <span :title="formatAbsolute(host.lastCheck)">{{
                    formatRelative(host.lastCheck)
                  }}</span>
                </td>
                <td>
                  <span :title="formatAbsolute(host.booted)">{{
                    formatRelative(host.booted)
                  }}</span>
                </td>
                <td class="power-cell">
                  <PowerActions
                    :host="host"
                    :capabilities="powerCapabilities"
                    :last-up-worker="lastUpWorker(host)"
                    :disabled="Boolean(busy[mac]) || Boolean(drafts[mac])"
                    @updated="powerUpdated(mac, $event)"
                    @confirming="confirmingPower[mac] = $event"
                  />
                </td>
                <td class="text-end text-nowrap">
                  <template v-if="!drafts[mac] && !confirmingDelete[mac]">
                    <button
                      data-requires="operator"
                      type="button"
                      class="btn btn-sm btn-outline-secondary me-1"
                      :disabled="busy[mac] || confirmingPower[mac]"
                      data-action="edit"
                      @click="startEdit(mac, host)"
                    >
                      Edit
                    </button>
                    <button
                      data-requires="operator"
                      type="button"
                      class="btn btn-sm btn-outline-danger"
                      :disabled="busy[mac] || confirmingPower[mac]"
                      data-action="delete"
                      @click="confirmingDelete[mac] = true"
                    >
                      Delete
                    </button>
                  </template>
                  <template v-else-if="confirmingDelete[mac]">
                    <span class="small text-secondary me-2"
                      >Unregister {{ host.hostname || mac }}?</span
                    >
                    <button
                      data-requires="viewer"
                      type="button"
                      class="btn btn-sm btn-outline-secondary me-1"
                      :disabled="busy[mac]"
                      data-action="delete-cancel"
                      @click="cancel(mac)"
                    >
                      Keep
                    </button>
                    <button
                      data-requires="operator"
                      type="button"
                      class="btn btn-sm btn-danger"
                      :disabled="busy[mac]"
                      data-action="delete-confirm"
                      @click="remove(mac)"
                    >
                      <span
                        v-if="busy[mac]"
                        class="spinner-border spinner-border-sm me-1"
                        aria-hidden="true"
                      ></span>
                      Unregister
                    </button>
                  </template>
                  <span v-else class="small text-secondary">Editing…</span>
                </td>
              </tr>
              <tr v-if="rowErrors[mac] && !drafts[mac]" :data-mac-error="mac">
                <td colspan="9" class="pt-0 border-top-0">
                  <div class="row-error" data-testid="row-error">{{ rowErrors[mac] }}</div>
                </td>
              </tr>
              <tr v-if="drafts[mac]" class="table-active" :data-mac-edit="mac">
                <td colspan="9" class="pt-0 border-top-0">
                  <HostForm
                    v-model="drafts[mac]"
                    :busy="Boolean(busy[mac])"
                    :error="rowErrors[mac] ?? ''"
                    submit-label="Save"
                    @submit="save(mac)"
                    @cancel="cancel(mac)"
                  />
                </td>
              </tr>
            </template>
          </tbody>
        </table>
        <EmptyState
          v-else
          title="No hosts registered yet"
          hint="Machines that PXE boot against Booty show up below until you register them."
        />
      </div>

      <div class="section-title">Unregistered (in the brig)</div>
      <div class="panel table-panel fade-in">
        <table
          v-if="unknownHosts.length"
          class="table table-hover align-middle"
          data-testid="unknown-table"
        >
          <thead>
            <tr>
              <th scope="col">MAC</th>
              <th scope="col">IP</th>
              <th scope="col">First seen</th>
              <th scope="col">Last seen</th>
              <th scope="col">Attempts</th>
              <th scope="col" class="text-end">Actions</th>
            </tr>
          </thead>
          <tbody>
            <template v-for="[mac, unknown] in unknownHosts" :key="mac">
              <tr :data-mac="mac" :class="{ 'table-active': drafts[mac] }">
                <td>
                  <a
                    class="mono"
                    :href="ignitionPreviewUrl(mac)"
                    target="_blank"
                    rel="noopener noreferrer"
                    title="Open merged Ignition preview"
                    data-preview="merged"
                  >
                    {{ mac }}
                  </a>
                </td>
                <td class="mono">{{ unknown.ip || '—' }}</td>
                <td>
                  <span :title="formatAbsolute(unknown.firstSeen)">
                    {{ formatRelative(unknown.firstSeen) }}
                  </span>
                </td>
                <td>
                  <span :title="formatAbsolute(unknown.lastSeen)">
                    {{ formatRelative(unknown.lastSeen) }}
                  </span>
                </td>
                <td>{{ unknown.count }}</td>
                <td class="text-end text-nowrap">
                  <button
                    v-if="!drafts[mac]"
                    data-requires="operator"
                    type="button"
                    class="btn btn-sm btn-primary"
                    data-action="register"
                    @click="startRegister(mac, unknown)"
                  >
                    Register
                  </button>
                  <span v-else class="small text-secondary">Registering…</span>
                </td>
              </tr>
              <tr v-if="drafts[mac]" class="table-active" :data-mac-edit="mac">
                <td colspan="6" class="pt-0 border-top-0">
                  <HostForm
                    v-model="drafts[mac]"
                    :busy="Boolean(busy[mac])"
                    :error="rowErrors[mac] ?? ''"
                    submit-label="Register host"
                    @submit="save(mac)"
                    @cancel="cancel(mac)"
                  />
                </td>
              </tr>
            </template>
          </tbody>
        </table>
        <EmptyState
          v-else
          title="Nothing in the brig"
          hint="Unrecognised MACs that try to boot will be listed here."
        />
      </div>
    </template>
  </div>
</template>

<style scoped>
.preview-parts {
  display: flex;
  gap: var(--booty-space-1);
  margin-top: var(--booty-space-1);
  color: var(--booty-muted);
}

.preview-parts a {
  text-decoration: none;
}

.preview-parts a:hover {
  text-decoration: underline;
}

.host-name {
  display: flex;
  align-items: center;
  gap: var(--booty-space-2);
}

.host-config {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--booty-space-1) var(--booty-space-2);
  margin-top: var(--booty-space-1);
}

.ostree {
  max-width: 12rem;
}

.install-disk {
  color: var(--booty-muted);
  white-space: nowrap;
}

.running {
  max-width: 12rem;
}

.running-line {
  display: flex;
  align-items: center;
  gap: var(--booty-space-1);
}

.version-match {
  font-weight: 700;
  line-height: 1;
}

.version-match--ok {
  color: var(--bs-success);
}

.version-behind {
  white-space: nowrap;
}

.version-stale {
  color: var(--bs-warning-text-emphasis);
  white-space: nowrap;
}

.power-cell {
  min-width: 14rem;
}

.os-cell {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--booty-space-1);
}

.secure-boot {
  display: inline-flex;
  align-items: center;
  gap: 0.25rem;
  white-space: nowrap;
}

.secure-boot-icon {
  width: 0.75rem;
  height: 0.75rem;
  fill: var(--bs-success);
}
</style>
