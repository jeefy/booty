/** Wire types for /api/zfs (pkg/zfs/service). Objects stay loosely typed. */

export type ZFSObject = {
  apiVersion?: string
  kind?: string
  metadata: {
    name: string
    namespace?: string
    labels?: Record<string, string>
    annotations?: Record<string, string>
  }
  spec?: Record<string, unknown>
  status?: Record<string, unknown>
}

export type ZFSResource = 'pools' | 'devices' | 'datasets' | 'policies' | 'pipelines' | 'jobs'

export interface ZFSFinding {
  severity: 'Block' | 'Warn' | string
  code: string
  message: string
}

export interface ZFSGitOps {
  instance: string
  committable: boolean
  path?: string
  patch: string
}

export interface ZFSPreview {
  kind: string
  name: string
  namespace?: string
  node?: string
  cli: string
  findings: ZFSFinding[]
  blocked: boolean
  destructive: boolean
  confirmName: string
  exists: boolean
  manifest: string
  gitops?: ZFSGitOps
}

export interface ZFSJobRequest {
  action: string
  targetRef: { kind: string; name: string }
  parameters?: Record<string, string>
  dryRun?: boolean
  confirm?: string
  namespace?: string
  nodeName?: string
}

export interface ZFSJobResult {
  namespace: string
  name: string
  preview: ZFSPreview
}

export interface ZFSApplyResult {
  mode: 'applied' | 'committed' | 'patch'
  commit?: string
  path?: string
  preview: ZFSPreview
}

export interface ZFSEvent {
  uid: string
  type: string
  reason: string
  message: string
  kind: string
  name: string
  namespace?: string
  count?: number
  lastTimestamp?: string
}

export interface ZFSSample {
  name: string
  labels?: Record<string, string>
  value: number
}

/** Actions per target kind (mirrors plan.Actions in pkg/zfs/plan/job.go). */
export const ZFS_JOB_ACTIONS: Record<string, string[]> = {
  ZFSPool: [
    'pool.scrub',
    'pool.trim',
    'pool.replace',
    'pool.raidzExpand',
    'pool.checkpoint',
    'pool.upgrade',
    'pool.import',
    'pool.export'
  ],
  ZFSBlockDevice: ['disk.locateLed', 'disk.wipe', 'disk.burnIn', 'disk.smartTest'],
  ZFSDataset: [
    'dataset.unlock',
    'dataset.rotateKey',
    'dataset.rollback',
    'dataset.clone',
    'dataset.fioBenchmark'
  ]
}

/** GET /api/zfs/snapshots/list (agent handleSnapshots). */
export interface ZFSSnapshotList {
  dataset: string
  snapshots: Array<{ name: string; guid: string; creation: string }>
}

/** One entry of GET /api/zfs/snapshots/browse (agent SnapshotEntry). */
export interface ZFSSnapshotEntry {
  name: string
  type: 'file' | 'dir' | 'symlink' | 'other'
  size: number
  mode: string
  modTime: string
  target?: string
}

export interface ZFSSnapshotListing {
  path: string
  entries: ZFSSnapshotEntry[]
  truncated: boolean
}

/** One line of `zfs diff -FHt` (pkg/zfs/exec DiffEntry). */
export interface ZFSDiffEntry {
  time: number
  change: '-' | '+' | 'M' | 'R'
  type: string
  path: string
  newPath?: string
}

export interface ZFSSnapshotDiff {
  dataset: string
  from: string
  to: string
  entries: ZFSDiffEntry[]
  truncated: boolean
}

export const ZFS_DIFF_CHANGES: Record<string, string> = {
  '-': 'removed',
  '+': 'created',
  M: 'modified',
  R: 'renamed'
}

/** File type indicators of `zfs diff -F`. */
export const ZFS_DIFF_TYPES: Record<string, string> = {
  F: 'file',
  '/': 'dir',
  '@': 'symlink',
  B: 'block',
  C: 'char',
  P: 'pipe',
  '=': 'socket',
  '>': 'door',
  '|': 'event port'
}

/** Joins a snapshot directory path and an entry name. */
export function joinSnapshotPath(dir: string, name: string): string {
  const base = dir.replace(/\/+$/, '')
  return `${base}/${name}`.replace(/^\/*/, '/')
}

/** Parent of a snapshot directory path ("/" stays "/"). */
export function parentSnapshotPath(dir: string): string {
  const parts = dir.split('/').filter(Boolean)
  parts.pop()
  return '/' + parts.join('/')
}

/** Display label of a metric sample's disk (agent label `device`). */
export function sampleDevice(s: ZFSSample): string {
  return s.labels?.device ?? ''
}

/** Display label of a replication sample: `namespace/pipeline`. */
export function samplePipeline(s: ZFSSample): string {
  const ns = s.labels?.namespace
  const p = s.labels?.pipeline ?? ''
  return ns ? `${ns}/${p}` : p
}
