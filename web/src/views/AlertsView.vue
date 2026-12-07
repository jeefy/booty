<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { apiDelete, apiGet, apiPost, apiPut, errorMessage, postPlatformConfig } from '@/api'
import type {
  ActiveAlert,
  AlertReceiver,
  AlertRulePack,
  AlertSilence,
  MonitoringProfile,
  PlatformStatusResponse,
  ReceiverType
} from '@/types/platform'
import ErrorAlert from '@/components/ErrorAlert.vue'
import { useAuth } from '@/composables/useAuth'
import LoadingState from '@/components/LoadingState.vue'

const { canOperate } = useAuth()

const loading = ref(true)
const error = ref('')
const notice = ref('')

const monitoring = ref<MonitoringProfile>('lite')
const monitoringBusy = ref(false)
const receivers = ref<AlertReceiver[]>([])
const activeAlerts = ref<ActiveAlert[]>([])
const silences = ref<AlertSilence[]>([])
const rules = ref<AlertRulePack[]>([])

const showReceiverForm = ref(false)
const receiverBusy = ref(false)
const receiverError = ref('')
const recForm = ref({
  id: '',
  name: '',
  type: 'discord' as ReceiverType,
  enabled: true,
  severities: 'critical,warning',
  webhookURL: '',
  channel: '',
  serverURL: 'https://ntfy.sh',
  topic: '',
  token: '',
  userKey: '',
  smtpHost: '',
  smtpPort: 587,
  smtpUsername: '',
  smtpPassword: '',
  from: '',
  to: ''
})

async function loadAll() {
  error.value = ''
  loading.value = true
  try {
    const [plat, recRes, actRes, silRes, ruleRes] = await Promise.all([
      apiGet<PlatformStatusResponse>('/platform/status').catch(() => null),
      apiGet<{ receivers: AlertReceiver[] }>('/alerts/receivers'),
      apiGet<{ alerts: ActiveAlert[] }>('/alerts/active'),
      apiGet<{ silences: AlertSilence[] }>('/alerts/silences').catch(() => ({ silences: [] })),
      apiGet<{ rules: AlertRulePack[] }>('/alerts/rules')
    ])
    if (plat?.state?.monitoring) {
      monitoring.value = plat.state.monitoring
    }
    receivers.value = recRes.receivers ?? []
    activeAlerts.value = actRes.alerts ?? []
    silences.value = silRes.silences ?? []
    rules.value = ruleRes.rules ?? []
  } catch (err) {
    error.value = errorMessage(err)
  } finally {
    loading.value = false
  }
}

async function setMonitoringProfile(profile: MonitoringProfile) {
  monitoringBusy.value = true
  error.value = ''
  notice.value = ''
  try {
    await postPlatformConfig({ monitoring: profile })
    monitoring.value = profile
    notice.value =
      profile === 'prometheus'
        ? 'Switched to kube-prometheus-stack (Prometheus + Alertmanager + Grafana). Argo CD will deploy it shortly.'
        : 'Switched to Booty Lite built-in monitor (~0 MB cluster overhead).'
  } catch (err) {
    error.value = errorMessage(err)
  } finally {
    monitoringBusy.value = false
  }
}

function openNewReceiver() {
  receiverError.value = ''
  recForm.value = {
    id: '',
    name: '',
    type: 'discord',
    enabled: true,
    severities: 'critical,warning',
    webhookURL: '',
    channel: '',
    serverURL: 'https://ntfy.sh',
    topic: '',
    token: '',
    userKey: '',
    smtpHost: '',
    smtpPort: 587,
    smtpUsername: '',
    smtpPassword: '',
    from: '',
    to: ''
  }
  showReceiverForm.value = true
}

async function saveReceiver() {
  receiverBusy.value = true
  receiverError.value = ''
  notice.value = ''
  try {
    const payload = {
      id: recForm.value.id || undefined,
      name: recForm.value.name.trim(),
      type: recForm.value.type,
      enabled: recForm.value.enabled,
      severities: recForm.value.severities
        .split(',')
        .map((s) => s.trim())
        .filter(Boolean),
      webhookURL: recForm.value.webhookURL.trim() || undefined,
      channel: recForm.value.channel.trim() || undefined,
      serverURL: recForm.value.serverURL.trim() || undefined,
      topic: recForm.value.topic.trim() || undefined,
      token: recForm.value.token.trim() || undefined,
      userKey: recForm.value.userKey.trim() || undefined,
      smtpHost: recForm.value.smtpHost.trim() || undefined,
      smtpPort: recForm.value.smtpPort || undefined,
      smtpUsername: recForm.value.smtpUsername.trim() || undefined,
      smtpPassword: recForm.value.smtpPassword || undefined,
      from: recForm.value.from.trim() || undefined,
      to: recForm.value.to.trim() || undefined
    }
    await apiPost('/alerts/receivers', payload)
    showReceiverForm.value = false
    notice.value = `Saved receiver "${payload.name}". Secrets stay out of Git.`
    await loadAll()
  } catch (err) {
    receiverError.value = errorMessage(err)
  } finally {
    receiverBusy.value = false
  }
}

async function deleteReceiver(id: string) {
  try {
    await apiDelete(`/alerts/receivers/${encodeURIComponent(id)}`)
    await loadAll()
  } catch (err) {
    error.value = errorMessage(err)
  }
}

async function sendTestAlert(receiverId = '') {
  error.value = ''
  notice.value = ''
  try {
    const res = await apiPost<{ sent: number }>('/alerts/test', { receiverId })
    notice.value = `Test alert delivered to ${res.sent} receiver(s).`
  } catch (err) {
    error.value = errorMessage(err)
  }
}

async function silenceAlert(alertName: string) {
  try {
    await apiPost('/alerts/silences', {
      alertName,
      duration: '2h',
      comment: 'Silenced from Booty Web UI'
    })
    await loadAll()
  } catch (err) {
    error.value = errorMessage(err)
  }
}

async function deleteSilence(id: string) {
  try {
    await apiDelete(`/alerts/silences/${encodeURIComponent(id)}`)
    await loadAll()
  } catch (err) {
    error.value = errorMessage(err)
  }
}

async function toggleRulePack(rp: AlertRulePack) {
  try {
    await apiPut(`/alerts/rules/${encodeURIComponent(rp.id)}`, { enabled: !rp.enabled })
    await loadAll()
  } catch (err) {
    error.value = errorMessage(err)
  }
}

onMounted(() => {
  void loadAll()
})
</script>

<template>
  <div>
    <div class="page-header">
      <h2>Alerts &amp; Monitoring</h2>
      <div class="d-flex gap-2">
        <button
          data-requires="operator"
          class="btn btn-sm btn-outline-secondary"
          type="button"
          data-testid="test-all-alerts-btn"
          @click="sendTestAlert()"
        >
          Send Test Alert
        </button>
        <button
          data-requires="operator"
          class="btn btn-sm btn-primary"
          type="button"
          data-testid="add-receiver-btn"
          @click="openNewReceiver"
        >
          + Add Receiver
        </button>
      </div>
    </div>

    <ErrorAlert v-if="error" :message="error" @retry="loadAll()" />
    <div v-if="notice" class="alert alert-success py-2 small" role="status">{{ notice }}</div>

    <LoadingState v-if="loading" label="Loading alert configuration…" />

    <template v-else>
      <!-- Monitoring Profile Selector -->
      <div class="panel mb-3" data-testid="monitoring-profile-panel">
        <div class="d-flex flex-wrap justify-content-between align-items-center gap-2">
          <div>
            <h5 class="mb-1">Monitoring Engine</h5>
            <p class="small text-secondary mb-0">
              Choose Booty's built-in lightweight monitor for low-RAM solo nodes, or full
              kube-prometheus-stack + Grafana for multi-node fleets. Your receivers work with both.
            </p>
          </div>
          <div class="btn-group" role="group" aria-label="Monitoring engine">
            <button
              data-requires="operator"
              type="button"
              class="btn btn-sm"
              :class="monitoring === 'lite' ? 'btn-primary' : 'btn-outline-secondary'"
              :disabled="monitoringBusy"
              data-testid="profile-lite"
              @click="setMonitoringProfile('lite')"
            >
              Lite (Built-in)
            </button>
            <button
              data-requires="operator"
              type="button"
              class="btn btn-sm"
              :class="monitoring === 'prometheus' ? 'btn-primary' : 'btn-outline-secondary'"
              :disabled="monitoringBusy"
              data-testid="profile-prometheus"
              @click="setMonitoringProfile('prometheus')"
            >
              Prometheus + Grafana
            </button>
          </div>
        </div>
      </div>

      <!-- Receivers -->
      <div class="section-title">Alert Receivers</div>
      <div class="panel mb-3" data-testid="receivers-panel">
        <p v-if="!receivers.length" class="small text-secondary mb-0">
          No alert receivers configured yet. Add Discord, Slack, ntfy, Pushover, Email, or a
          Webhook.
        </p>
        <table v-else class="table table-sm align-middle mb-0">
          <thead>
            <tr>
              <th>Name</th>
              <th>Provider</th>
              <th>Severities</th>
              <th>Status</th>
              <th class="text-end">Actions</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="r in receivers" :key="r.id">
              <td class="fw-semibold">{{ r.name }}</td>
              <td>
                <span class="badge text-bg-secondary text-uppercase">{{ r.type }}</span>
              </td>
              <td class="mono small">
                {{ r.severities?.length ? r.severities.join(', ') : 'all' }}
              </td>
              <td>
                <span class="badge" :class="r.enabled ? 'text-bg-success' : 'text-bg-secondary'">
                  {{ r.enabled ? 'Enabled' : 'Disabled' }}
                </span>
              </td>
              <td class="text-end text-nowrap">
                <button
                  data-requires="operator"
                  class="btn btn-sm btn-outline-primary me-1"
                  type="button"
                  @click="sendTestAlert(r.id)"
                >
                  Test
                </button>
                <button
                  data-requires="operator"
                  class="btn btn-sm btn-outline-danger"
                  type="button"
                  @click="deleteReceiver(r.id)"
                >
                  Delete
                </button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>

      <!-- Add Receiver Form -->
      <div v-if="showReceiverForm" class="panel mb-3 border-primary" data-testid="receiver-form">
        <div class="d-flex justify-content-between align-items-center mb-3">
          <h5 class="mb-0">Add Alert Receiver</h5>
          <button
            data-requires="viewer"
            class="btn-close"
            type="button"
            aria-label="Close"
            @click="showReceiverForm = false"
          ></button>
        </div>
        <div v-if="receiverError" class="alert alert-danger py-2 small">{{ receiverError }}</div>
        <form class="row g-3" @submit.prevent="saveReceiver">
          <div class="col-md-4">
            <label class="form-label small">Name</label>
            <input
              v-model="recForm.name"
              class="form-control form-control-sm"
              placeholder="Homelab Discord"
              required
            />
          </div>
          <div class="col-md-4">
            <label class="form-label small">Provider</label>
            <select v-model="recForm.type" class="form-select form-select-sm">
              <option value="discord">Discord</option>
              <option value="slack">Slack</option>
              <option value="ntfy">ntfy</option>
              <option value="pushover">Pushover</option>
              <option value="email">Email (SMTP)</option>
              <option value="webhook">Generic Webhook</option>
            </select>
          </div>
          <div class="col-md-4">
            <label class="form-label small">Severities (comma-separated)</label>
            <input v-model="recForm.severities" class="form-control form-control-sm mono" />
          </div>

          <template
            v-if="
              recForm.type === 'discord' || recForm.type === 'slack' || recForm.type === 'webhook'
            "
          >
            <div class="col-12">
              <label class="form-label small"
                >Webhook URL (stored privately, never committed to Git)</label
              >
              <input
                v-model="recForm.webhookURL"
                type="password"
                class="form-control form-control-sm mono"
                required
              />
            </div>
            <div v-if="recForm.type === 'slack'" class="col-md-4">
              <label class="form-label small">Channel Override (optional)</label>
              <input
                v-model="recForm.channel"
                class="form-control form-control-sm"
                placeholder="#homelab-alerts"
              />
            </div>
          </template>

          <template v-if="recForm.type === 'ntfy'">
            <div class="col-md-4">
              <label class="form-label small">Server URL</label>
              <input v-model="recForm.serverURL" class="form-control form-control-sm mono" />
            </div>
            <div class="col-md-4">
              <label class="form-label small">Topic</label>
              <input v-model="recForm.topic" class="form-control form-control-sm mono" required />
            </div>
            <div class="col-md-4">
              <label class="form-label small">Access Token (optional)</label>
              <input
                v-model="recForm.token"
                type="password"
                class="form-control form-control-sm mono"
              />
            </div>
          </template>

          <template v-if="recForm.type === 'pushover'">
            <div class="col-md-6">
              <label class="form-label small">Application Token</label>
              <input
                v-model="recForm.token"
                type="password"
                class="form-control form-control-sm mono"
                required
              />
            </div>
            <div class="col-md-6">
              <label class="form-label small">User Key</label>
              <input
                v-model="recForm.userKey"
                type="password"
                class="form-control form-control-sm mono"
                required
              />
            </div>
          </template>

          <template v-if="recForm.type === 'email'">
            <div class="col-md-4">
              <label class="form-label small">SMTP Host</label>
              <input
                v-model="recForm.smtpHost"
                class="form-control form-control-sm mono"
                required
              />
            </div>
            <div class="col-md-2">
              <label class="form-label small">Port</label>
              <input
                v-model.number="recForm.smtpPort"
                type="number"
                class="form-control form-control-sm mono"
              />
            </div>
            <div class="col-md-3">
              <label class="form-label small">From</label>
              <input v-model="recForm.from" class="form-control form-control-sm" required />
            </div>
            <div class="col-md-3">
              <label class="form-label small">To</label>
              <input v-model="recForm.to" class="form-control form-control-sm" required />
            </div>
            <div class="col-md-6">
              <label class="form-label small">SMTP Username</label>
              <input v-model="recForm.smtpUsername" class="form-control form-control-sm" />
            </div>
            <div class="col-md-6">
              <label class="form-label small">SMTP Password</label>
              <input
                v-model="recForm.smtpPassword"
                type="password"
                class="form-control form-control-sm"
              />
            </div>
          </template>

          <div class="col-12 d-flex justify-content-end gap-2">
            <button
              data-requires="viewer"
              class="btn btn-sm btn-outline-secondary"
              type="button"
              @click="showReceiverForm = false"
            >
              Cancel
            </button>
            <button
              class="btn btn-sm btn-primary"
              type="submit"
              data-requires="operator"
              :disabled="receiverBusy"
            >
              {{ receiverBusy ? 'Saving…' : 'Save Receiver' }}
            </button>
          </div>
        </form>
      </div>

      <!-- Active Alerts & Silences -->
      <div class="row g-3 mb-3">
        <div class="col-lg-7">
          <div class="section-title">Active Alerts ({{ activeAlerts.length }})</div>
          <div class="panel" data-testid="active-alerts-panel">
            <p v-if="!activeAlerts.length" class="small text-success mb-0">
              All clear — no active cluster alerts.
            </p>
            <div v-else class="list-group list-group-flush">
              <div
                v-for="a in activeAlerts"
                :key="a.fingerprint || a.name"
                class="list-group-item px-0 d-flex justify-content-between align-items-start"
              >
                <div>
                  <span
                    class="badge me-1"
                    :class="a.severity === 'critical' ? 'text-bg-danger' : 'text-bg-warning'"
                  >
                    {{ a.severity }}
                  </span>
                  <strong>{{ a.name }}</strong>
                  <span v-if="a.silenced" class="badge text-bg-secondary ms-1">Silenced</span>
                  <div class="small text-secondary">{{ a.summary }}</div>
                </div>
                <button
                  v-if="!a.silenced"
                  data-requires="operator"
                  class="btn btn-sm btn-outline-secondary"
                  type="button"
                  @click="silenceAlert(a.name)"
                >
                  Silence 2h
                </button>
              </div>
            </div>
          </div>
        </div>

        <div class="col-lg-5">
          <div class="section-title">Active Silences ({{ silences.length }})</div>
          <div class="panel">
            <p v-if="!silences.length" class="small text-secondary mb-0">No active silences.</p>
            <div v-else class="list-group list-group-flush">
              <div
                v-for="s in silences"
                :key="s.id"
                class="list-group-item px-0 d-flex justify-content-between align-items-center"
              >
                <div>
                  <div class="fw-semibold small">{{ s.alertName }}</div>
                  <div class="small text-secondary">Ends {{ s.endsAt }}</div>
                </div>
                <button
                  data-requires="operator"
                  class="btn btn-sm btn-outline-danger"
                  type="button"
                  @click="deleteSilence(s.id)"
                >
                  Remove
                </button>
              </div>
            </div>
          </div>
        </div>
      </div>

      <!-- Alert Rule Packs -->
      <div class="section-title">Alert Rule Packs</div>
      <div class="panel" data-testid="rule-packs-panel">
        <div
          v-for="rp in rules"
          :key="rp.id"
          class="d-flex justify-content-between align-items-center py-2 border-bottom"
        >
          <div>
            <div class="fw-semibold">{{ rp.name }}</div>
            <div class="small text-secondary">{{ rp.description }}</div>
          </div>
          <div class="form-check form-switch mb-0">
            <input
              :id="`rule-${rp.id}`"
              class="form-check-input"
              type="checkbox"
              :checked="rp.enabled"
              data-requires="operator"
              :disabled="!canOperate"
              @change="toggleRulePack(rp)"
            />
          </div>
        </div>
      </div>
    </template>
  </div>
</template>
