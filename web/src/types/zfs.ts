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
