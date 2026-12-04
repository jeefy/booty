<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { apiGet } from '@/api'

export interface FleetStatus {
  enabled: boolean
  apiURL?: string
  agentURL?: string
  issuer?: string
  version?: string
  devices?: number
  error?: string
}

const status = ref<FleetStatus | null>(null)
const loadError = ref('')

async function load() {
  try {
    status.value = await apiGet<FleetStatus>('/api/fleet/status')
    loadError.value = ''
  } catch (e) {
    loadError.value = e instanceof Error ? e.message : String(e)
  }
}

onMounted(load)
defineExpose({ load })
</script>

<template>
  <div v-if="status?.enabled || loadError" class="card mt-3" data-testid="fleet-card">
    <div class="card-body">
      <h2 class="h6 card-title">Flight Control</h2>
      <div v-if="loadError" class="text-danger small" data-testid="fleet-load-error">
        {{ loadError }}
      </div>
      <dl v-else-if="status" class="row small mb-0">
        <dt class="col-4">API</dt>
        <dd class="col-8 mono" data-testid="fleet-api">{{ status.apiURL }}</dd>
        <dt class="col-4">Agent endpoint</dt>
        <dd class="col-8 mono">{{ status.agentURL }}</dd>
        <dt class="col-4">Version</dt>
        <dd class="col-8" data-testid="fleet-version">{{ status.version || '—' }}</dd>
        <dt class="col-4">Devices</dt>
        <dd class="col-8" data-testid="fleet-devices">{{ status.devices ?? '—' }}</dd>
      </dl>
      <div v-if="status?.error" class="text-warning small mt-2" data-testid="fleet-error">
        Unreachable: {{ status.error }}
      </div>
      <button
        data-requires="viewer"
        type="button"
        class="btn btn-sm btn-outline-secondary mt-2"
        data-testid="fleet-refresh"
        @click="load"
      >
        Refresh
      </button>
    </div>
  </div>
</template>
