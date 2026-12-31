import {
  normalizeAutopilotStatus,
  normalizeBootyData,
  normalizeClusterInfo,
  normalizeEffectiveConfig,
  normalizeInfo,
  normalizePowerStatus,
  normalizeStorage,
  type AutopilotStatus,
  type BootyData,
  type ClusterInfo,
  type EffectiveConfig,
  type Info,
  type PowerStatus,
  type RawAutopilotStatus,
  type RawBootyData,
  type RawClusterInfo,
  type RawEffectiveConfig,
  type RawInfo,
  type RawPowerStatus,
  type RawStorage,
  type Storage,
  type EnrollmentBundle,
  type EnrollmentDecision,
  type EnrollmentRequest,
  type FleetEventQuery,
  type FlightctlDevice,
  type FlightctlEvent,
  type FlightctlFleet,
  type FleetDetail,
  type FleetTemplateVersion,
  type FleetWriteResult,
  type ImageCheckResult,
  type DeviceHealth,
  type ZFSApplyResult,
  type ZFSEvent,
  type ZFSJobRequest,
  type ZFSJobResult,
  type ZFSObject,
  type ZFSPreview,
  type ZFSResource,
  type ZFSSample,
  type ZFSSnapshotDiff,
  type ZFSSnapshotList,
  type ZFSSnapshotListing
} from '@/types'

export class ApiError extends Error {
  readonly status: number
  readonly details: Record<string, unknown>

  constructor(status: number, message: string, details: Record<string, unknown> = {}) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.details = details
  }
}

async function errorFromResponse(response: Response): Promise<ApiError> {
  const fallback = `HTTP ${response.status}`
  try {
    const body: unknown = await response.json()
    if (body && typeof body === 'object' && 'error' in body) {
      const { error: message, ...details } = body as { error: unknown } & Record<string, unknown>
      if (typeof message === 'string' && message.length > 0) {
        return new ApiError(response.status, message, details)
      }
    }
  } catch {
    // body was not JSON; fall through to the status-code message
  }
  return new ApiError(response.status, fallback)
}

async function fetchJSON(
  path: string,
  init?: RequestInit
): Promise<{ body: unknown; status: number }> {
  const response = await fetch(path, init)
  if (!response.ok) {
    throw await errorFromResponse(response)
  }
  try {
    return { body: await response.json(), status: response.status }
  } catch {
    throw new ApiError(response.status, `Unexpected response from ${path}: not JSON`)
  }
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  // Callers of the untyped helpers take responsibility for the shape; the
  // endpoint helpers below run the body through a normaliser instead.
  return (await fetchJSON(path, init)).body as T
}

function isJSONObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

/**
 * GETs path and hands the body to normalize. A body that is not a JSON
 * object, or that the normaliser cannot digest, becomes an ApiError so the
 * view's error alert shows it instead of the page rendering garbage.
 */
export async function apiGetNormalized<T>(
  path: string,
  normalize: (raw: Record<string, unknown>) => T
): Promise<T> {
  const { body, status } = await fetchJSON(path)
  if (!isJSONObject(body)) {
    const kind = body === null ? 'null' : Array.isArray(body) ? 'an array' : typeof body
    throw new ApiError(status, `Unexpected response from ${path}: expected an object, got ${kind}`)
  }
  try {
    return normalize(body)
  } catch (err) {
    const reason = err instanceof Error ? err.message : String(err)
    throw new ApiError(status, `Unexpected response from ${path}: ${reason}`)
  }
}

// The casts below only widen an already-checked JSON object to the
// all-optional Raw* wire type; the normaliser defends every field.

/** GET /booty.json: registered and unknown hosts. */
export function getBootyData(): Promise<BootyData> {
  return apiGetNormalized('/booty.json', (raw) => normalizeBootyData(raw as RawBootyData))
}

/** GET /info: versions, fleet, targets, Secure Boot, autopilot and power summaries. */
export function getInfo(): Promise<Info> {
  return apiGetNormalized('/info', (raw) => normalizeInfo(raw as RawInfo))
}

/** Query variants of GET /autopilot the UI uses. */
export type AutopilotQuery = '' | '?events=all' | '?releases=all'

/** GET /autopilot (optionally the whole event ring or release history). */
export function getAutopilotStatus(query: AutopilotQuery = ''): Promise<AutopilotStatus> {
  return apiGetNormalized(`/autopilot${query}`, (raw) =>
    normalizeAutopilotStatus(raw as RawAutopilotStatus)
  )
}

/** GET /power. */
export function getPowerStatus(): Promise<PowerStatus> {
  return apiGetNormalized('/power', (raw) => normalizePowerStatus(raw as RawPowerStatus))
}

/** GET /storage. */
export function getStorage(): Promise<Storage> {
  return apiGetNormalized('/storage', (raw) => normalizeStorage(raw as RawStorage))
}

/** GET /cluster. */
export function getClusterInfo(): Promise<ClusterInfo> {
  return apiGetNormalized('/cluster', (raw) => normalizeClusterInfo(raw as RawClusterInfo))
}

/** GET /config. */
export function getEffectiveConfig(): Promise<EffectiveConfig> {
  return apiGetNormalized('/config', (raw) => normalizeEffectiveConfig(raw as RawEffectiveConfig))
}

export function apiGet<T>(path: string): Promise<T> {
  return request<T>(path)
}

export async function apiGetText(path: string): Promise<string> {
  const response = await fetch(path)
  if (!response.ok) {
    throw await errorFromResponse(response)
  }
  return response.text()
}

/** Throws when POST /platform/config saved settings but could not sync them. */
export async function postPlatformConfig(body: unknown): Promise<void> {
  const res = await apiPost<{ warnings?: string[] }>('/platform/config', body)
  if (res?.warnings?.length) {
    throw new Error(`Settings saved, but not applied to the cluster: ${res.warnings.join('; ')}`)
  }
}

export function apiPost<T>(path: string, body: unknown): Promise<T> {
  return request<T>(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body)
  })
}

export function apiPut<T>(path: string, body: unknown): Promise<T> {
  return request<T>(path, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body)
  })
}

export function apiDelete<T>(path: string): Promise<T> {
  return request<T>(path, { method: 'DELETE' })
}

export function errorMessage(err: unknown): string {
  if (err instanceof ApiError) return err.message
  if (err instanceof Error) return err.message
  return String(err)
}

// ZFS (/api/zfs). Mutations always go through a preview and a typed
// confirmation; the server enforces both.

export function zfsList(resource: ZFSResource): Promise<ZFSObject[]> {
  return request<{ items?: ZFSObject[] }>(`/api/zfs/${resource}`).then((r) => r.items ?? [])
}

export function zfsPreview(object: Record<string, unknown>, gitops = false): Promise<ZFSPreview> {
  return apiPost<ZFSPreview>('/api/zfs/preview', { object, gitops })
}

export function zfsCreateJob(req: ZFSJobRequest): Promise<ZFSJobResult> {
  return apiPost<ZFSJobResult>('/api/zfs/jobs', req)
}

export function zfsApply(
  object: Record<string, unknown>,
  confirm: string,
  gitops = false
): Promise<ZFSApplyResult> {
  return apiPost<ZFSApplyResult>('/api/zfs/objects', { object, confirm, gitops })
}

export function zfsEvents(): Promise<ZFSEvent[]> {
  return request<{ items?: ZFSEvent[] }>('/api/zfs/events').then((r) => r.items ?? [])
}

export function zfsMetrics(node: string): Promise<ZFSSample[]> {
  return request<{ samples?: ZFSSample[] }>(
    `/api/zfs/metrics?node=${encodeURIComponent(node)}`
  ).then((r) => r.samples ?? [])
}

export function zfsSnapshotList(dataset: string): Promise<ZFSSnapshotList> {
  return request<ZFSSnapshotList>(zfsSnapshotURL('list', { dataset })).then((r) => ({
    dataset: r.dataset ?? dataset,
    snapshots: r.snapshots ?? []
  }))
}

export function zfsSnapshotBrowse(
  dataset: string,
  snapshot: string,
  path: string
): Promise<ZFSSnapshotListing> {
  return request<ZFSSnapshotListing>(zfsSnapshotURL('browse', { dataset, snapshot, path })).then(
    (r) => ({ path: r.path ?? '/', entries: r.entries ?? [], truncated: !!r.truncated })
  )
}

export function zfsSnapshotDiff(
  dataset: string,
  from: string,
  to: string
): Promise<ZFSSnapshotDiff> {
  return request<ZFSSnapshotDiff>(zfsSnapshotURL('diff', { dataset, from, to })).then((r) => ({
    dataset: r.dataset ?? dataset,
    from: r.from ?? from,
    to: r.to ?? to,
    entries: r.entries ?? [],
    truncated: !!r.truncated
  }))
}

export function zfsSnapshotURL(
  endpoint: 'list' | 'browse' | 'file' | 'diff',
  params: Record<string, string>
): string {
  const q = new URLSearchParams(Object.entries(params).filter(([, v]) => v !== ''))
  return `/api/zfs/snapshots/${endpoint}?${q.toString()}`
}

// Flight Control (/api/fleet), proxied by Booty with its service identity.

export function fleetEnrollments(state = 'pending'): Promise<EnrollmentRequest[]> {
  const q = state ? `?state=${encodeURIComponent(state)}` : ''
  return request<{ items?: EnrollmentRequest[] }>(`/api/fleet/enrollmentrequests${q}`).then(
    (r) => r.items ?? []
  )
}

export function fleetDecide(
  name: string,
  approve: boolean,
  decision: EnrollmentDecision = {}
): Promise<unknown> {
  const verb = approve ? 'approve' : 'deny'
  return apiPost(`/api/fleet/enrollmentrequests/${encodeURIComponent(name)}/${verb}`, decision)
}

export function fleetCreateBundle(
  ttl: string,
  labels: Record<string, string>
): Promise<EnrollmentBundle> {
  return apiPost<EnrollmentBundle>('/api/fleet/enrollment-bundles', { ttl, labels })
}

export function fleetDevices(
  q: { labelSelector?: string; status?: string; fleet?: string } = {}
): Promise<FlightctlDevice[]> {
  const p = new URLSearchParams()
  for (const [k, v] of Object.entries(q)) if (v) p.set(k, v)
  const qs = p.toString()
  return request<{ items?: FlightctlDevice[] }>(`/api/fleet/devices${qs ? '?' + qs : ''}`).then(
    (r) => r.items ?? []
  )
}

export function fleetDevice(name: string): Promise<FlightctlDevice> {
  return request<FlightctlDevice>(`/api/fleet/devices/${encodeURIComponent(name)}`)
}

export function fleetSetDeviceLabels(
  name: string,
  labels: Record<string, string>
): Promise<FlightctlDevice> {
  return apiPut<FlightctlDevice>(`/api/fleet/devices/${encodeURIComponent(name)}/labels`, {
    labels
  })
}

export function fleetResumeDevice(name: string): Promise<{ resumed: number }> {
  return apiPost(`/api/fleet/devices/${encodeURIComponent(name)}/resume`, {})
}

export function fleetDecommissionDevice(
  name: string,
  target: 'Unenroll' | 'FactoryReset',
  confirm: string
): Promise<unknown> {
  return apiPost(`/api/fleet/devices/${encodeURIComponent(name)}/decommission`, { target, confirm })
}

export interface FleetSpecChange {
  path: string
  op: 'added' | 'removed' | 'changed'
  template?: unknown
  rendered?: unknown
  parameterized?: boolean
}

export interface FleetRenderedView {
  device: string
  fleet?: string
  base: string
  templateVersion?: string
  fleetTemplateVersion?: string
  outdated: boolean
  renderedVersion?: string
  conflictPaused: boolean
  diff: FleetSpecChange[]
}

export function fleetRendered(name: string): Promise<FleetRenderedView> {
  return request<FleetRenderedView>(`/api/fleet/devices/${encodeURIComponent(name)}/rendered`)
}

/** WebSocket URL of a device console (no credentials in it). */
export function fleetConsoleURL(name: string, reason: string, cols: number, rows: number): string {
  const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:'
  const q = new URLSearchParams({
    reason,
    cols: String(cols),
    rows: String(rows),
    term: 'xterm-256color'
  })
  return `${proto}//${window.location.host}/api/fleet/devices/${encodeURIComponent(name)}/console?${q}`
}

export function fleetFleets(): Promise<FlightctlFleet[]> {
  return request<{ items?: FlightctlFleet[] }>('/api/fleet/fleets').then((r) => r.items ?? [])
}

const fleetPath = (name: string) => `/api/fleet/fleets/${encodeURIComponent(name)}`

export function fleetGet(name: string): Promise<FleetDetail> {
  return request<FleetDetail>(fleetPath(name))
}

export function fleetVersions(name: string): Promise<FleetTemplateVersion[]> {
  return request<{ items?: FleetTemplateVersion[] }>(`${fleetPath(name)}/templateversions`).then(
    (r) => r.items ?? []
  )
}

export function fleetCreate(
  fleet: FlightctlFleet,
  imageCheckOverride = ''
): Promise<FleetWriteResult> {
  return apiPost<FleetWriteResult>('/api/fleet/fleets', {
    fleet,
    ...(imageCheckOverride ? { imageCheckOverride } : {})
  })
}

export function fleetReplace(
  fleet: FlightctlFleet,
  imageCheckOverride = ''
): Promise<FleetWriteResult> {
  return apiPut<FleetWriteResult>(fleetPath(fleet.metadata.name), {
    fleet,
    ...(imageCheckOverride ? { imageCheckOverride } : {})
  })
}

export function fleetImageCheck(image: string, force = false): Promise<ImageCheckResult> {
  return apiPost<ImageCheckResult>('/api/fleet/imagechecks', { image, force })
}

export function fleetImageCheckGet(image: string): Promise<ImageCheckResult> {
  return apiGet<ImageCheckResult>(`/api/fleet/imagechecks?image=${encodeURIComponent(image)}`)
}

export function fleetDeviceHealth(name: string): Promise<DeviceHealth> {
  return apiGet<DeviceHealth>(`/api/fleet/devices/${encodeURIComponent(name)}/health`)
}

export function fleetResume(
  name: string,
  successThreshold = '',
  imageCheckOverride = ''
): Promise<FleetWriteResult> {
  return apiPost<FleetWriteResult>(`${fleetPath(name)}/resume`, {
    confirm: name,
    successThreshold,
    ...(imageCheckOverride ? { imageCheckOverride } : {})
  })
}

export function fleetRollback(
  name: string,
  templateVersion: string,
  imageCheckOverride = ''
): Promise<FleetWriteResult> {
  return apiPost<FleetWriteResult>(`${fleetPath(name)}/rollback`, {
    confirm: name,
    templateVersion,
    ...(imageCheckOverride ? { imageCheckOverride } : {})
  })
}

export function fleetEvents(q: FleetEventQuery = {}): Promise<FlightctlEvent[]> {
  const p = new URLSearchParams()
  for (const [k, v] of Object.entries(q)) if (v) p.set(k, v)
  const qs = p.toString()
  return request<{ items?: FlightctlEvent[] }>(`/api/fleet/events${qs ? '?' + qs : ''}`).then(
    (r) => r.items ?? []
  )
}

export interface FleetStatusInfo {
  enabled: boolean
  domain?: string
  telemetry?: boolean
  imageChecks?: boolean
}

export function fleetStatus(): Promise<FleetStatusInfo> {
  return apiGet<FleetStatusInfo>('/api/fleet/status')
}

export function fleetTelemetryProvider(): Promise<{
  name: string
  provider: Record<string, unknown>
}> {
  return apiGet('/api/fleet/telemetryconfig')
}
