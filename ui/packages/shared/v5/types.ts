import type { CloneEndpoint } from './lib/checkpoints'
import type { RawExplain } from './lib/plan'
import type { ProfileId, SinkStatus } from './lib/supabase'
import type { ApiDiffChange } from './lib/verdict'

export type Source = 'live' | 'demo'

export type CallOptions = { demo?: boolean }

export type Result<T> = { data: T; source: Source; error: null } | { data: null; source: 'live'; error: string }

export type CapabilityKey =
  | 'pg19'
  | 'zfs'
  | 'joe'
  | 'supabase'
  | 'checkpoints'
  | 'migration-verdicts'
  | 'diff'
  | 'subclones'
  | 'pull'
  | 'masking'
  | 'cdc'
  | 'governance'
  | 'parity'

export type Capability = { key: CapabilityKey; label: string; enabled: boolean; detail?: string }

export type CapabilityMap = Partial<Record<CapabilityKey, boolean>>

export type StudioStatus = { version: string | null; clones: CloneEndpoint[]; capabilities: Capability[]; pools?: string[] }

// ── Branches, Clones & PG18 Subclones ─────────────────────────────────────────

export type BranchMap = Record<string, string>
export type BranchView = { name: string; snapshotID: string }

export type SubcloneInfo = {
  name: string
  cloneId: string
  templateDb: string
  createdAt: string
  dsn: string
  status: string
}

export type CreateSubclonesRequest = {
  name?: string
  count?: number
  targetDb?: string
  templateDb?: string
}

export type CreateSubclonesResponse = {
  subclones: SubcloneInfo[]
}

// ── Embedded Joe ──────────────────────────────────────────────────────────────

export type PassMode = 'cold' | 'warm' | 'both'

export type JoeSession = {
  id: string
  user: string
  name: string
  clone_id: string
  branch?: string
  created_at: string
  last_active_at: string
  history_count: number
  clone_created: boolean
}

export type CreateJoeSessionRequest = {
  name?: string
  clone_id?: string
  branch?: string
  snapshot_id?: string
}

export type UpdateJoeSessionRequest = {
  name?: string
  clone_id?: string
  branch?: string
}

export type ExplainRequest = {
  cloneId?: string
  sessionId?: string
  sql: string
  passes: PassMode
  rlsClaims?: Record<string, unknown>
}

export type ExplainPassSummary = {
  executionTimeMs?: number
  planningTimeMs?: number
  sharedHitBlocks?: number
  sharedReadBlocks?: number
}

export type ExplainPass = {
  name: 'cold' | 'warm'
  passNumber?: number
  plan: RawExplain[]
  planText?: string
  summary?: ExplainPassSummary
}

export type ExplainResponse = {
  passes: ExplainPass[]
  planText?: string
  executionTimeMs?: number
  planningTimeMs?: number
  fingerprint?: string
}

export type JoePlanRequest = {
  cloneId?: string
  sessionId?: string
  sql: string
  rlsClaims?: Record<string, unknown>
}

export type JoePlanResponse = {
  session_id?: string
  clone_id: string
  fingerprint?: string
  query: string
  plan_json?: RawExplain | RawExplain[] | string
  plan_text: string
  executed_at?: string
}

export type JoeExecRequest = {
  cloneId?: string
  sessionId?: string
  sql: string
}

export type JoeExecResponse = {
  session_id?: string
  clone_id: string
  query: string
  status: string
  command_tag?: string
  duration_ms: number
  rows_affected: number
  executed_at?: string
}

export type JoeResetRequest = {
  cloneId?: string
  sessionId?: string
  snapshotId?: string
  latest?: boolean
}

export type JoeResetResponse = {
  session_id?: string
  clone_id: string
  status: string
  snapshot_id?: string
  latest?: boolean
  executed_at?: string
}

export type JoeHistoryEntry = {
  id: string
  user?: string
  session_id?: string
  clone_id: string
  command: 'explain' | 'plan' | 'exec' | 'reset' | string
  fingerprint?: string
  query?: string
  plan_text?: string
  status?: string
  duration_ms?: number
  rows_affected?: number
  passes?: number
  executed_at: string
}

export type JoeHistoryResponse = {
  entries: JoeHistoryEntry[]
  total: number
}

// ── Diff ──────────────────────────────────────────────────────────────────────

export type DiffRequest = {
  sourceCloneId?: string
  targetCloneId?: string
  sourceBranch?: string
  targetBranch?: string
  checkpointName?: string
  schemas?: string[]
  includeData?: boolean
  includePostgREST?: boolean
  postgrestSchemas?: string[]
  from?: string
  to?: string
}

export type DiffChangeKind = 'added' | 'dropped' | 'modified'

export type SchemaDiffDto = {
  schemas?: { name: string; change: DiffChangeKind }[] | null
  tables?: { schema: string; name: string; change: DiffChangeKind; columns?: { name: string; change: DiffChangeKind }[] }[] | null
  views?: { schema: string; name: string; change: DiffChangeKind }[] | null
  functions?: { schema: string; name: string; change: DiffChangeKind }[] | null
  enums?: { schema: string; name: string; change: DiffChangeKind }[] | null
}

export type PostgRESTWarningDto = {
  severity: 'breaking' | 'warning' | string
  code: string
  object: string
  message: string
}

export type TableDataDeltaDto = {
  schema: string
  table: string
  sourceRows: number
  targetRows: number
  rowDelta: number
  sourceBytes: number
  targetBytes: number
  byteDelta: number
  exact: boolean
}

export type DiffResponse = {
  sourceCloneId?: string
  targetCloneId?: string
  sourceBranch?: string
  targetBranch?: string
  checkpointName?: string
  hasSchemaChanges?: boolean
  hasBreakingPostgREST?: boolean
  schemaDiff: {
    schemas: { name: string; change: DiffChangeKind }[]
    tables: { schema: string; name: string; change: DiffChangeKind; columns?: { name: string; change: DiffChangeKind }[] }[]
    views: { schema: string; name: string; change: DiffChangeKind }[]
    functions: { schema: string; name: string; change: DiffChangeKind }[]
    enums: { schema: string; name: string; change: DiffChangeKind }[]
  }
  migrationSQL: string
  postgrestWarnings: PostgRESTWarningDto[]
  dataDeltas: TableDataDeltaDto[]
  changes: ApiDiffChange[]
  sql?: string
}

// ── Logical CDC & Unified PII Masking ─────────────────────────────────────────

export type MaskingProvenance = {
  masking_policy_sha: string
  git_sha?: string
  config_version?: string
  new_column_policy?: string
  validated_at?: string
}

export type CDCStatus = {
  running: boolean
  slot_name: string
  publication?: string
  state: string
  restart_lsn?: string
  applied_lsn?: string
  slot_lost: boolean
  lag_bytes: number
  max_slot_wal_keep_bytes: number
  lag_percent: number
  paused: boolean
  pause_reason?: string
  alerts?: string[]
  samples_recorded: number
  last_sample_at?: string
  initial_copy_completed?: boolean
  initial_rows_applied?: number
  events_applied?: number
  rows_not_found?: number
  ddl_events_seen?: number
  last_event_at?: string
  last_error?: string
  ddl_capture_mode: string
  last_ddl_at?: string
  pending_resync_tables?: string[]
  held_promotion: boolean
  hold_reasons?: string[]
  provenance?: MaskingProvenance
}

export type CDCStartRequest = {
  source_dsn: string
  target_dsn: string
  slot_name?: string
  publication_name?: string
  create_publication?: boolean
  create_slot?: boolean
  run_initial_copy?: boolean
  ddl_capture_mode?: string
  masking_config_yaml?: string
  pool: string
}

export type CDCStopRequest = {
  drop_slot?: boolean
  drop_publication?: boolean
  uninstall_ddl_trigger?: boolean
}

export type CDCApproveColumnOptions = CallOptions & {
  rule?: string
  allowUnmasked?: boolean
  resume?: boolean
}

export type CDCPreflightCheck = {
  name?: string
  check?: string
  ok?: boolean
  passed?: boolean
  status?: string
  message?: string
  detail?: string
}

export type CDCPreflightReport = {
  ready?: boolean
  ok?: boolean
  checks?: CDCPreflightCheck[]
  warnings?: string[]
  errors?: string[]
  [key: string]: unknown
}

export type MaskingValidateResponse = {
  provenance?: MaskingProvenance
  valid?: boolean
  policy_sha?: string
  masking_policy_sha?: string
  rules_applied?: number
  errors?: string[]
  warnings?: string[]
  [key: string]: unknown
}

export type MaskingDiscoverFinding = {
  table?: string
  column?: string
  category?: string
  pii_type?: string
  confidence?: string | number
  recommended_transform?: string
  transform?: string
  reason?: string
  covered?: boolean
}

export type MaskingDiscoverResponse = {
  findings?: MaskingDiscoverFinding[]
  candidates?: MaskingDiscoverFinding[]
  columns?: MaskingDiscoverFinding[]
  suggested_yaml?: string
  [key: string]: unknown
}

export type MaskingSubsetPlanResponse = {
  mode?: string
  tables?: unknown[]
  steps?: unknown[]
  warnings?: string[]
  [key: string]: unknown
}

// ── ZFS Pull / Push & Remotes ─────────────────────────────────────────────────

export type PullMode = 'full' | 'incremental' | 'resume' | 'noop'

export type PullRemote = {
  name: string
  url: string
  token_env?: string
  added_at?: string
}

export type SnapshotEntry = {
  guid: string
  snapshot_name: string
  data_state_at?: string
  creation?: number
}

export type SnapshotManifest = {
  guid: string
  snapshot_name: string
  branch: string
  data_state_at: string
  arch: string
  pg_major: number
  pg_minor: number
  glibc_version: string
  collation_version: string
  zfs_features?: string[]
  masking_policy_sha?: string
  masked_only: boolean
  has_brt_subclones: boolean
  available_snapshots?: SnapshotEntry[]
}

export type CompatibilityIssue = {
  check: string
  severity: string
  local?: string
  remote?: string
  message: string
}

export type CompatibilityReport = {
  compatible: boolean
  issues?: CompatibilityIssue[]
}

export type PullSyncRequest = {
  remote: string
  branch: string
  target_dataset?: string
  require_masked?: boolean
  resume?: boolean
  force?: boolean
  skip_intermediaries?: boolean
  dry_run?: boolean
}

export type PullSyncResult = {
  remote: string
  branch: string
  mode: PullMode
  base_guid?: string
  target_guid: string
  local_snapshot: string
  bytes_transferred: number
  resumed: boolean
  properties_applied: number
  hold_tag?: string
  duration_ms: number
  plan?: {
    mode: PullMode
    target_snapshot: string
    base_snapshot?: string
    compatibility: CompatibilityReport
  }
}

export type PushRequest = {
  remote: string
  branch: string
  snapshot?: string
  dry_run?: boolean
  target_dataset?: string
  require_masked?: boolean
  force?: boolean
  skip_intermediaries?: boolean
}

export type PushResult = {
  remote: string
  branch: string
  mode: PullMode
  base_guid?: string
  target_guid?: string
  local_snapshot?: string
  remote_snapshot?: string
  dataset?: string
  bytes_transferred: number
  duration_ms: number
  dry_run?: boolean
  compatible: boolean
  compatibility?: CompatibilityReport
  resume_token?: string
}

export type AbortReceiveResult = {
  aborted: boolean
  target_dataset: string
}

// ── Supabase Companion Stack ──────────────────────────────────────────────────

export type SupabaseUrls = {
  postgres?: string
  api?: string
  rest?: string
  auth?: string
  mailpitUi?: string
  mailpitApi?: string
  realtime?: string
  storage?: string
  storageProxy?: string
  edgeFunctions?: string
  studio?: string
  app?: string
}

export type SupabaseServiceState = {
  name: string
  containerName?: string
  image?: string
  state: string
  shared?: boolean
  memoryLimitMB?: number
  port?: number
  url?: string
}

export type SupabaseState = {
  branchId?: string
  budgetMiB: number
  perBranchMemoryMB?: number
  sharedMemoryMB?: number
  profile: ProfileId
  state?: string
  urls?: SupabaseUrls
  services?: SupabaseServiceState[]
  safeSinksEnabled?: boolean
  sinksApplied?: boolean
  networkIsolated?: boolean
  internalNetwork?: string
  cloneEgressWarning?: string
  blockExternalWebhooks?: boolean
  blockExternalEmail?: boolean
  sinks: SinkStatus[]
}

export type UpdateSupabaseStackOptions = CallOptions & {
  piiIsolated?: boolean
  appContainerImage?: string
  appContainerPort?: number
  appContainerMemoryMB?: number
}

export type AuthImpersonateResponse = {
  branchId?: string
  token: string
  role?: string
  sub?: string
  email?: string
  expiresAt?: string
  claims?: Record<string, unknown>
  rlsSessionSql?: string
}

// ── Governance & Provenance ───────────────────────────────────────────────────

export type QuotaPolicy = {
  maxClonesPerUser: number
  maxClonesPerAgent: number
  maxStorageBytesPerUser: number
  defaultIdleTTLMinutes: number
  requireMaskedForAgents: boolean
  requireMaskedForPull: boolean
  require_network_isolation_for_pii: boolean
  allowedMaskingShas?: string[]
}

export type Provenance = {
  sourceDataStateAt?: string
  lagSeconds: number
  maskingPolicySha?: string
  masked: boolean
  pgVersion?: string
  glibcVersion?: string
  collationVersion?: string
  parentBranch?: string
  snapshotId?: string
  createdAt?: string
}

export type ProvenanceResponse = {
  kind: 'clone' | 'branch' | 'snapshot' | string
  id: string
  stamped: boolean
  provenance: Provenance
}

export type GovernanceEvaluateRequest = {
  action: 'clone' | 'pull'
  snapshotId?: string
  user?: string
  agent?: string
  requestedStorageBytes?: number
}

export type GovernanceDecision = {
  allowed: boolean
  exit_code?: number
  rule?: string
  reason?: string
}
