<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import type { ZFSPreview } from '@/types'

/**
 * Shows a server-rendered preview (host CLI, guardrails, GitOps patch) and
 * requires the user to type preview.confirmName before `confirm` fires.
 */
const props = defineProps<{
  preview: ZFSPreview | null
  busy?: boolean
  actionLabel?: string
}>()
const emit = defineEmits<{ confirm: [typed: string]; cancel: [] }>()

const typed = ref('')
watch(
  () => props.preview,
  () => {
    typed.value = ''
  }
)

const blocks = computed(() => props.preview?.findings.filter((f) => f.severity === 'Block') ?? [])
const warns = computed(() => props.preview?.findings.filter((f) => f.severity !== 'Block') ?? [])
const canConfirm = computed(
  () =>
    !!props.preview &&
    !props.preview.blocked &&
    !props.busy &&
    typed.value === props.preview.confirmName
)
</script>

<template>
  <div v-if="preview" class="card mb-3" data-test="zfs-preview">
    <div class="card-header">
      Preview: {{ preview.kind }} {{ preview.name || '(new)' }}
      <span v-if="preview.node" class="text-muted">on {{ preview.node }}</span>
      <span v-if="preview.destructive" class="badge text-bg-danger ms-2">destructive</span>
    </div>
    <div class="card-body">
      <h6>Commands</h6>
      <pre class="bg-body-tertiary p-2 small" data-test="zfs-cli">{{ preview.cli }}</pre>
      <div
        v-for="f in blocks"
        :key="'b' + f.code + f.message"
        class="alert alert-danger py-1 small"
        data-test="zfs-block"
      >
        <strong>{{ f.code }}</strong
        >: {{ f.message }}
      </div>
      <div
        v-for="f in warns"
        :key="'w' + f.code + f.message"
        class="alert alert-warning py-1 small"
        data-test="zfs-warn"
      >
        <strong>{{ f.code }}</strong
        >: {{ f.message }}
      </div>
      <div v-if="preview.gitops" class="alert alert-info small">
        GitOps-managed by <strong>{{ preview.gitops.instance }}</strong
        >.
        <span v-if="preview.gitops.committable"
          >Booty commits <code>{{ preview.gitops.path }}</code
          >; Argo CD syncs it.</span
        >
        <span v-else>Booty will not change it; commit this patch to its source:</span>
        <pre class="mb-0 mt-1" data-test="zfs-patch">{{ preview.gitops.patch }}</pre>
      </div>
      <details class="small mb-2">
        <summary>Manifest</summary>
        <pre>{{ preview.manifest }}</pre>
      </details>
      <div v-if="!preview.blocked" class="d-flex gap-2 align-items-end flex-wrap">
        <label class="form-label mb-0">
          Type <code>{{ preview.confirmName }}</code> to confirm
          <input
            v-model="typed"
            class="form-control form-control-sm"
            data-test="zfs-confirm-input"
            autocomplete="off"
          />
        </label>
        <button
          data-requires="operator"
          class="btn btn-sm btn-danger"
          :disabled="!canConfirm"
          data-test="zfs-confirm"
          @click="emit('confirm', typed)"
        >
          {{ actionLabel || 'Confirm' }}
        </button>
        <button
          data-requires="viewer"
          class="btn btn-sm btn-outline-secondary"
          @click="emit('cancel')"
        >
          Cancel
        </button>
      </div>
      <button
        v-else
        data-requires="viewer"
        class="btn btn-sm btn-outline-secondary"
        @click="emit('cancel')"
      >
        Close
      </button>
    </div>
  </div>
</template>
