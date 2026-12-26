// Flight Control (/api/fleet). Mirrors pkg/fleet and pkg/server/fleet_api.go.

export interface FlightctlCondition {
  type: string
  status: string
  reason?: string
  message?: string
  lastTransitionTime?: string
}

export interface FlightctlMeta {
  name: string
  labels?: Record<string, string>
  owner?: string
  creationTimestamp?: string
  annotations?: Record<string, string>
  generation?: number
  resourceVersion?: string
}

export type EnrollmentState = 'Pending' | 'Approved' | 'Denied'

export interface EnrollmentRequest {
  metadata: FlightctlMeta
  spec: { labels?: Record<string, string>; deviceStatus?: Record<string, unknown> }
  status?: {
    conditions?: FlightctlCondition[]
    approval?: {
      approved: boolean
      labels?: Record<string, string>
      approvedBy?: string
      approvedAt?: string
    }
  }
  state: EnrollmentState
}

export interface StatusInfo {
  status: string
  info?: string
}

export interface FlightctlDevice {
  metadata: FlightctlMeta
  spec?: Record<string, unknown>
  status?: {
    conditions?: FlightctlCondition[]
    summary?: StatusInfo
    updated?: StatusInfo
    applicationsSummary?: StatusInfo
    lastSeen?: string
    os?: { image?: string; imageDigest?: string }
    lifecycle?: StatusInfo
    systemInfo?: Record<string, unknown>
    [k: string]: unknown
  }
}

/** One device in the SSE "devices" event. */
export interface FleetDeviceState {
  name: string
  labels?: Record<string, string>
  summary: string
  updated: string
  applications: string
  lastSeen?: string
  owner?: string
}

export interface FlightctlBatch {
  selector?: { matchLabels?: Record<string, string> }
  limit?: number | string
  successThreshold?: string
}

export interface FlightctlRolloutPolicy {
  deviceSelection?: { strategy: 'BatchSequence'; sequence: FlightctlBatch[] }
  disruptionBudget?: { groupBy?: string[]; minAvailable?: number; maxUnavailable?: number }
  successThreshold?: string
  defaultUpdateTimeout?: string
}

export interface FlightctlFleet {
  metadata: FlightctlMeta
  spec: {
    selector?: { matchLabels?: Record<string, string> }
    rolloutPolicy?: FlightctlRolloutPolicy
    template?: { metadata?: { labels?: Record<string, string> }; spec: Record<string, unknown> }
  }
  managedBy?: string
  osImage?: string
}

export interface FleetBatchProgress {
  index: number
  name: string
  selector: string
  limit?: string
  successThreshold: string
  state: 'Pending' | 'Active' | 'Suspended' | 'Complete'
  matching: number
  selected: number
  updated: number
}

export interface FleetRolloutStatus {
  state: string
  message?: string
  templateVersion?: string
  deployingTemplateVersion?: string
  currentBatch?: number
  batchName?: string
  approved: boolean
  lastBatchReport?: {
    batchName: string
    successPercentage: number
    total: number
    successful: number
    failed: number
    timedOut: number
  }
  batches: FleetBatchProgress[]
  devices: number
  upToDate: number
  canResume: boolean
  resumeReason?: string
}

export interface FleetDetail {
  fleet: FlightctlFleet
  managedBy?: string
  rollout: FleetRolloutStatus
}

export interface FleetTemplateVersion {
  metadata: FlightctlMeta
  spec: { fleet: string }
  status?: Record<string, unknown>
}

export interface FleetWriteResult {
  mode: 'applied' | 'patch' | 'deleted'
  fleet?: FlightctlFleet
  gitops?: {
    resourceSync: string
    repository?: string
    repositoryURL?: string
    targetRevision?: string
    path?: string
    patch: string
    manifest?: string
    message: string
  }
  imageCheck?: ImageCheckReport
}

export interface FlightctlEvent {
  metadata: FlightctlMeta
  involvedObject: { kind: string; name: string }
  reason: string
  message: string
  type: string
  actor?: string
}

export interface EnrollmentBundle {
  csrName: string
  server: string
  uiEndpoint?: string
  expiresAt: string
  configYAML: string
  ignition: string
  shellCommand: string
  installCommand: string
  installExpiresAt: string
  qrPNG: string
}

export interface EnrollmentDecision {
  labels?: Record<string, string>
  fleet?: string
  replaceLabels?: boolean
}

/** Labels the approval and bundle forms offer. */
export const FLEET_LABEL_KEYS = ['variant', 'gpu', 'ring', 'site'] as const

export interface FleetEventQuery {
  device?: string
  fleet?: string
  reason?: string
  since?: string
}

export function deviceStateFrom(d: FlightctlDevice): FleetDeviceState {
  return {
    name: d.metadata.name,
    labels: d.metadata.labels,
    owner: d.metadata.owner,
    summary: d.status?.summary?.status ?? '',
    updated: d.status?.updated?.status ?? '',
    applications: d.status?.applicationsSummary?.status ?? '',
    lastSeen: d.status?.lastSeen
  }
}

export function summaryBadge(status: string): string {
  switch (status) {
    case 'Online':
    case 'UpToDate':
    case 'Healthy':
      return 'text-bg-success'
    case 'Degraded':
    case 'OutOfDate':
    case 'Updating':
    case 'Rebooting':
      return 'text-bg-warning'
    case 'Error':
    case 'Offline':
      return 'text-bg-danger'
    default:
      return 'text-bg-secondary'
  }
}

export function labelList(l?: Record<string, string>): string[] {
  return Object.entries(l ?? {})
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, v]) => `${k}=${v}`)
}

export interface ImageCheckReport {
  image: string
  /** The digest that was scanned and verified; what Booty rolls out. */
  pinnedImage?: string
  state: 'running' | 'done' | 'error'
  error?: string
  startedAt: string
  checkedAt?: string
  vulnerabilities: {
    counts: Record<string, number>
    total: number
    top?: Array<{
      id: string
      package: string
      severity: string
      fixedVersion?: string
      title?: string
    }>
    digest?: string
  }
  signature: { checked: boolean; verified: boolean; signer?: string; detail?: string }
  decision: { blocked: boolean; reasons?: string[]; warnings?: string[] }
}

export interface ImageCheckResult {
  enabled: boolean
  report?: ImageCheckReport
}

export interface DeviceHealth {
  available: boolean
  message?: string
  lastReport?: string
  stale: boolean
  cpuPercent?: number
  memoryPercent?: number
  diskPercent?: number
  batteryPercent?: number
  temperatureC?: number
}
