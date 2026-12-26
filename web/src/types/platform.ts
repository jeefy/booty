export type PlatformMode = 'off' | 'solo' | 'fleet'
export type ExposureMode = 'simple' | 'custom'
export type MonitoringProfile = 'lite' | 'prometheus'
export type GiteaDB = 'sqlite' | 'postgres'
export type TLSMode = 'local-ca' | 'acme'
export type BackupProvider = 's3' | 'gcp' | 'azure'

export interface BackupConfig {
  enabled: boolean
  provider?: BackupProvider
  bucket?: string
  region?: string
  endpoint?: string
  prefix?: string
  dailySchedule?: string
  weeklySchedule?: string
  dailyTTL?: string
  weeklyTTL?: string
  includedNamespaces?: string[]
  hasCredentials?: boolean
}

export interface KuredConfig {
  enabled: boolean
  period?: string
  timeZone?: string
  startTime?: string
  endTime?: string
  rebootDays?: string[]
  uncordonSafetyNet: boolean
}

export interface DeschedulerConfig {
  enabled: boolean
  schedule?: string
  lowNodePodThreshold?: number
  targetPodThreshold?: number
}

export interface SpegelConfig {
  enabled: boolean
  mirroredRegistries?: string[]
  hostPort?: number
  nodePort?: number
}

export interface StorageConfig {
  enabled: boolean
  parentDataset?: string
  snapshotParentDataset?: string
  defaultClass?: '' | 'dataset' | 'zvol'
  zvol: boolean
  reclaimPolicy?: 'Delete' | 'Retain'
}

export interface DNSRewrite {
  domain: string
  answer: string
}

export interface DNSConfig {
  corednsEnabled: boolean
  adguardEnabled: boolean
  adguardReplicas?: number
  adguardIP?: string
  adguardSecondaryIP?: string
  upstreams?: string[]
  rewrites?: DNSRewrite[]
}

export interface AddonsConfig {
  initialized?: boolean
  backups: BackupConfig
  kured: KuredConfig
  descheduler: DeschedulerConfig
  spegel: SpegelConfig
  dns: DNSConfig
  storage?: StorageConfig
}

export interface BootstrapStep {
  name: string
  status: 'pending' | 'running' | 'ready' | 'failed'
  message?: string
  updatedAt?: string
}

export interface BootstrapState {
  phase: 'pending' | 'running' | 'ready' | 'failed'
  startedAt?: string
  completedAt?: string
  lastError?: string
  steps?: BootstrapStep[]
}

export interface PlatformState {
  mode: PlatformMode
  clusterName: string
  controlPlaneEndpoint: string
  promotedAt?: string
  networking: {
    exposure: ExposureMode
    domain?: string
    metallbPool?: string
    tls: TLSMode
  }
  monitoring: MonitoringProfile
  giteaDB: GiteaDB
  addons?: AddonsConfig
  bootstrap: BootstrapState
}

export interface EnrollmentTokenInfo {
  id: string
  createdAt: string
  expiresAt: string
  note?: string
}

export interface PlatformStatusResponse {
  state: PlatformState
  canPromote: boolean
  canDowngrade: boolean
  promoteWarnings?: string[]
  enrollmentTokens?: EnrollmentTokenInfo[]
  k0sCached: boolean
  k0sVersion: string
  bootyURL: string
}

export interface FleetTokenResponse {
  token: string
  expiresAt: string
  joinCommand: string
}

export interface CuratedApp {
  id: string
  name: string
  category: string
  description: string
  repoURL: string
  chart: string
  version: string
  namespace: string
  serviceName: string
  servicePort: number
  defaultSubhost: string
  stateful: boolean
  defaultValues: string
  homeURL?: string
  secrets?: Array<{
    secretName: string
    key: string
    label: string
    description?: string
    required: boolean
  }>
}

export interface ArtifactHubResult {
  packageId: string
  name: string
  normalizedName: string
  displayName?: string
  description?: string
  version: string
  appVersion?: string
  logoURL?: string
  stars: number
  official: boolean
  verified: boolean
  repoName: string
  repoURL: string
  oci?: boolean
}

export interface ArtifactHubDetail extends ArtifactHubResult {
  readme?: string
  defaultValues?: string
  versions?: string[]
}

export interface HelmRepo {
  name: string
  url: string
  oci: boolean
  addedAt?: string
}

export interface InstalledAppStatus {
  name: string
  namespace: string
  source: string
  presetId?: string
  repoURL: string
  chart: string
  version: string
  valuesYAML?: string
  expose: boolean
  hostname?: string
  serviceName?: string
  servicePort?: number
  stateful?: boolean
  installedAt: string
  updatedAt: string
  syncStatus?: string
  healthStatus?: string
  readyPods: number
  totalPods: number
  openPRs?: Array<{
    number: number
    title: string
    htmlURL: string
    labels?: string[]
  }>
}

export type ReceiverType = 'discord' | 'slack' | 'ntfy' | 'pushover' | 'email' | 'webhook'

export interface AlertReceiver {
  id: string
  name: string
  type: ReceiverType
  enabled: boolean
  severities?: string[]
  webhookURL?: string
  channel?: string
  serverURL?: string
  topic?: string
  token?: string
  userKey?: string
  smtpHost?: string
  smtpPort?: number
  smtpUsername?: string
  smtpPassword?: string
  from?: string
  to?: string
  hasSecret?: boolean
}

export interface ActiveAlert {
  fingerprint?: string
  name: string
  severity: string
  state: string
  summary: string
  description?: string
  source?: string
  labels?: Record<string, string>
  url?: string
  startsAt?: string
  silenced?: boolean
}

export interface AlertSilence {
  id: string
  alertName: string
  matcher?: string
  comment?: string
  createdAt: string
  endsAt: string
}

export interface AlertRulePack {
  id: string
  name: string
  description: string
  enabled: boolean
  path: string
}
