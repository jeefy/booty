<script setup lang="ts">
import type { ImageCheckReport } from '@/types'

/** Rollout preview of an OS image check (Trivy + Cosign). */
defineProps<{ report: ImageCheckReport }>()
</script>

<template>
  <div
    class="card card-body small mb-2"
    :class="report.decision.blocked || report.state === 'error' ? 'border-danger' : ''"
    data-test="image-check"
  >
    <div class="fw-semibold mono">{{ report.image }}</div>
    <div v-if="report.pinnedImage" class="mono text-body-secondary" data-test="image-check-pinned">
      rolls out {{ report.pinnedImage }}
    </div>
    <div v-if="report.state === 'running'" data-test="image-check-running">
      Scanning (Trivy + Cosign)…
    </div>
    <div v-else-if="report.state === 'error'" class="text-danger">
      Check failed: {{ report.error }}
    </div>
    <template v-else>
      <div>
        Vulnerabilities: {{ report.vulnerabilities.total }} (critical
        {{ report.vulnerabilities.counts.CRITICAL ?? 0 }}, high
        {{ report.vulnerabilities.counts.HIGH ?? 0 }}, medium
        {{ report.vulnerabilities.counts.MEDIUM ?? 0 }})
      </div>
      <div>
        Signature:
        <span v-if="!report.signature.checked">not checked</span>
        <span v-else-if="report.signature.verified">verified by {{ report.signature.signer }}</span>
        <span v-else class="text-danger">not verified</span>
      </div>
      <ul
        v-if="report.decision.reasons?.length"
        class="text-danger mb-0"
        data-test="image-check-reasons"
      >
        <li v-for="r in report.decision.reasons" :key="r">Blocked: {{ r }}</li>
      </ul>
      <ul v-if="report.decision.warnings?.length" class="text-warning mb-0">
        <li v-for="r in report.decision.warnings" :key="r">{{ r }}</li>
      </ul>
      <details v-if="report.vulnerabilities.top?.length">
        <summary>Top findings</summary>
        <ul class="mb-0">
          <li v-for="v in report.vulnerabilities.top" :key="v.id + v.package">
            {{ v.severity }} {{ v.id }} {{ v.package }}
            <span v-if="v.fixedVersion">(fixed in {{ v.fixedVersion }})</span>
          </li>
        </ul>
      </details>
    </template>
  </div>
</template>
