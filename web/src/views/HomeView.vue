<script setup lang="ts">
import { computed, onUnmounted, ref } from 'vue'
import { usePolling } from '@/composables/usePolling'
import { RouterLink } from 'vue-router'
import {
  ApiError,
  apiGet,
  getBootyData,
  getClusterInfo,
  getInfo,
  apiPost,
  errorMessage,
  postPlatformConfig
} from '@/api'
import {
  normalizeBootyData,
  normalizePowerSummary,
  normalizeSecureBootInfo,
  type BootyData,
  type ClusterInfo,
  type Info,
  type PinState
} from '@/types'
import type { BackupProvider, MonitoringProfile, PlatformStatusResponse } from '@/types/platform'
import {
  bluefinVersion,
  fleetSummary,
  noAgentHosts,
  pendingHosts,
  splitRunning,
  targetVersion
} from '@/utils/fleet'
import { powerSummaryText, summarizePower } from '@/utils/power'
import { formatAbsolute, formatRelative } from '@/utils/time'
import ErrorAlert from '@/components/ErrorAlert.vue'
import FleetCard from '@/components/FleetCard.vue'
import LoadingState from '@/components/LoadingState.vue'

const REFRESH_INTERVAL_MS = 30_000
const COPIED_FEEDBACK_MS = 1_500

const hostData = ref<BootyData>(normalizeBootyData(null))
const info = ref<Info>({})
const pin = ref<PinState>({ pinned: false, version: '', current: '' })
const cluster = ref<ClusterInfo | null>(null)
const clusterError = ref('')
const fingerprintCopied = ref(false)
const caCopied = ref(false)

const loading = ref(true)
const error = ref('')

const pinInput = ref('')
const pinBusy = ref(false)
const pinStatus = ref('')
const pinError = ref('')

const platform = ref<PlatformStatusResponse | null>(null)
const bootstrapBusy = ref(false)
const platformNotice = ref('')
const platformError = ref('')
const showPromoteModal = ref(false)
const promoteConfirmChecked = ref(false)
const promoteEndpoint = ref('')
const promoteMonitoring = ref<MonitoringProfile>('prometheus')
const promoteMetalLBPool = ref('')
const promoteBusy = ref(false)
const promoteError = ref('')

const addonsBusy = ref(false)
const addonsNotice = ref('')
const addonsError = ref('')
const editingBackups = ref(false)
const editingDNS = ref(false)

const backupEnabled = ref(false)
const backupProvider = ref<BackupProvider>('s3')
const backupBucket = ref('')
const backupRegion = ref('us-east-1')
const backupEndpoint = ref('')
const backupDailySchedule = ref('0 2 * * *')
const backupAccessKey = ref('')
const backupSecretKey = ref('')
const backupRawCredentials = ref('')

const dnsCoreDNSEnabled = ref(true)
const dnsAdGuardEnabled = ref(true)
const dnsAdGuardReplicas = ref(1)
const dnsAdGuardIP = ref('')
const dnsUpstreams = ref('1.1.1.1, 9.9.9.9')

const hostCount = computed(() => Object.keys(hostData.value.hosts).length)
const unknownCount = computed(() => Object.keys(hostData.value.unknownHosts).length)
const flatcarVersion = computed(() => info.value.flatcar?.version || '')
const coreosVersion = computed(() => info.value.coreos?.version || '')
const bluefin = computed(() => ({
  version: bluefinVersion(info.value),
  pinnedVersion: info.value.bluefin?.pinnedVersion || ''
}))
const bootyVersion = computed(() => info.value.booty?.version || '')
const fleet = computed(() => fleetSummary(hostData.value, info.value))
const power = computed(() =>
  info.value.power
    ? normalizePowerSummary(info.value.power)
    : summarizePower(Object.values(hostData.value.hosts))
)
const powerText = computed(() => powerSummaryText(power.value))
const noAgent = computed(() => noAgentHosts(hostData.value))
const pending = computed(() =>
  pendingHosts(hostData.value).map((host) => ({
    mac: host.mac,
    hostname: host.hostname || host.mac,
    running: splitRunning(host.running),
    target: targetVersion(host, info.value)
  }))
)
const secureBoot = computed(() => normalizeSecureBootInfo(info.value.secureBoot))
const syncErrors = computed(() =>
  Object.entries(info.value.syncErrors ?? {})
    .map(([name, entry]) => ({ name, ...entry }))
    .sort((a, b) => a.name.localeCompare(b.name))
)
const secureBootState = computed(() => {
  if (!secureBoot.value.enabled) return 'off'
  return secureBoot.value.ready ? 'ready' : 'syncing artefacts'
})
const clusterRoles = computed(() => {
  const hosts = cluster.value?.hosts ?? []
  const controlPlane = hosts.filter((h) => h.role === 'control-plane').length
  return { controlPlane, workers: hosts.length - controlPlane }
})
const clusterState = computed(() => {
  const c = cluster.value
  if (!c) return ''
  if (c.source === 'external') return c.connected ? 'connected' : 'unreachable'
  return c.ready ? 'bootstrapped' : 'not ready yet'
})

async function loadCluster() {
  try {
    cluster.value = await getClusterInfo()
    clusterError.value = ''
  } catch (err) {
    if (err instanceof ApiError && err.status === 404) {
      cluster.value = null
      clusterError.value = ''
      return
    }
    clusterError.value = errorMessage(err)
  }
}

async function loadPlatform() {
  try {
    platform.value = await apiGet<PlatformStatusResponse>('/platform/status')
    const addons = platform.value?.state?.addons
    if (addons) {
      if (!editingBackups.value) {
        backupEnabled.value = addons.backups.enabled
        backupProvider.value = addons.backups.provider || 's3'
        backupBucket.value = addons.backups.bucket || ''
        backupRegion.value = addons.backups.region || 'us-east-1'
        backupEndpoint.value = addons.backups.endpoint || ''
        backupDailySchedule.value = addons.backups.dailySchedule || '0 2 * * *'
      }
      if (!editingDNS.value) {
        dnsCoreDNSEnabled.value = addons.dns.corednsEnabled
        dnsAdGuardEnabled.value = addons.dns.adguardEnabled
        dnsAdGuardReplicas.value = addons.dns.adguardReplicas || 1
        dnsAdGuardIP.value = addons.dns.adguardIP || ''
        dnsUpstreams.value = (addons.dns.upstreams || ['1.1.1.1', '9.9.9.9']).join(', ')
      }
    }
  } catch {
    platform.value = null
  }
}

async function saveAddonPatch(patch: Record<string, unknown>, message: string) {
  addonsBusy.value = true
  addonsError.value = ''
  addonsNotice.value = ''
  try {
    await postPlatformConfig({ addons: patch })
    addonsNotice.value = message
    await loadPlatform()
  } catch (err) {
    addonsError.value = errorMessage(err)
  } finally {
    addonsBusy.value = false
  }
}

function toggleSimpleAddon(name: 'kured' | 'descheduler' | 'spegel') {
  const addons = platform.value?.state.addons
  if (!addons) return
  const next = !addons[name].enabled
  void saveAddonPatch(
    { [name]: { enabled: next } },
    `${name} ${next ? 'enabled' : 'disabled'} and synced to GitOps.`
  )
}

const editingStorage = ref(false)
const storageEnabled = ref(false)
const storageParent = ref('')
const storageSnapshotParent = ref('')
const storageZvol = ref(false)
const storageDefaultClass = ref<'' | 'dataset' | 'zvol'>('')
const storageReclaim = ref<'Delete' | 'Retain'>('Delete')

function openStorageForm() {
  const s = platform.value?.state.addons?.storage
  storageEnabled.value = s?.enabled ?? false
  storageParent.value = s?.parentDataset ?? ''
  storageSnapshotParent.value = s?.snapshotParentDataset ?? ''
  storageZvol.value = s?.zvol ?? false
  storageDefaultClass.value = s?.defaultClass ?? ''
  storageReclaim.value = s?.reclaimPolicy ?? 'Delete'
  editingStorage.value = true
}

async function saveStorage() {
  await saveAddonPatch(
    {
      storage: {
        enabled: storageEnabled.value,
        parentDataset: storageParent.value.trim(),
        snapshotParentDataset: storageSnapshotParent.value.trim(),
        zvol: storageZvol.value,
        defaultClass: storageDefaultClass.value,
        reclaimPolicy: storageReclaim.value
      }
    },
    'Storage (democratic-csi) configuration saved and synced to GitOps.'
  )
  if (!addonsError.value) editingStorage.value = false
}

async function saveBackups() {
  const payload: Record<string, unknown> = {
    enabled: backupEnabled.value,
    provider: backupProvider.value,
    bucket: backupBucket.value.trim(),
    region: backupRegion.value.trim(),
    endpoint: backupEndpoint.value.trim(),
    dailySchedule: backupDailySchedule.value.trim()
  }
  if (backupRawCredentials.value.trim()) {
    payload.credentials = backupRawCredentials.value
  } else if (backupAccessKey.value.trim() || backupSecretKey.value.trim()) {
    payload.accessKey = backupAccessKey.value.trim()
    payload.secretKey = backupSecretKey.value.trim()
  }
  await saveAddonPatch({ backups: payload }, 'Velero backup settings saved.')
  if (!addonsError.value) {
    backupAccessKey.value = ''
    backupSecretKey.value = ''
    backupRawCredentials.value = ''
    editingBackups.value = false
  }
}

async function saveDNS() {
  const upstreams = dnsUpstreams.value
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean)
  await saveAddonPatch(
    {
      dns: {
        corednsEnabled: dnsCoreDNSEnabled.value,
        adguardEnabled: dnsAdGuardEnabled.value,
        adguardReplicas: Number(dnsAdGuardReplicas.value) || 1,
        adguardIP: dnsAdGuardIP.value.trim(),
        upstreams
      }
    },
    'CoreDNS and AdGuard Home settings saved.'
  )
  if (!addonsError.value) {
    editingDNS.value = false
  }
}

async function runBootstrap() {
  bootstrapBusy.value = true
  platformError.value = ''
  platformNotice.value = ''
  try {
    await apiPost('/platform/bootstrap', {})
    platformNotice.value = 'Day-0 platform bootstrap started.'
    await loadPlatform()
  } catch (err) {
    platformError.value = errorMessage(err)
  } finally {
    bootstrapBusy.value = false
  }
}

function openPromoteModal() {
  promoteConfirmChecked.value = false
  promoteError.value = ''
  promoteEndpoint.value = platform.value?.state.controlPlaneEndpoint || ''
  promoteMonitoring.value = 'prometheus'
  promoteMetalLBPool.value = platform.value?.state.networking?.metallbPool || ''
  showPromoteModal.value = true
}

async function submitPromote() {
  if (!promoteConfirmChecked.value) return
  promoteBusy.value = true
  promoteError.value = ''
  platformNotice.value = ''
  try {
    await apiPost('/platform/promote', {
      confirm: true,
      endpoint: promoteEndpoint.value.trim(),
      monitoring: promoteMonitoring.value,
      metallbPool: promoteMetalLBPool.value.trim() || undefined
    })
    showPromoteModal.value = false
    platformNotice.value =
      'Cluster promoted to Fleet mode. Visit Hosts to generate a join token for new nodes.'
    await loadPlatform()
  } catch (err) {
    promoteError.value = errorMessage(err)
  } finally {
    promoteBusy.value = false
  }
}

async function load() {
  error.value = ''
  const clusterRequest = loadCluster()
  const platformRequest = loadPlatform()
  let ok = true
  try {
    const [data, infoData, pinData] = await Promise.all([
      getBootyData(),
      getInfo(),
      apiGet<PinState>('/flatcar/pin')
    ])
    hostData.value = data
    info.value = infoData
    pin.value = pinData
    if (!pinBusy.value) pinInput.value = pinData.version || ''
  } catch (err) {
    error.value = errorMessage(err)
    ok = false
  } finally {
    loading.value = false
  }
  await Promise.all([clusterRequest, platformRequest])
  // /cluster has its own error slot and does not slow the poll down.
  return ok
}

let copiedTimer: ReturnType<typeof setTimeout> | undefined
let caCopiedTimer: ReturnType<typeof setTimeout> | undefined

async function copyToClipboard(value: string): Promise<boolean> {
  if (!value || !navigator.clipboard) return false
  try {
    await navigator.clipboard.writeText(value)
  } catch {
    return false
  }
  return true
}

async function copyFingerprint() {
  if (!(await copyToClipboard(cluster.value?.caFingerprint ?? ''))) return
  fingerprintCopied.value = true
  if (copiedTimer) clearTimeout(copiedTimer)
  copiedTimer = setTimeout(() => {
    fingerprintCopied.value = false
  }, COPIED_FEEDBACK_MS)
}

async function copyFlatcarCA() {
  if (!(await copyToClipboard(secureBoot.value.flatcarCA?.sha256 ?? ''))) return
  caCopied.value = true
  if (caCopiedTimer) clearTimeout(caCopiedTimer)
  caCopiedTimer = setTimeout(() => {
    caCopied.value = false
  }, COPIED_FEEDBACK_MS)
}

async function savePin(version: string) {
  pinBusy.value = true
  pinStatus.value = ''
  pinError.value = ''
  try {
    const result = await apiPost<PinState>('/flatcar/pin', { version })
    pin.value = result
    pinInput.value = result.version || ''
    pinStatus.value = result.pinned
      ? `Pinned to ${result.version}. Downloading in the background.`
      : 'Pin cleared. Tracking the latest channel release.'
    await refresh({ force: true })
  } catch (err) {
    pinError.value = errorMessage(err)
  } finally {
    pinBusy.value = false
  }
}

function setPin() {
  const version = pinInput.value.trim()
  if (!version) return
  void savePin(version)
}

function clearPin() {
  void savePin('')
}

// The first poll runs on mount (immediate) under the initial spinner, so it
// counts toward backoff and is shared with visibility refreshes. Every reload
// goes through refresh() so a manual success resets the backoff.
const { refresh } = usePolling(load, { interval: REFRESH_INTERVAL_MS, immediate: true })

/** Manual Retry: shows the spinner and joins any run in flight. */
function reload() {
  loading.value = true
  return refresh()
}

onUnmounted(() => {
  if (copiedTimer) clearTimeout(copiedTimer)
  if (caCopiedTimer) clearTimeout(caCopiedTimer)
})
</script>

<template>
  <div>
    <div class="page-header">
      <h2>Overview</h2>
      <span class="small text-secondary">Refreshes every 30s</span>
    </div>

    <ErrorAlert v-if="error" :message="error" @retry="reload()" />
    <LoadingState v-if="loading" label="Loading status…" />

    <template v-else>
      <div class="stat-grid fade-in">
        <div class="panel stat">
          <div class="stat-label">Flatcar</div>
          <div class="stat-value">{{ flatcarVersion || '—' }}</div>
          <div class="stat-hint">
            <span v-if="pin.pinned" class="badge text-bg-warning">Pinned</span>
            <span v-else-if="flatcarVersion" class="badge text-bg-success">Tracking latest</span>
            <span v-else>Not polled yet</span>
          </div>
        </div>
        <div class="panel stat">
          <div class="stat-label">CoreOS</div>
          <div class="stat-value">{{ coreosVersion || '—' }}</div>
          <div class="stat-hint">{{ coreosVersion ? 'Tracking latest' : 'Not polled yet' }}</div>
        </div>
        <div class="panel stat" data-testid="bluefin-stat">
          <div class="stat-label">Bluefin</div>
          <div class="stat-value" :title="bluefin.version ? undefined : 'not downloaded yet'">
            {{ bluefin.version || '—' }}
          </div>
          <div class="stat-hint">
            <template v-if="bluefin.pinnedVersion">
              <span class="badge text-bg-warning">Pinned</span>
              <span class="mono ms-1">{{ bluefin.pinnedVersion }}</span>
            </template>
            <span v-else-if="bluefin.version" class="badge text-bg-success">Tracking latest</span>
            <span v-else>Not downloaded yet</span>
          </div>
        </div>
        <div class="panel stat">
          <div class="stat-label">Hosts</div>
          <div class="stat-value">
            <RouterLink to="/hosts">{{ hostCount }}</RouterLink>
          </div>
          <div class="stat-hint">
            {{ unknownCount }} unregistered
            <RouterLink v-if="unknownCount" to="/hosts">(review)</RouterLink>
          </div>
        </div>
        <div class="panel stat">
          <div class="stat-label">Booty</div>
          <div class="stat-value">{{ bootyVersion || '—' }}</div>
          <div class="stat-hint">
            <RouterLink to="/about">Build details</RouterLink>
          </div>
        </div>
      </div>

      <div
        v-if="syncErrors.length"
        class="alert alert-warning sync-errors fade-in"
        role="status"
        data-testid="sync-errors"
      >
        <strong class="me-1">Release sync is failing.</strong>
        Booty keeps serving the releases it already has; see the server log for details.
        <ul class="sync-error-list mb-0">
          <li
            v-for="entry in syncErrors"
            :key="entry.name"
            :data-testid="`sync-error-${entry.name}`"
          >
            <span class="mono">{{ entry.name }}</span>: {{ entry.error }}
            <span v-if="entry.at" class="text-body-secondary" :title="formatAbsolute(entry.at)">
              ({{ formatRelative(entry.at) }})</span
            >
          </li>
        </ul>
      </div>

      <template v-if="platform && platform.state.mode !== 'off'">
        <div class="section-title">Homelab Platform</div>
        <div class="panel fade-in mb-3" data-testid="platform-card">
          <div class="d-flex flex-wrap justify-content-between align-items-center gap-2 mb-2">
            <div class="d-flex align-items-center gap-2">
              <span
                class="badge text-uppercase"
                :class="platform.state.mode === 'fleet' ? 'text-bg-primary' : 'text-bg-info'"
                data-testid="platform-mode-badge"
              >
                {{ platform.state.mode }} mode
              </span>
              <span class="small text-secondary">
                Monitoring: <strong class="mono">{{ platform.state.monitoring }}</strong> ·
                Exposure:
                <strong class="mono">{{ platform.state.networking?.exposure }}</strong>
              </span>
            </div>
            <div class="d-flex gap-2">
              <button
                v-if="platform.state.bootstrap && platform.state.bootstrap.phase !== 'ready'"
                data-requires="operator"
                type="button"
                class="btn btn-sm btn-outline-primary"
                :disabled="bootstrapBusy"
                data-testid="run-bootstrap-btn"
                @click="runBootstrap"
              >
                {{ bootstrapBusy ? 'Bootstrapping…' : 'Run Day-0 Bootstrap' }}
              </button>
              <button
                v-if="platform.state.mode === 'solo'"
                data-requires="operator"
                type="button"
                class="btn btn-sm btn-warning"
                data-testid="promote-fleet-btn"
                @click="openPromoteModal"
              >
                Scale to Fleet…
              </button>
              <RouterLink
                v-else
                to="/hosts"
                class="btn btn-sm btn-outline-primary"
                data-testid="add-fleet-node-link"
              >
                Add Fleet Node
              </RouterLink>
            </div>
          </div>

          <div v-if="platformNotice" class="alert alert-success py-2 small mb-2" role="status">
            {{ platformNotice }}
          </div>
          <div v-if="platformError" class="alert alert-danger py-2 small mb-2" role="alert">
            {{ platformError }}
          </div>

          <div v-if="platform.state.bootstrap" class="small text-secondary">
            Bootstrap:
            <span
              class="badge"
              :class="
                platform.state.bootstrap.phase === 'ready'
                  ? 'text-bg-success'
                  : platform.state.bootstrap.phase === 'failed'
                    ? 'text-bg-danger'
                    : 'text-bg-secondary'
              "
            >
              {{ platform.state.bootstrap.phase }}
            </span>
            <span v-if="platform.state.bootstrap.lastError" class="text-danger ms-2">
              {{ platform.state.bootstrap.lastError }}
            </span>
          </div>

          <!-- Irreversible Solo -> Fleet Warning Panel -->
          <div
            v-if="showPromoteModal"
            class="alert alert-warning mt-3 mb-0"
            role="dialog"
            aria-label="Promote solo node to fleet mode"
            data-testid="promote-warning-modal"
          >
            <h5 class="alert-heading mb-2">Warning: Converting from Solo to Fleet is one-way</h5>
            <p class="small mb-2">
              Once promoted to <strong>fleet mode</strong>, returning to <strong>solo mode</strong>
              is not supported. Booty will configure a stable control-plane endpoint, prepare
              multi-node enrollment tokens, and optionally enable kube-prometheus-stack.
            </p>
            <div v-if="promoteError" class="alert alert-danger py-2 small mb-2">
              {{ promoteError }}
            </div>
            <form class="row g-2" @submit.prevent="submitPromote">
              <div class="col-md-5">
                <label class="form-label small mb-1">Control-plane Endpoint (IP or DNS)</label>
                <input
                  v-model="promoteEndpoint"
                  class="form-control form-control-sm mono"
                  placeholder="192.168.1.50"
                  required
                  data-testid="promote-endpoint-input"
                />
              </div>
              <div class="col-md-4">
                <label class="form-label small mb-1">MetalLB Pool (optional)</label>
                <input
                  v-model="promoteMetalLBPool"
                  class="form-control form-control-sm mono"
                  placeholder="192.168.1.200-192.168.1.220"
                />
              </div>
              <div class="col-md-3">
                <label class="form-label small mb-1">Monitoring</label>
                <select v-model="promoteMonitoring" class="form-select form-select-sm">
                  <option value="prometheus">Prometheus + Grafana</option>
                  <option value="lite">Keep Lite</option>
                </select>
              </div>
              <div class="col-12 mt-2">
                <div class="form-check">
                  <input
                    id="promoteConfirm"
                    v-model="promoteConfirmChecked"
                    class="form-check-input"
                    type="checkbox"
                    data-testid="promote-confirm-checkbox"
                  />
                  <label class="form-check-label small" for="promoteConfirm">
                    I understand converting from solo to fleet mode is irreversible.
                  </label>
                </div>
              </div>
              <div class="col-12 d-flex justify-content-end gap-2 mt-2">
                <button
                  data-requires="viewer"
                  type="button"
                  class="btn btn-sm btn-outline-secondary"
                  @click="showPromoteModal = false"
                >
                  Cancel
                </button>
                <button
                  type="submit"
                  data-requires="operator"
                  class="btn btn-sm btn-danger"
                  :disabled="!promoteConfirmChecked || promoteBusy"
                  data-testid="promote-confirm-btn"
                >
                  {{ promoteBusy ? 'Promoting…' : 'Promote to Fleet' }}
                </button>
              </div>
            </form>
          </div>
        </div>

        <template v-if="platform.state.addons">
          <div class="section-title">Platform Addons</div>
          <div class="panel fade-in mb-3" data-testid="platform-addons-card">
            <div v-if="addonsNotice" class="alert alert-success py-2 small mb-2" role="status">
              {{ addonsNotice }}
            </div>
            <div v-if="addonsError" class="alert alert-danger py-2 small mb-2" role="alert">
              {{ addonsError }}
            </div>

            <div class="row g-2">
              <!-- Backups (Velero) -->
              <div class="col-md-6">
                <div class="border rounded p-2 h-100" data-testid="addon-backups">
                  <div class="d-flex justify-content-between align-items-center mb-1">
                    <strong>Backups (Velero)</strong>
                    <span
                      class="badge"
                      :class="
                        platform.state.addons.backups.enabled
                          ? 'text-bg-success'
                          : 'text-bg-secondary'
                      "
                    >
                      {{ platform.state.addons.backups.enabled ? 'enabled' : 'disabled' }}
                    </span>
                  </div>
                  <div class="small text-secondary mb-2">
                    Provider: <span class="mono">{{ platform.state.addons.backups.provider }}</span>
                    · Bucket:
                    <span class="mono">{{ platform.state.addons.backups.bucket || 'unset' }}</span>
                    · Credentials:
                    <span>{{
                      platform.state.addons.backups.hasCredentials
                        ? 'stored in K8s Secret'
                        : 'not set'
                    }}</span>
                  </div>
                  <button
                    data-requires="operator"
                    type="button"
                    class="btn btn-sm btn-outline-primary"
                    data-testid="configure-backups-btn"
                    @click="editingBackups = !editingBackups"
                  >
                    {{ editingBackups ? 'Close' : 'Configure Backups…' }}
                  </button>
                </div>
              </div>

              <!-- DNS (CoreDNS + AdGuard Home) -->
              <div class="col-md-6">
                <div class="border rounded p-2 h-100" data-testid="addon-dns">
                  <div class="d-flex justify-content-between align-items-center mb-1">
                    <strong>DNS (CoreDNS &amp; AdGuard)</strong>
                    <span
                      class="badge"
                      :class="
                        platform.state.addons.dns.corednsEnabled ||
                        platform.state.addons.dns.adguardEnabled
                          ? 'text-bg-success'
                          : 'text-bg-secondary'
                      "
                    >
                      CoreDNS {{ platform.state.addons.dns.corednsEnabled ? 'on' : 'off' }} ·
                      AdGuard {{ platform.state.addons.dns.adguardEnabled ? 'on' : 'off' }}
                    </span>
                  </div>
                  <div class="small text-secondary mb-2">
                    Split-horizon CoreDNS + AdGuard Home (replicas:
                    <span class="mono">{{ platform.state.addons.dns.adguardReplicas || 1 }}</span>)
                  </div>
                  <button
                    data-requires="operator"
                    type="button"
                    class="btn btn-sm btn-outline-primary"
                    data-testid="configure-dns-btn"
                    @click="editingDNS = !editingDNS"
                  >
                    {{ editingDNS ? 'Close' : 'Configure DNS…' }}
                  </button>
                </div>
              </div>

              <!-- Kured -->
              <div class="col-md-4">
                <div class="border rounded p-2 h-100" data-testid="addon-kured">
                  <div class="d-flex justify-content-between align-items-center mb-1">
                    <strong>Kured</strong>
                    <span
                      class="badge"
                      :class="
                        platform.state.addons.kured.enabled
                          ? 'text-bg-success'
                          : 'text-bg-secondary'
                      "
                    >
                      {{ platform.state.addons.kured.enabled ? 'enabled' : 'disabled' }}
                    </span>
                  </div>
                  <div class="small text-secondary mb-2">
                    Reboots {{ platform.state.addons.kured.startTime }}–{{
                      platform.state.addons.kured.endTime
                    }}
                    ({{ platform.state.addons.kured.timeZone }})
                  </div>
                  <button
                    data-requires="operator"
                    type="button"
                    class="btn btn-sm btn-outline-secondary"
                    :disabled="addonsBusy"
                    data-testid="toggle-kured-btn"
                    @click="toggleSimpleAddon('kured')"
                  >
                    {{ platform.state.addons.kured.enabled ? 'Disable' : 'Enable' }}
                  </button>
                </div>
              </div>

              <!-- Descheduler -->
              <div class="col-md-4">
                <div class="border rounded p-2 h-100" data-testid="addon-descheduler">
                  <div class="d-flex justify-content-between align-items-center mb-1">
                    <strong>Descheduler</strong>
                    <span
                      class="badge"
                      :class="
                        platform.state.addons.descheduler.enabled
                          ? 'text-bg-success'
                          : 'text-bg-secondary'
                      "
                    >
                      {{ platform.state.addons.descheduler.enabled ? 'enabled' : 'disabled' }}
                    </span>
                  </div>
                  <div class="small text-secondary mb-2">
                    Pod balance ({{ platform.state.addons.descheduler.lowNodePodThreshold }}%/{{
                      platform.state.addons.descheduler.targetPodThreshold
                    }}%)
                  </div>
                  <button
                    data-requires="operator"
                    type="button"
                    class="btn btn-sm btn-outline-secondary"
                    :disabled="addonsBusy"
                    data-testid="toggle-descheduler-btn"
                    @click="toggleSimpleAddon('descheduler')"
                  >
                    {{ platform.state.addons.descheduler.enabled ? 'Disable' : 'Enable' }}
                  </button>
                </div>
              </div>

              <!-- Spegel -->
              <div class="col-md-4">
                <div class="border rounded p-2 h-100" data-testid="addon-spegel">
                  <div class="d-flex justify-content-between align-items-center mb-1">
                    <strong>Spegel</strong>
                    <span
                      class="badge"
                      :class="
                        platform.state.addons.spegel.enabled
                          ? 'text-bg-success'
                          : 'text-bg-secondary'
                      "
                    >
                      {{ platform.state.addons.spegel.enabled ? 'enabled' : 'disabled' }}
                    </span>
                  </div>
                  <div class="small text-secondary mb-2">
                    P2P OCI mirror ({{
                      platform.state.addons.spegel.mirroredRegistries?.length || 0
                    }}
                    registries)
                  </div>
                  <div
                    v-if="platform.state.addons.spegel.enabled && platform.state.mode !== 'fleet'"
                    class="small text-secondary mb-2"
                    data-testid="spegel-fleet-only"
                  >
                    Fleet only: deploys at fleet promote and is Ready once a second node joins.
                  </div>
                  <button
                    data-requires="operator"
                    type="button"
                    class="btn btn-sm btn-outline-secondary"
                    :disabled="addonsBusy"
                    data-testid="toggle-spegel-btn"
                    @click="toggleSimpleAddon('spegel')"
                  >
                    {{ platform.state.addons.spegel.enabled ? 'Disable' : 'Enable' }}
                  </button>
                </div>
              </div>
            </div>

            <!-- Storage (democratic-csi) -->
            <div class="border rounded p-2 mt-3" data-testid="addon-storage">
              <div class="d-flex justify-content-between align-items-center mb-1">
                <strong>Storage (democratic-csi ZFS)</strong>
                <span
                  class="badge"
                  :class="
                    platform.state.addons.storage?.enabled ? 'text-bg-success' : 'text-bg-secondary'
                  "
                >
                  {{ platform.state.addons.storage?.enabled ? 'enabled' : 'disabled' }}
                </span>
              </div>
              <div class="small text-secondary mb-2">
                <template v-if="platform.state.addons.storage?.parentDataset">
                  {{ platform.state.addons.storage.parentDataset }} · zvol
                  {{ platform.state.addons.storage.zvol ? 'on' : 'off' }} · default
                  {{ platform.state.addons.storage.defaultClass || 'none' }}
                </template>
                <template v-else>Not configured</template>
              </div>
              <button
                data-requires="operator"
                type="button"
                class="btn btn-sm btn-outline-secondary"
                :disabled="addonsBusy"
                data-testid="configure-storage-btn"
                @click="editingStorage ? (editingStorage = false) : openStorageForm()"
              >
                {{ editingStorage ? 'Close' : 'Configure' }}
              </button>
              <form
                v-if="editingStorage"
                class="border rounded p-3 mt-2 bg-body-tertiary"
                data-testid="storage-form"
                @submit.prevent="saveStorage"
              >
                <div class="form-check form-switch mb-2">
                  <input
                    id="storageEnabledSwitch"
                    v-model="storageEnabled"
                    class="form-check-input"
                    type="checkbox"
                    data-testid="storage-enabled-checkbox"
                  />
                  <label class="form-check-label small" for="storageEnabledSwitch">Enabled</label>
                </div>
                <div class="row g-2">
                  <div class="col-md-6">
                    <label class="form-label small" for="storageParent">Parent dataset</label>
                    <input
                      id="storageParent"
                      v-model="storageParent"
                      class="form-control form-control-sm"
                      placeholder="tank/k8s"
                      data-testid="storage-parent-input"
                    />
                  </div>
                  <div class="col-md-6">
                    <label class="form-label small" for="storageSnapParent">
                      Snapshot parent dataset
                    </label>
                    <input
                      id="storageSnapParent"
                      v-model="storageSnapshotParent"
                      class="form-control form-control-sm"
                      placeholder="default: <parent>-snapshots"
                      data-testid="storage-snapshot-parent-input"
                    />
                  </div>
                  <div class="col-md-4">
                    <label class="form-label small" for="storageDefault">Default class</label>
                    <select
                      id="storageDefault"
                      v-model="storageDefaultClass"
                      class="form-select form-select-sm"
                      data-testid="storage-default-select"
                    >
                      <option value="">none</option>
                      <option value="dataset">zfs-dataset</option>
                      <option value="zvol" :disabled="!storageZvol">zfs-zvol</option>
                    </select>
                  </div>
                  <div class="col-md-4">
                    <label class="form-label small" for="storageReclaim">Reclaim policy</label>
                    <select
                      id="storageReclaim"
                      v-model="storageReclaim"
                      class="form-select form-select-sm"
                      data-testid="storage-reclaim-select"
                    >
                      <option value="Delete">Delete</option>
                      <option value="Retain">Retain</option>
                    </select>
                  </div>
                  <div class="col-md-4 d-flex align-items-end">
                    <div class="form-check">
                      <input
                        id="storageZvol"
                        v-model="storageZvol"
                        class="form-check-input"
                        type="checkbox"
                        data-testid="storage-zvol-checkbox"
                      />
                      <label class="form-check-label small" for="storageZvol">
                        zvol driver (zfs-zvol class)
                      </label>
                    </div>
                  </div>
                </div>
                <button
                  type="submit"
                  data-requires="operator"
                  class="btn btn-sm btn-primary mt-2"
                  :disabled="addonsBusy"
                  data-testid="storage-save-btn"
                >
                  Save
                </button>
              </form>
            </div>

            <!-- Velero Backups Configuration Form -->
            <form
              v-if="editingBackups"
              class="border rounded p-3 mt-3 bg-body-tertiary"
              data-testid="backups-form"
              @submit.prevent="saveBackups"
            >
              <div class="d-flex justify-content-between align-items-center mb-2">
                <strong class="small">Configure Velero Backups</strong>
                <div class="form-check form-switch mb-0">
                  <input
                    id="backupEnabledSwitch"
                    v-model="backupEnabled"
                    class="form-check-input"
                    type="checkbox"
                    data-testid="backups-enabled-checkbox"
                  />
                  <label class="form-check-label small" for="backupEnabledSwitch">Enabled</label>
                </div>
              </div>
              <div class="row g-2">
                <div class="col-md-3">
                  <label class="form-label small mb-1">Provider</label>
                  <select
                    v-model="backupProvider"
                    class="form-select form-select-sm"
                    data-testid="backups-provider-select"
                  >
                    <option value="s3">S3 / MinIO / R2 / B2</option>
                    <option value="gcp">Google Cloud Storage</option>
                    <option value="azure">Azure Blob Storage</option>
                  </select>
                </div>
                <div class="col-md-4">
                  <label class="form-label small mb-1">Bucket</label>
                  <input
                    v-model="backupBucket"
                    class="form-control form-control-sm mono"
                    placeholder="homelab-velero-backups"
                    data-testid="backups-bucket-input"
                  />
                </div>
                <div class="col-md-2">
                  <label class="form-label small mb-1">Region</label>
                  <input
                    v-model="backupRegion"
                    class="form-control form-control-sm mono"
                    placeholder="us-east-1"
                  />
                </div>
                <div class="col-md-3">
                  <label class="form-label small mb-1">Daily Schedule</label>
                  <input
                    v-model="backupDailySchedule"
                    class="form-control form-control-sm mono"
                    placeholder="0 2 * * *"
                  />
                </div>
                <div v-if="backupProvider === 's3'" class="col-md-6">
                  <label class="form-label small mb-1"
                    >S3 Endpoint URL (optional for MinIO/R2)</label
                  >
                  <input
                    v-model="backupEndpoint"
                    class="form-control form-control-sm mono"
                    placeholder="https://minio.local:9000"
                  />
                </div>
                <template v-if="backupProvider === 's3'">
                  <div class="col-md-3">
                    <label class="form-label small mb-1">Access Key (write-only)</label>
                    <input
                      v-model="backupAccessKey"
                      type="password"
                      class="form-control form-control-sm mono"
                      autocomplete="off"
                      placeholder="AKIA…"
                      data-testid="backups-access-key-input"
                    />
                  </div>
                  <div class="col-md-3">
                    <label class="form-label small mb-1">Secret Key (write-only)</label>
                    <input
                      v-model="backupSecretKey"
                      type="password"
                      class="form-control form-control-sm mono"
                      autocomplete="off"
                      placeholder="••••••"
                      data-testid="backups-secret-key-input"
                    />
                  </div>
                </template>
                <div v-else class="col-12">
                  <label class="form-label small mb-1">Cloud Credentials File (write-only)</label>
                  <textarea
                    v-model="backupRawCredentials"
                    rows="3"
                    class="form-control form-control-sm mono"
                    placeholder="Paste GCP service account JSON or Azure credentials…"
                  ></textarea>
                </div>
                <div class="col-12 d-flex justify-content-between align-items-center mt-2">
                  <span class="small text-secondary">
                    Credentials go straight into Kubernetes Secret
                    <span class="mono">velero/cloud-credentials</span> and are never committed to
                    Git.
                  </span>
                  <button
                    type="submit"
                    data-requires="operator"
                    class="btn btn-sm btn-primary"
                    :disabled="addonsBusy"
                    data-testid="save-backups-btn"
                  >
                    {{ addonsBusy ? 'Saving…' : 'Save Backups' }}
                  </button>
                </div>
              </div>
            </form>

            <!-- DNS (CoreDNS + AdGuard) Configuration Form -->
            <form
              v-if="editingDNS"
              class="border rounded p-3 mt-3 bg-body-tertiary"
              data-testid="dns-form"
              @submit.prevent="saveDNS"
            >
              <strong class="small d-block mb-2">Configure CoreDNS &amp; AdGuard Home</strong>
              <div class="row g-2 align-items-end">
                <div class="col-md-3">
                  <div class="form-check form-switch">
                    <input
                      id="corednsSwitch"
                      v-model="dnsCoreDNSEnabled"
                      class="form-check-input"
                      type="checkbox"
                    />
                    <label class="form-check-label small" for="corednsSwitch"
                      >CoreDNS split-horizon</label
                    >
                  </div>
                </div>
                <div class="col-md-3">
                  <div class="form-check form-switch">
                    <input
                      id="adguardSwitch"
                      v-model="dnsAdGuardEnabled"
                      class="form-check-input"
                      type="checkbox"
                    />
                    <label class="form-check-label small" for="adguardSwitch">AdGuard Home</label>
                  </div>
                </div>
                <div class="col-md-2">
                  <label class="form-label small mb-1">AdGuard Replicas</label>
                  <input
                    v-model.number="dnsAdGuardReplicas"
                    type="number"
                    min="1"
                    max="5"
                    class="form-control form-control-sm mono"
                  />
                </div>
                <div class="col-md-4">
                  <label class="form-label small mb-1">Static MetalLB IP (optional)</label>
                  <input
                    v-model="dnsAdGuardIP"
                    class="form-control form-control-sm mono"
                    placeholder="192.168.1.250"
                  />
                </div>
                <div class="col-md-9">
                  <label class="form-label small mb-1">Fallback Upstreams (comma-separated)</label>
                  <input
                    v-model="dnsUpstreams"
                    class="form-control form-control-sm mono"
                    placeholder="1.1.1.1, 9.9.9.9"
                  />
                </div>
                <div class="col-md-3 d-flex justify-content-end">
                  <button
                    type="submit"
                    data-requires="operator"
                    class="btn btn-sm btn-primary"
                    :disabled="addonsBusy"
                    data-testid="save-dns-btn"
                  >
                    {{ addonsBusy ? 'Saving…' : 'Save DNS' }}
                  </button>
                </div>
              </div>
            </form>
          </div>
        </template>
      </template>

      <div class="section-title">Fleet</div>
      <div
        class="panel fleet-panel fade-in"
        :class="{ 'fleet-panel--alert': fleet.pendingReboots > 0 }"
        data-testid="fleet-card"
      >
        <div class="fleet-stats">
          <div class="fleet-stat">
            <div class="stat-label">Hosts</div>
            <div class="stat-value" data-testid="fleet-hosts">{{ fleet.hosts }}</div>
          </div>
          <div class="fleet-stat">
            <div class="stat-label">Pending reboots</div>
            <div
              class="stat-value"
              :class="{ 'fleet-pending': fleet.pendingReboots > 0 }"
              data-testid="fleet-pending"
            >
              {{ fleet.pendingReboots }}
            </div>
          </div>
          <div class="fleet-stat">
            <div class="stat-label">Power</div>
            <div class="fleet-power" data-testid="fleet-power">
              <RouterLink
                to="/hosts"
                :title="
                  power.inFlight
                    ? `${power.inFlight} in flight`
                    : 'Per-host power on the Hosts page'
                "
              >
                {{ powerText }}
              </RouterLink>
              <span
                v-if="power.inFlight"
                class="badge text-bg-info ms-2"
                data-testid="fleet-power-inflight"
              >
                {{ power.inFlight }} in flight
              </span>
            </div>
          </div>
          <div class="fleet-stat fleet-source stat-hint">
            <template v-if="fleet.fromServer">Reported by /info</template>
            <template v-else>Derived from host records</template>
          </div>
        </div>
        <div
          v-if="noAgent.length"
          class="fleet-no-agent small text-secondary"
          :title="noAgent.map((h) => h.hostname || h.mac).join(', ')"
          data-testid="fleet-no-agent"
        >
          <RouterLink to="/hosts">
            {{ noAgent.length }} {{ noAgent.length === 1 ? 'host has' : 'hosts have' }} no agent yet
          </RouterLink>
          <span class="fleet-no-agent-hint">
            booted before Booty's update/health units existed; a reboot picks them up
          </span>
        </div>
        <table
          v-if="pending.length"
          class="table table-sm fleet-table mb-0"
          data-testid="fleet-list"
        >
          <thead>
            <tr>
              <th scope="col">Host</th>
              <th scope="col">Running</th>
              <th scope="col">Target</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="row in pending" :key="row.mac" :data-mac="row.mac">
              <td>
                <RouterLink to="/hosts">{{ row.hostname }}</RouterLink>
              </td>
              <td>
                <span
                  v-if="row.running"
                  class="mono truncate fleet-version"
                  :title="row.running.full"
                  >{{ row.running.short }}</span
                >
                <span v-else class="text-secondary">—</span>
              </td>
              <td>
                <span v-if="row.target" class="mono truncate fleet-version" :title="row.target">{{
                  row.target
                }}</span>
                <span v-else class="text-secondary">—</span>
              </td>
            </tr>
          </tbody>
        </table>
        <div v-else class="fleet-empty small text-secondary" data-testid="fleet-empty">
          Every host is on its target version.
        </div>
      </div>

      <template v-if="cluster || clusterError">
        <div class="section-title">Cluster</div>
        <div
          v-if="cluster"
          class="panel cluster-panel fade-in"
          :class="{ 'cluster-panel--ready': cluster.ready }"
          data-testid="cluster-card"
        >
          <div class="cluster-head">
            <span
              class="status-dot"
              :class="{ 'status-dot--ready': cluster.ready }"
              aria-hidden="true"
            ></span>
            <span class="cluster-state" data-testid="cluster-state">
              {{ clusterState }}
            </span>
            <span class="cluster-roles stat-hint" data-testid="cluster-roles">
              {{ clusterRoles.controlPlane }} control-plane · {{ clusterRoles.workers }}
              {{ clusterRoles.workers === 1 ? 'worker' : 'workers' }}
            </span>
          </div>
          <dl class="cluster-facts" data-testid="cluster-facts">
            <dt class="stat-label">Distribution</dt>
            <dd class="mono">{{ cluster.distribution }}</dd>
            <dt class="stat-label">Control plane</dt>
            <dd class="mono">{{ cluster.controlPlane }}</dd>
            <dt class="stat-label">Endpoint</dt>
            <dd>
              <span
                v-if="cluster.endpoint"
                class="mono truncate cluster-endpoint"
                :title="cluster.endpoint"
                >{{ cluster.endpoint }}</span
              >
              <span v-else class="text-secondary">—</span>
            </dd>
            <template v-if="cluster.apiServer">
              <dt class="stat-label">API server</dt>
              <dd>
                <span
                  class="mono truncate cluster-endpoint"
                  :title="cluster.apiServer"
                  data-testid="cluster-api-server"
                  >{{ cluster.apiServer }}</span
                >
              </dd>
            </template>
            <dt class="stat-label">CNI</dt>
            <dd class="mono">{{ cluster.cni }}</dd>
            <template v-if="cluster.nodes > 0">
              <dt class="stat-label">Nodes</dt>
              <dd class="mono" data-testid="cluster-nodes">{{ cluster.nodes }}</dd>
            </template>
            <dt class="stat-label">CA fingerprint</dt>
            <dd class="cluster-fingerprint">
              <template v-if="cluster.caFingerprint">
                <span
                  class="mono truncate cluster-fingerprint-value"
                  :title="cluster.caFingerprint"
                  data-testid="cluster-fingerprint"
                  >{{ cluster.caFingerprint }}</span
                >
                <button
                  data-requires="viewer"
                  type="button"
                  class="btn btn-sm btn-outline-secondary cluster-copy"
                  :title="fingerprintCopied ? 'Copied' : 'Copy CA fingerprint'"
                  data-testid="cluster-copy"
                  @click="copyFingerprint"
                >
                  {{ fingerprintCopied ? 'Copied' : 'Copy' }}
                </button>
              </template>
              <span v-else class="text-secondary">—</span>
            </dd>
          </dl>
          <div
            v-if="cluster.warnings.length"
            class="alert alert-warning cluster-warnings mb-0"
            role="status"
            data-testid="cluster-warnings"
          >
            <strong class="me-1">Needs attention.</strong>
            <ul class="cluster-warning-list mb-0">
              <li v-for="(warning, index) in cluster.warnings" :key="index">{{ warning }}</li>
            </ul>
          </div>
        </div>
        <div
          v-else
          class="alert alert-warning fade-in"
          role="status"
          data-testid="cluster-unavailable"
        >
          <strong class="me-1">Cluster status unavailable.</strong>
          <span>{{ clusterError }}</span>
        </div>
      </template>

      <div class="section-title">Secure Boot</div>
      <div
        class="panel secure-boot-panel fade-in"
        :class="{
          'secure-boot-panel--ready': secureBoot.enabled && secureBoot.ready,
          'secure-boot-panel--alert': secureBoot.warnings.length > 0
        }"
        data-testid="secure-boot-card"
      >
        <div class="secure-boot-head">
          <span
            class="status-dot"
            :class="{ 'status-dot--ready': secureBoot.enabled && secureBoot.ready }"
            aria-hidden="true"
          ></span>
          <span class="secure-boot-state" data-testid="secure-boot-state">
            Secure Boot: {{ secureBootState }}
          </span>
          <span
            v-if="!secureBoot.enabled"
            class="stat-hint secure-boot-hint"
            data-testid="secure-boot-off-hint"
          >
            UEFI HTTP Boot clients are ignored. Start Booty with
            <code>--secureBoot --proxyDHCP</code> to serve Secure Boot machines.
          </span>
          <span v-else class="stat-hint secure-boot-hint">
            Trusted CAs:
            <span class="mono" data-testid="secure-boot-trusted">{{
              secureBoot.trusted.join(', ')
            }}</span>
          </span>
        </div>
        <template v-if="secureBoot.enabled">
          <dl class="secure-boot-facts" data-testid="secure-boot-facts">
            <dt class="stat-label">Bundle</dt>
            <dd>
              <span
                v-if="secureBoot.bundleVersion"
                class="mono truncate secure-boot-value"
                :title="secureBoot.bundleVersion"
                >{{ secureBoot.bundleVersion }}</span
              >
              <span v-else class="text-secondary">—</span>
            </dd>
            <dt class="stat-label">Boot URL</dt>
            <dd>
              <span
                v-if="secureBoot.bootURL"
                class="mono truncate secure-boot-value"
                :title="secureBoot.bootURL"
                >{{ secureBoot.bootURL }}</span
              >
              <span v-else class="text-secondary">—</span>
            </dd>
            <dt class="stat-label">Flatcar CA</dt>
            <dd class="secure-boot-ca">
              <template v-if="secureBoot.flatcarCA">
                <span
                  class="mono truncate secure-boot-value"
                  :title="`${secureBoot.flatcarCA.subject} (Flatcar ${secureBoot.flatcarCA.flatcarVersion}, valid until ${secureBoot.flatcarCA.notAfter})`"
                  data-testid="secure-boot-ca"
                  >{{ secureBoot.flatcarCA.sha256 }}</span
                >
                <button
                  data-requires="viewer"
                  type="button"
                  class="btn btn-sm btn-outline-secondary secure-boot-copy"
                  :title="caCopied ? 'Copied' : 'Copy the SHA256 fingerprint'"
                  data-testid="secure-boot-copy"
                  @click="copyFlatcarCA"
                >
                  {{ caCopied ? 'Copied' : 'Copy' }}
                </button>
                <a
                  v-if="secureBoot.flatcarCA.url"
                  class="btn btn-sm btn-outline-secondary secure-boot-copy"
                  :href="secureBoot.flatcarCA.url"
                  download="flatcar-ca.der"
                  title="Download the DER certificate to enroll in the firmware db"
                  data-testid="secure-boot-download"
                  >Download .der</a
                >
              </template>
              <span v-else class="text-secondary" data-testid="secure-boot-ca-missing">
                not extracted yet (needs a synced Flatcar release)
              </span>
            </dd>
          </dl>
          <p class="small text-secondary secure-boot-note mb-0">
            Fedora CoreOS boots with stock Microsoft keys. Flatcar needs this CA enrolled in the
            machine's <code>db</code> and <code>--secureBootTrusted=flatcar</code>; Bluefin Server's
            installed image is unsigned and cannot boot with Secure Boot on.
          </p>
        </template>
        <div
          v-if="secureBoot.warnings.length"
          class="alert alert-warning secure-boot-warnings mb-0"
          role="status"
          data-testid="secure-boot-warnings"
        >
          <strong class="me-1">Needs attention.</strong>
          <ul class="secure-boot-warning-list mb-0">
            <li v-for="(warning, index) in secureBoot.warnings" :key="index">{{ warning }}</li>
          </ul>
        </div>
      </div>

      <div class="section-title">Flatcar version pin</div>
      <div class="panel p-3 pin-panel fade-in">
        <p v-if="pin.pinned" class="mb-3">
          Pinned to <strong class="mono">{{ pin.version }}</strong>. Booty stays on this version
          instead of tracking the latest channel release.
        </p>
        <p v-else class="mb-3 text-secondary">
          No version pinned. Booty tracks the latest release on the configured channel.
        </p>
        <form class="input-group" @submit.prevent="setPin">
          <input
            v-model="pinInput"
            type="text"
            class="form-control mono"
            placeholder="e.g. 3815.2.0"
            aria-label="Flatcar version to pin"
            :disabled="pinBusy"
          />
          <button
            class="btn btn-primary"
            type="submit"
            data-requires="operator"
            :disabled="pinBusy || !pinInput.trim()"
          >
            Pin version
          </button>
          <button
            data-requires="operator"
            class="btn btn-outline-secondary"
            type="button"
            :disabled="pinBusy || !pin.pinned"
            @click="clearPin"
          >
            Clear pin
          </button>
        </form>
        <div v-if="pinError" class="row-error" data-testid="pin-error">{{ pinError }}</div>
        <div v-else-if="pinStatus" class="small text-secondary mt-1" data-testid="pin-status">
          {{ pinStatus }}
        </div>
      </div>
    </template>
    <FleetCard />
  </div>
</template>

<style scoped>
.pin-panel {
  max-width: 40rem;
}

.fleet-panel {
  position: relative;
  overflow: hidden;
}

.fleet-panel::before {
  content: '';
  position: absolute;
  inset: 0 auto 0 0;
  width: 3px;
  background: var(--booty-border);
}

.fleet-panel--alert::before {
  background: var(--bs-warning);
}

.fleet-stats {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-end;
  gap: var(--booty-space-3) var(--booty-space-5);
  padding: var(--booty-space-3);
}

.fleet-power {
  font-weight: 600;
  white-space: nowrap;
}

.fleet-power a {
  text-decoration: none;
}

.fleet-power a:hover {
  text-decoration: underline;
}

.fleet-source {
  margin-left: auto;
  margin-top: 0;
}

.fleet-no-agent {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: var(--booty-space-1) var(--booty-space-2);
  padding: 0 var(--booty-space-3) var(--booty-space-3);
}

.fleet-no-agent a {
  color: var(--booty-muted);
  text-decoration: none;
  font-weight: 600;
}

.fleet-no-agent a:hover {
  text-decoration: underline;
}

.fleet-no-agent-hint {
  color: var(--booty-muted);
}

.fleet-pending {
  color: var(--booty-accent-ink);
}

.fleet-table {
  border-top: 1px solid var(--booty-border);
}

.fleet-table th {
  font-size: 0.75rem;
  font-weight: 700;
  text-transform: uppercase;
  letter-spacing: 0.06em;
  color: var(--booty-muted);
  background: var(--booty-surface-alt);
}

.fleet-table td,
.fleet-table th {
  padding-left: var(--booty-space-3);
  padding-right: var(--booty-space-3);
}

.fleet-version {
  max-width: 22rem;
}

.fleet-empty {
  padding: 0 var(--booty-space-3) var(--booty-space-3);
}

.cluster-panel {
  position: relative;
  overflow: hidden;
  padding: var(--booty-space-3);
}

.cluster-panel::before {
  content: '';
  position: absolute;
  inset: 0 auto 0 0;
  width: 3px;
  background: var(--booty-border);
}

.cluster-panel--ready::before {
  background: var(--bs-success);
}

.cluster-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--booty-space-2);
  margin-bottom: var(--booty-space-3);
}

.status-dot {
  width: 0.625rem;
  height: 0.625rem;
  border-radius: 50%;
  background: var(--booty-muted);
  box-shadow: 0 0 0 3px var(--booty-surface-alt);
}

.status-dot--ready {
  background: var(--bs-success);
  box-shadow: 0 0 0 3px var(--bs-success-bg-subtle);
}

.cluster-state {
  font-weight: 600;
}

.cluster-roles {
  margin-left: auto;
  margin-top: 0;
}

.cluster-facts {
  display: grid;
  grid-template-columns: max-content minmax(0, 1fr);
  gap: var(--booty-space-2) var(--booty-space-4);
  align-items: baseline;
  margin: 0;
}

.cluster-facts dt {
  margin: 0;
}

.cluster-facts dd {
  margin: 0;
  min-width: 0;
}

.cluster-endpoint {
  max-width: 100%;
}

.cluster-fingerprint {
  display: flex;
  align-items: center;
  gap: var(--booty-space-2);
}

.cluster-fingerprint-value {
  max-width: 28rem;
}

.cluster-copy {
  flex-shrink: 0;
}

.cluster-warnings {
  margin-top: var(--booty-space-3);
}

.cluster-warning-list {
  padding-left: var(--booty-space-3);
  margin-top: var(--booty-space-1);
}

.secure-boot-panel {
  position: relative;
  overflow: hidden;
  padding: var(--booty-space-3);
}

.secure-boot-panel::before {
  content: '';
  position: absolute;
  inset: 0 auto 0 0;
  width: 3px;
  background: var(--booty-border);
}

.secure-boot-panel--ready::before {
  background: var(--bs-success);
}

.secure-boot-panel--alert::before {
  background: var(--bs-warning);
}

.secure-boot-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--booty-space-2);
}

.secure-boot-state {
  font-weight: 600;
}

.secure-boot-hint {
  margin-left: auto;
  margin-top: 0;
}

.secure-boot-facts {
  display: grid;
  grid-template-columns: max-content minmax(0, 1fr);
  gap: var(--booty-space-2) var(--booty-space-4);
  align-items: baseline;
  margin: var(--booty-space-3) 0 0;
}

.secure-boot-facts dt,
.secure-boot-facts dd {
  margin: 0;
  min-width: 0;
}

.secure-boot-value {
  max-width: 100%;
}

.secure-boot-ca {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--booty-space-2);
}

.secure-boot-ca .secure-boot-value {
  max-width: 28rem;
}

.secure-boot-copy {
  flex-shrink: 0;
}

.secure-boot-note {
  margin-top: var(--booty-space-3);
}

.secure-boot-warnings {
  margin-top: var(--booty-space-3);
}

.sync-errors {
  margin-top: var(--booty-space-3);
}

.sync-error-list {
  padding-left: var(--booty-space-3);
  margin-top: var(--booty-space-1);
}

.secure-boot-warning-list {
  padding-left: var(--booty-space-3);
  margin-top: var(--booty-space-1);
}
</style>
