<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { apiDelete, apiGet, apiPost, apiPut, errorMessage } from '@/api'
import type {
  ArtifactHubDetail,
  ArtifactHubResult,
  CuratedApp,
  HelmRepo,
  InstalledAppStatus
} from '@/types/platform'
import ErrorAlert from '@/components/ErrorAlert.vue'
import LoadingState from '@/components/LoadingState.vue'

type Tab = 'installed' | 'curated' | 'artifacthub' | 'repos'

const activeTab = ref<Tab>('installed')
const loading = ref(true)
const error = ref('')
const notice = ref('')

const installed = ref<InstalledAppStatus[]>([])
const curated = ref<CuratedApp[]>([])
const repos = ref<HelmRepo[]>([])

// Artifact Hub search state
const searchQuery = ref('')
const searchBusy = ref(false)
const searchResults = ref<ArtifactHubResult[]>([])
const selectedDetail = ref<ArtifactHubDetail | null>(null)

// Install / edit drawer state
const showInstallModal = ref(false)
const installBusy = ref(false)
const installError = ref('')
const isEditing = ref(false)
const form = ref({
  name: '',
  presetId: '',
  source: 'curated',
  namespace: '',
  repoURL: '',
  chart: '',
  version: '',
  valuesYAML: '',
  expose: true,
  hostname: '',
  serviceName: '',
  servicePort: 80,
  stateful: false
})

// Secrets drawer state
const secretApp = ref<InstalledAppStatus | null>(null)
const secretName = ref('')
const secretPairs = ref<Array<{ key: string; value: string }>>([{ key: '', value: '' }])
const secretBusy = ref(false)
const secretError = ref('')

// Custom Helm repo form
const newRepoName = ref('')
const newRepoURL = ref('')
const repoBusy = ref(false)
const repoError = ref('')

const installedNames = computed(() => new Set(installed.value.map((a) => a.name)))

async function loadAll() {
  error.value = ''
  loading.value = true
  try {
    const [appsRes, catRes, reposRes] = await Promise.all([
      apiGet<{ apps: InstalledAppStatus[] }>('/apps'),
      apiGet<{ apps: CuratedApp[] }>('/apps/catalog'),
      apiGet<{ repos: HelmRepo[] }>('/apps/repos')
    ])
    installed.value = appsRes.apps ?? []
    curated.value = catRes.apps ?? []
    repos.value = reposRes.repos ?? []
  } catch (err) {
    error.value = errorMessage(err)
  } finally {
    loading.value = false
  }
}

function openInstallCurated(app: CuratedApp) {
  isEditing.value = false
  installError.value = ''
  form.value = {
    name: app.id,
    presetId: app.id,
    source: 'curated',
    namespace: app.namespace,
    repoURL: app.repoURL,
    chart: app.chart,
    version: app.version,
    valuesYAML: app.defaultValues,
    expose: true,
    hostname: '',
    serviceName: app.serviceName,
    servicePort: app.servicePort,
    stateful: app.stateful
  }
  showInstallModal.value = true
}

function openInstallCustom(repoURL = '', chart = '', version = '') {
  isEditing.value = false
  installError.value = ''
  form.value = {
    name: chart,
    presetId: '',
    source: 'custom',
    namespace: chart,
    repoURL,
    chart,
    version,
    valuesYAML: '',
    expose: true,
    hostname: '',
    serviceName: chart,
    servicePort: 80,
    stateful: false
  }
  showInstallModal.value = true
}

function openEditApp(app: InstalledAppStatus) {
  isEditing.value = true
  installError.value = ''
  form.value = {
    name: app.name,
    presetId: app.presetId ?? '',
    source: app.source,
    namespace: app.namespace,
    repoURL: app.repoURL,
    chart: app.chart,
    version: app.version,
    valuesYAML: app.valuesYAML ?? '',
    expose: app.expose,
    hostname: app.hostname ?? '',
    serviceName: app.serviceName ?? app.name,
    servicePort: app.servicePort ?? 80,
    stateful: Boolean(app.stateful)
  }
  showInstallModal.value = true
}

async function submitAppForm() {
  installBusy.value = true
  installError.value = ''
  notice.value = ''
  try {
    if (isEditing.value) {
      await apiPut(`/apps/${encodeURIComponent(form.value.name)}`, {
        version: form.value.version,
        valuesYAML: form.value.valuesYAML,
        expose: form.value.expose,
        hostname: form.value.hostname,
        serviceName: form.value.serviceName,
        servicePort: Number(form.value.servicePort) || 80,
        stateful: form.value.stateful
      })
      notice.value = `Updated ${form.value.name} in GitOps repository.`
    } else {
      await apiPost('/apps', {
        ...form.value,
        servicePort: Number(form.value.servicePort) || 80
      })
      notice.value = `Installed ${form.value.name} — Argo CD will reconcile it shortly.`
    }
    showInstallModal.value = false
    activeTab.value = 'installed'
    await loadAll()
  } catch (err) {
    installError.value = errorMessage(err)
  } finally {
    installBusy.value = false
  }
}

async function uninstallApp(name: string) {
  error.value = ''
  notice.value = ''
  try {
    await apiDelete(`/apps/${encodeURIComponent(name)}`)
    notice.value = `Removed ${name} from GitOps repository.`
    await loadAll()
  } catch (err) {
    error.value = errorMessage(err)
  }
}

async function searchArtifactHub() {
  if (!searchQuery.value.trim()) return
  searchBusy.value = true
  error.value = ''
  selectedDetail.value = null
  try {
    const res = await apiGet<{ results: ArtifactHubResult[] }>(
      `/apps/catalog/search?q=${encodeURIComponent(searchQuery.value.trim())}`
    )
    searchResults.value = res.results ?? []
  } catch (err) {
    error.value = errorMessage(err)
  } finally {
    searchBusy.value = false
  }
}

async function inspectArtifactHubChart(item: ArtifactHubResult) {
  searchBusy.value = true
  error.value = ''
  try {
    const det = await apiGet<ArtifactHubDetail>(
      `/apps/catalog/artifacthub/${encodeURIComponent(item.repoName)}/${encodeURIComponent(item.normalizedName || item.name)}`
    )
    selectedDetail.value = det
  } catch (err) {
    error.value = errorMessage(err)
  } finally {
    searchBusy.value = false
  }
}

function installFromArtifactHub(det: ArtifactHubDetail) {
  isEditing.value = false
  installError.value = ''
  form.value = {
    name: det.normalizedName || det.name,
    presetId: '',
    source: 'artifacthub',
    namespace: det.normalizedName || det.name,
    repoURL: det.repoURL,
    chart: det.name,
    version: det.version,
    valuesYAML: det.defaultValues ?? '',
    expose: true,
    hostname: '',
    serviceName: det.name,
    servicePort: 80,
    stateful: false
  }
  showInstallModal.value = true
}

async function addHelmRepo() {
  repoBusy.value = true
  repoError.value = ''
  try {
    await apiPost('/apps/repos', {
      name: newRepoName.value.trim(),
      url: newRepoURL.value.trim()
    })
    newRepoName.value = ''
    newRepoURL.value = ''
    await loadAll()
  } catch (err) {
    repoError.value = errorMessage(err)
  } finally {
    repoBusy.value = false
  }
}

async function removeHelmRepo(name: string) {
  try {
    await apiDelete(`/apps/repos/${encodeURIComponent(name)}`)
    await loadAll()
  } catch (err) {
    repoError.value = errorMessage(err)
  }
}

function openSecretsModal(app: InstalledAppStatus) {
  secretApp.value = app
  secretName.value = `${app.name}-secrets`
  secretPairs.value = [{ key: '', value: '' }]
  secretError.value = ''
}

function addSecretRow() {
  secretPairs.value.push({ key: '', value: '' })
}

async function saveSecrets() {
  if (!secretApp.value) return
  secretBusy.value = true
  secretError.value = ''
  const data: Record<string, string> = {}
  for (const row of secretPairs.value) {
    if (row.key.trim()) {
      data[row.key.trim()] = row.value
    }
  }
  try {
    await apiPost(`/apps/${encodeURIComponent(secretApp.value.name)}/secrets`, {
      secretName: secretName.value.trim(),
      data
    })
    notice.value = `Saved Kubernetes Secret ${secretApp.value.namespace}/${secretName.value} (never committed to Git).`
    secretApp.value = null
  } catch (err) {
    secretError.value = errorMessage(err)
  } finally {
    secretBusy.value = false
  }
}

function healthBadgeClass(status?: string) {
  if (status === 'Healthy') return 'text-bg-success'
  if (status === 'Degraded' || status === 'Missing') return 'text-bg-danger'
  if (status === 'Progressing') return 'text-bg-warning'
  return 'text-bg-secondary'
}

onMounted(() => {
  void loadAll()
})
</script>

<template>
  <div>
    <div class="page-header">
      <h2>Apps</h2>
      <button
        data-requires="operator"
        class="btn btn-sm btn-outline-primary"
        type="button"
        @click="openInstallCustom()"
      >
        + Custom Helm / OCI Chart
      </button>
    </div>

    <ErrorAlert v-if="error" :message="error" @retry="loadAll()" />
    <div v-if="notice" class="alert alert-success py-2 small" role="status">{{ notice }}</div>

    <ul class="nav nav-tabs mb-3" role="tablist">
      <li class="nav-item">
        <button
          data-requires="viewer"
          class="nav-link"
          :class="{ active: activeTab === 'installed' }"
          type="button"
          data-testid="tab-installed"
          @click="activeTab = 'installed'"
        >
          Installed ({{ installed.length }})
        </button>
      </li>
      <li class="nav-item">
        <button
          data-requires="viewer"
          class="nav-link"
          :class="{ active: activeTab === 'curated' }"
          type="button"
          data-testid="tab-curated"
          @click="activeTab = 'curated'"
        >
          Curated Presets ({{ curated.length }})
        </button>
      </li>
      <li class="nav-item">
        <button
          data-requires="viewer"
          class="nav-link"
          :class="{ active: activeTab === 'artifacthub' }"
          type="button"
          data-testid="tab-artifacthub"
          @click="activeTab = 'artifacthub'"
        >
          Artifact Hub
        </button>
      </li>
      <li class="nav-item">
        <button
          data-requires="viewer"
          class="nav-link"
          :class="{ active: activeTab === 'repos' }"
          type="button"
          data-testid="tab-repos"
          @click="activeTab = 'repos'"
        >
          Helm Repos ({{ repos.length }})
        </button>
      </li>
    </ul>

    <LoadingState v-if="loading" label="Loading applications…" />

    <template v-else>
      <!-- Installed tab -->
      <div v-if="activeTab === 'installed'" class="panel" data-testid="installed-apps">
        <p v-if="!installed.length" class="text-secondary mb-0">
          No apps installed yet. Pick a preset from <strong>Curated Presets</strong> or search
          <strong>Artifact Hub</strong>.
        </p>
        <div v-else class="table-responsive">
          <table class="table table-sm align-middle mb-0">
            <thead>
              <tr>
                <th>App</th>
                <th>Version</th>
                <th>Status</th>
                <th>Pods</th>
                <th>URL</th>
                <th>Renovate PRs</th>
                <th class="text-end">Actions</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="app in installed" :key="app.name">
                <td>
                  <div class="fw-semibold">{{ app.name }}</div>
                  <div class="small text-secondary mono">{{ app.namespace }}</div>
                </td>
                <td class="mono small">{{ app.version }}</td>
                <td>
                  <span class="badge me-1" :class="healthBadgeClass(app.healthStatus)">
                    {{ app.healthStatus || 'Pending' }}
                  </span>
                  <span v-if="app.syncStatus" class="badge text-bg-light border">
                    {{ app.syncStatus }}
                  </span>
                </td>
                <td class="mono small">{{ app.readyPods }}/{{ app.totalPods }}</td>
                <td class="small">
                  <a
                    v-if="app.expose && app.hostname"
                    :href="`https://${app.hostname}`"
                    target="_blank"
                    rel="noopener noreferrer"
                    class="mono"
                  >
                    {{ app.hostname }}
                  </a>
                  <span v-else class="text-secondary">internal</span>
                </td>
                <td class="small">
                  <template v-if="app.openPRs?.length">
                    <a
                      v-for="pr in app.openPRs"
                      :key="pr.number"
                      :href="pr.htmlURL"
                      target="_blank"
                      rel="noopener noreferrer"
                      class="badge text-bg-info text-decoration-none me-1"
                    >
                      #{{ pr.number }}
                    </a>
                  </template>
                  <span v-else class="text-secondary">—</span>
                </td>
                <td class="text-end text-nowrap">
                  <button
                    data-requires="operator"
                    class="btn btn-sm btn-outline-secondary me-1"
                    type="button"
                    @click="openEditApp(app)"
                  >
                    Values
                  </button>
                  <button
                    data-requires="operator"
                    class="btn btn-sm btn-outline-secondary me-1"
                    type="button"
                    @click="openSecretsModal(app)"
                  >
                    Secrets
                  </button>
                  <button
                    data-requires="operator"
                    class="btn btn-sm btn-outline-danger"
                    type="button"
                    @click="uninstallApp(app.name)"
                  >
                    Remove
                  </button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Curated Presets tab -->
      <div v-if="activeTab === 'curated'" class="row g-3" data-testid="curated-catalog">
        <div v-for="app in curated" :key="app.id" class="col-md-6 col-lg-4">
          <div class="panel h-100 d-flex flex-column justify-content-between">
            <div>
              <div class="d-flex justify-content-between align-items-start mb-1">
                <h5 class="mb-0">{{ app.name }}</h5>
                <span class="badge text-bg-secondary">{{ app.category }}</span>
              </div>
              <p class="small text-secondary mb-2">{{ app.description }}</p>
              <div class="small mono text-secondary">{{ app.chart }} · v{{ app.version }}</div>
            </div>
            <div class="mt-3 d-flex justify-content-between align-items-center">
              <span v-if="installedNames.has(app.id)" class="badge text-bg-success">Installed</span>
              <span v-else class="small text-secondary">
                {{ app.stateful ? 'Stateful' : 'Stateless' }}
              </span>
              <button
                data-requires="operator"
                class="btn btn-sm btn-primary"
                type="button"
                :disabled="installedNames.has(app.id)"
                @click="openInstallCurated(app)"
              >
                {{ installedNames.has(app.id) ? 'Installed' : 'Install' }}
              </button>
            </div>
          </div>
        </div>
      </div>

      <!-- Artifact Hub tab -->
      <div v-if="activeTab === 'artifacthub'" class="panel" data-testid="artifacthub-panel">
        <form class="d-flex gap-2 mb-3" @submit.prevent="searchArtifactHub">
          <input
            v-model="searchQuery"
            type="search"
            class="form-control"
            placeholder="Search Artifact Hub Helm charts (e.g. jellyfin, immich, nextcloud)…"
            data-testid="artifacthub-query"
          />
          <button
            class="btn btn-primary"
            type="submit"
            data-requires="viewer"
            :disabled="searchBusy"
            data-testid="artifacthub-search-btn"
          >
            {{ searchBusy ? 'Searching…' : 'Search' }}
          </button>
        </form>

        <div v-if="selectedDetail" class="alert alert-light border mb-3">
          <div class="d-flex justify-content-between align-items-start">
            <div>
              <h5 class="mb-1">
                {{ selectedDetail.displayName || selectedDetail.name }}
                <span class="badge text-bg-secondary ms-1">{{ selectedDetail.version }}</span>
              </h5>
              <div class="small text-secondary mono mb-2">{{ selectedDetail.repoURL }}</div>
              <p class="small mb-2">{{ selectedDetail.description }}</p>
            </div>
            <div class="d-flex gap-2">
              <button
                data-requires="operator"
                class="btn btn-sm btn-primary"
                type="button"
                @click="installFromArtifactHub(selectedDetail)"
              >
                Configure &amp; Install
              </button>
              <button
                data-requires="viewer"
                class="btn btn-sm btn-outline-secondary"
                type="button"
                @click="selectedDetail = null"
              >
                Close
              </button>
            </div>
          </div>
        </div>

        <div v-if="searchResults.length" class="list-group">
          <div
            v-for="item in searchResults"
            :key="item.packageId || `${item.repoName}/${item.name}`"
            class="list-group-item d-flex justify-content-between align-items-center"
          >
            <div>
              <div class="fw-semibold">
                {{ item.displayName || item.name }}
                <span class="badge text-bg-light border ms-1 mono">{{ item.version }}</span>
                <span v-if="item.official" class="badge text-bg-primary ms-1">Official</span>
                <span v-else-if="item.verified" class="badge text-bg-success ms-1">Verified</span>
              </div>
              <div class="small text-secondary">{{ item.description }}</div>
              <div class="small text-secondary mono">{{ item.repoName }} · ★ {{ item.stars }}</div>
            </div>
            <button
              data-requires="viewer"
              class="btn btn-sm btn-outline-primary"
              type="button"
              @click="inspectArtifactHubChart(item)"
            >
              Details
            </button>
          </div>
        </div>
      </div>

      <!-- Custom Helm Repos tab -->
      <div v-if="activeTab === 'repos'" class="panel" data-testid="helm-repos-panel">
        <form class="row g-2 mb-3" @submit.prevent="addHelmRepo">
          <div class="col-md-3">
            <input
              v-model="newRepoName"
              class="form-control form-control-sm"
              placeholder="Repo name (e.g. bitnami)"
              required
            />
          </div>
          <div class="col-md-7">
            <input
              v-model="newRepoURL"
              class="form-control form-control-sm mono"
              placeholder="https://charts.example.com or oci://ghcr.io/org/charts"
              required
            />
          </div>
          <div class="col-md-2">
            <button
              class="btn btn-sm btn-primary w-100"
              type="submit"
              data-requires="operator"
              :disabled="repoBusy"
            >
              Add Repo
            </button>
          </div>
        </form>
        <div v-if="repoError" class="alert alert-danger py-2 small">{{ repoError }}</div>
        <div v-if="!repos.length" class="text-secondary small">
          No custom Helm repositories registered yet.
        </div>
        <table v-else class="table table-sm mb-0">
          <thead>
            <tr>
              <th>Name</th>
              <th>URL</th>
              <th>Type</th>
              <th class="text-end">Actions</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="r in repos" :key="r.name">
              <td class="fw-semibold">{{ r.name }}</td>
              <td class="mono small">{{ r.url }}</td>
              <td>
                <span class="badge text-bg-secondary">{{ r.oci ? 'OCI' : 'HTTP' }}</span>
              </td>
              <td class="text-end">
                <button
                  data-requires="operator"
                  class="btn btn-sm btn-outline-primary me-1"
                  type="button"
                  @click="openInstallCustom(r.url)"
                >
                  Install Chart
                </button>
                <button
                  data-requires="operator"
                  class="btn btn-sm btn-outline-danger"
                  type="button"
                  @click="removeHelmRepo(r.name)"
                >
                  Delete
                </button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </template>

    <!-- Install / Edit Values Modal -->
    <div v-if="showInstallModal" class="panel mt-4 border-primary" data-testid="app-install-form">
      <div class="d-flex justify-content-between align-items-center mb-3">
        <h5 class="mb-0">{{ isEditing ? `Edit ${form.name}` : 'Install Application' }}</h5>
        <button
          data-requires="viewer"
          class="btn-close"
          type="button"
          aria-label="Close"
          @click="showInstallModal = false"
        ></button>
      </div>
      <div v-if="installError" class="alert alert-danger py-2 small">{{ installError }}</div>
      <form class="row g-3" @submit.prevent="submitAppForm">
        <div class="col-md-4">
          <label class="form-label small">App Name</label>
          <input
            v-model="form.name"
            class="form-control form-control-sm mono"
            :disabled="isEditing"
            required
          />
        </div>
        <div class="col-md-4">
          <label class="form-label small">Namespace</label>
          <input
            v-model="form.namespace"
            class="form-control form-control-sm mono"
            :disabled="isEditing"
          />
        </div>
        <div class="col-md-4">
          <label class="form-label small">Chart Version</label>
          <input v-model="form.version" class="form-control form-control-sm mono" required />
        </div>
        <div class="col-md-8">
          <label class="form-label small">Helm Repo URL (HTTP or OCI)</label>
          <input
            v-model="form.repoURL"
            class="form-control form-control-sm mono"
            :disabled="isEditing"
            required
          />
        </div>
        <div class="col-md-4">
          <label class="form-label small">Chart Name</label>
          <input
            v-model="form.chart"
            class="form-control form-control-sm mono"
            :disabled="isEditing"
            required
          />
        </div>
        <div class="col-12">
          <div class="form-check form-switch">
            <input id="appExpose" v-model="form.expose" class="form-check-input" type="checkbox" />
            <label class="form-check-label small" for="appExpose">
              Expose via Envoy Gateway HTTPRoute
            </label>
          </div>
        </div>
        <template v-if="form.expose">
          <div class="col-md-5">
            <label class="form-label small">Hostname (blank = default subdomain)</label>
            <input v-model="form.hostname" class="form-control form-control-sm mono" />
          </div>
          <div class="col-md-4">
            <label class="form-label small">Service Name</label>
            <input v-model="form.serviceName" class="form-control form-control-sm mono" />
          </div>
          <div class="col-md-3">
            <label class="form-label small">Service Port</label>
            <input
              v-model.number="form.servicePort"
              type="number"
              class="form-control form-control-sm mono"
            />
          </div>
        </template>
        <div class="col-12">
          <label class="form-label small"
            >values.yaml (committed to Gitea — put secrets in K8s Secrets instead)</label
          >
          <textarea
            v-model="form.valuesYAML"
            rows="8"
            class="form-control form-control-sm mono"
          ></textarea>
        </div>
        <div class="col-12 d-flex justify-content-end gap-2">
          <button
            data-requires="viewer"
            class="btn btn-sm btn-outline-secondary"
            type="button"
            @click="showInstallModal = false"
          >
            Cancel
          </button>
          <button
            class="btn btn-sm btn-primary"
            type="submit"
            data-requires="operator"
            :disabled="installBusy"
          >
            {{ installBusy ? 'Committing…' : isEditing ? 'Save Changes' : 'Install via GitOps' }}
          </button>
        </div>
      </form>
    </div>

    <!-- Secrets Modal -->
    <div v-if="secretApp" class="panel mt-4 border-warning" data-testid="app-secrets-form">
      <div class="d-flex justify-content-between align-items-center mb-2">
        <h5 class="mb-0">Manage Kubernetes Secret for {{ secretApp.name }}</h5>
        <button
          data-requires="viewer"
          class="btn-close"
          type="button"
          aria-label="Close"
          @click="secretApp = null"
        ></button>
      </div>
      <p class="small text-secondary mb-3">
        Values are written directly to Kubernetes Secret
        <span class="mono">{{ secretApp.namespace }}/{{ secretName }}</span> and never committed to
        Git.
      </p>
      <div v-if="secretError" class="alert alert-danger py-2 small">{{ secretError }}</div>
      <div class="mb-2">
        <label class="form-label small">Secret Name</label>
        <input v-model="secretName" class="form-control form-control-sm mono" />
      </div>
      <div v-for="(row, i) in secretPairs" :key="i" class="row g-2 mb-2">
        <div class="col-md-4">
          <input v-model="row.key" class="form-control form-control-sm mono" placeholder="KEY" />
        </div>
        <div class="col-md-8">
          <input
            v-model="row.value"
            type="password"
            class="form-control form-control-sm mono"
            placeholder="secret value"
          />
        </div>
      </div>
      <div class="d-flex justify-content-between mt-3">
        <button
          data-requires="operator"
          class="btn btn-sm btn-outline-secondary"
          type="button"
          @click="addSecretRow"
        >
          + Add Key
        </button>
        <div class="d-flex gap-2">
          <button
            data-requires="viewer"
            class="btn btn-sm btn-outline-secondary"
            type="button"
            @click="secretApp = null"
          >
            Cancel
          </button>
          <button
            data-requires="operator"
            class="btn btn-sm btn-warning"
            type="button"
            :disabled="secretBusy"
            @click="saveSecrets"
          >
            {{ secretBusy ? 'Saving…' : 'Save Secret to Cluster' }}
          </button>
        </div>
      </div>
    </div>
  </div>
</template>
