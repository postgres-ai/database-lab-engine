// Demo fixtures keep every Studio panel interactive when Demo Mode is enabled
// or when an older engine answers 405/501 for a v5 endpoint.

import { Checkpoint, CloneEndpoint, RewindResult, stableDsn } from './lib/checkpoints'
import { RawExplain, RawPlanNode } from './lib/plan'
import { buildClaims, ImpersonationRequest, MailMessage, ProfileId, unsignedJwt } from './lib/supabase'
import { staticVerify, VerifyResult } from './lib/verdict'
import type {
  AbortReceiveResult,
  BranchView,
  Capability,
  CDCPreflightReport,
  CDCStatus,
  DiffResponse,
  ExplainResponse,
  GovernanceDecision,
  JoeExecResponse,
  JoeHistoryResponse,
  JoePlanResponse,
  JoeResetResponse,
  JoeSession,
  MaskingDiscoverResponse,
  MaskingSubsetPlanResponse,
  MaskingValidateResponse,
  PassMode,
  ProvenanceResponse,
  PullRemote,
  PullSyncResult,
  PushResult,
  QuotaPolicy,
  SnapshotManifest,
  StudioStatus,
  SubcloneInfo,
  SupabaseState,
} from './types'

const MINUTE_MS = 60_000
const ago = (minutes: number) => new Date(Date.now() - minutes * MINUTE_MS).toISOString()

export const DEMO_CLONES: CloneEndpoint[] = [
  {
    id: 'agent-claude-7f3a',
    branch: 'main',
    protected: true,
    createdAt: ago(120),
    snapshot: { id: 'dblab_pool/branch/main/r0@20261208210000', branch: 'main', dataStateAt: ago(25) },
    metadata: { cloneDiffSize: 48_234_496, cloningTime: 0.42, maxIdleMinutes: 120 },
    status: { code: 'OK' },
    db: { username: 'agent', host: 'localhost', port: '6000', dbName: 'app' },
  },
  {
    id: 'agent-cursor-91bc',
    branch: 'feature/rls',
    protected: false,
    createdAt: ago(38),
    snapshot: { id: 'dblab_pool/branch/feature-rls/r0@20261208220000', branch: 'feature/rls', dataStateAt: ago(25) },
    metadata: { cloneDiffSize: 12_582_912, cloningTime: 0.31, maxIdleMinutes: 60 },
    status: { code: 'OK' },
    db: { username: 'agent', host: 'localhost', port: '6001', dbName: 'postgres' },
  },
]

export const capabilities = (): Capability[] => [
  { key: 'pg19', label: 'PG19', enabled: true, detail: 'Postgres 19 clones and upgrades' },
  { key: 'zfs', label: 'ZFS', enabled: true, detail: 'Copy-on-write snapshots and rewind' },
  { key: 'joe', label: 'Embedded Joe', enabled: true, detail: 'EXPLAIN with buffers on clones' },
  { key: 'supabase', label: 'Supabase', enabled: true, detail: 'Real-data Supabase branches' },
  { key: 'checkpoints', label: 'Checkpoints', enabled: true, detail: 'Crash-consistent clone checkpoints and rewind' },
  { key: 'migration-verdicts', label: 'Verdicts', enabled: true, detail: 'Structured migration verification verdicts' },
  { key: 'diff', label: 'Diff', enabled: true, detail: 'Schema and data diff between clones or branches' },
  { key: 'subclones', label: 'Subclones', enabled: true, detail: 'PG18 logical database subclones' },
  { key: 'cdc', label: 'Logical CDC', enabled: true, detail: 'Continuous logical replication with PII masking' },
  { key: 'masking', label: 'Masking', enabled: true, detail: 'Declarative GitOps PII masking & subsetting' },
  { key: 'pull', label: 'ZFS Pull/Push', enabled: true, detail: 'Bidirectional ZFS snapshot sync' },
  { key: 'governance', label: 'Governance', enabled: true, detail: 'Quotas, masking enforcement, and provenance' },
]

export const status = (): StudioStatus => ({
  version: 'v5.0.0-demo',
  clones: DEMO_CLONES,
  pools: ['dblab_pool'],
  capabilities: capabilities(),
})

export const branches = (): BranchView[] => [
  { name: 'main', snapshotID: 'dblab_pool/branch/main/r0@20261208210000' },
  { name: 'feature/rls', snapshotID: 'dblab_pool/branch/feature-rls/r0@20261208220000' },
  { name: 'release/v5', snapshotID: 'dblab_pool/branch/release-v5/r0@20261208203000' },
]

// ── Subclones ─────────────────────────────────────────────────────────────────

const subcloneStore = new Map<string, SubcloneInfo[]>()

const seedSubclones = (cloneId: string): SubcloneInfo[] => [
  {
    name: 'db_1',
    cloneId,
    templateDb: 'app',
    createdAt: ago(18),
    dsn: `postgresql://agent@localhost:6000/db_1`,
    status: 'ready',
  },
  {
    name: 'db_2',
    cloneId,
    templateDb: 'app',
    createdAt: ago(15),
    dsn: `postgresql://agent@localhost:6000/db_2`,
    status: 'ready',
  },
]

export const subclones = (cloneId: string): SubcloneInfo[] => {
  if (!subcloneStore.has(cloneId)) subcloneStore.set(cloneId, seedSubclones(cloneId))
  return subcloneStore.get(cloneId) ?? []
}

export const createSubclones = (cloneId: string, name?: string, count = 1, templateDb = 'app'): SubcloneInfo[] => {
  const existing = subclones(cloneId)
  const created: SubcloneInfo[] = []
  if (name?.trim()) {
    const item: SubcloneInfo = {
      name: name.trim(),
      cloneId,
      templateDb,
      createdAt: new Date().toISOString(),
      dsn: `postgresql://agent@localhost:6000/${encodeURIComponent(name.trim())}`,
      status: 'ready',
    }
    created.push(item)
  } else {
    for (let i = 0; i < Math.max(1, count); i++) {
      const idx = existing.length + i + 1
      const dbName = `db_${idx}`
      created.push({
        name: dbName,
        cloneId,
        templateDb,
        createdAt: new Date().toISOString(),
        dsn: `postgresql://agent@localhost:6000/${dbName}`,
        status: 'ready',
      })
    }
  }
  subcloneStore.set(cloneId, [...existing, ...created])
  return created
}

export const resetSubclone = (cloneId: string, dbName: string): SubcloneInfo => {
  const list = subclones(cloneId)
  const found = list.find((s) => s.name === dbName) ?? {
    name: dbName,
    cloneId,
    templateDb: 'app',
    createdAt: new Date().toISOString(),
    dsn: `postgresql://agent@localhost:6000/${dbName}`,
    status: 'ready',
  }
  const updated = { ...found, createdAt: new Date().toISOString(), status: 'ready' }
  subcloneStore.set(
    cloneId,
    list.map((s) => (s.name === dbName ? updated : s)),
  )
  return updated
}

export const deleteSubclone = (cloneId: string, dbName: string) => {
  const list = subclones(cloneId)
  subcloneStore.set(
    cloneId,
    list.filter((s) => s.name !== dbName),
  )
}

// ── Checkpoints ───────────────────────────────────────────────────────────────

const checkpointStore = new Map<string, Checkpoint[]>()

const seedCheckpoints = (cloneId: string): Checkpoint[] => [
  { id: `${cloneId}-cp1`, cloneId, label: 'clone created', createdAt: ago(42), sizeBytes: 0 },
  { id: `${cloneId}-cp2`, cloneId, label: 'seed fixtures', createdAt: ago(31), sizeBytes: 18_874_368 },
  { id: `${cloneId}-cp3`, cloneId, label: 'before-migration', createdAt: ago(6), sizeBytes: 25_165_824 },
]

export const checkpoints = (cloneId: string) => {
  if (!checkpointStore.has(cloneId)) checkpointStore.set(cloneId, seedCheckpoints(cloneId))
  return checkpointStore.get(cloneId) ?? []
}

export const createCheckpoint = (cloneId: string, label: string): Checkpoint => {
  const list = checkpoints(cloneId)
  const checkpoint = {
    id: `${cloneId}-cp${list.length + 1}`,
    cloneId,
    label,
    createdAt: new Date().toISOString(),
    sizeBytes: 0,
  }
  checkpointStore.set(cloneId, [...list, checkpoint])
  return checkpoint
}

export const rewind = (clone: CloneEndpoint, checkpointId: string): RewindResult => ({
  checkpointId,
  dsn: stableDsn(clone),
  durationMs: 180 + Math.round(Math.random() * 240),
})

// ── Embedded Joe ──────────────────────────────────────────────────────────────

let demoSessions: JoeSession[] = [
  {
    id: 'joe-sess-main-1',
    user: 'dev@postgres.ai',
    name: 'orders-index-tuning',
    clone_id: 'agent-claude-7f3a',
    branch: 'main',
    created_at: ago(45),
    last_active_at: ago(3),
    history_count: 3,
    clone_created: false,
  },
  {
    id: 'joe-sess-rls-2',
    user: 'dev@postgres.ai',
    name: 'rls-policy-check',
    clone_id: 'agent-cursor-91bc',
    branch: 'feature/rls',
    created_at: ago(22),
    last_active_at: ago(9),
    history_count: 1,
    clone_created: true,
  },
]

export const joeSessions = (): JoeSession[] => [...demoSessions]

export const createJoeSession = (name?: string, cloneId?: string, branch?: string): JoeSession => {
  const session: JoeSession = {
    id: `joe-sess-${Date.now().toString(36)}`,
    user: 'dev@postgres.ai',
    name: name?.trim() || `session-${demoSessions.length + 1}`,
    clone_id: cloneId || DEMO_CLONES[0].id,
    branch: branch || 'main',
    created_at: new Date().toISOString(),
    last_active_at: new Date().toISOString(),
    history_count: 0,
    clone_created: !cloneId,
  }
  demoSessions = [session, ...demoSessions]
  return session
}

export const updateJoeSession = (id: string, patch: { name?: string; branch?: string; clone_id?: string }): JoeSession => {
  const found = demoSessions.find((s) => s.id === id) ?? demoSessions[0]
  const updated: JoeSession = {
    ...found,
    ...(patch.name !== undefined ? { name: patch.name } : {}),
    ...(patch.branch !== undefined ? { branch: patch.branch } : {}),
    ...(patch.clone_id !== undefined ? { clone_id: patch.clone_id } : {}),
    last_active_at: new Date().toISOString(),
  }
  demoSessions = demoSessions.map((s) => (s.id === id ? updated : s))
  return updated
}

export const deleteJoeSession = (id: string) => {
  demoSessions = demoSessions.filter((s) => s.id !== id)
}

type Pass = 'cold' | 'warm'

const io = (pass: Pass, blocks: number) =>
  pass === 'cold'
    ? {
        'Shared Hit Blocks': Math.round(blocks * 0.08),
        'Shared Read Blocks': Math.round(blocks * 0.92),
        'Shared Dirtied Blocks': Math.round(blocks * 0.004),
      }
    : { 'Shared Hit Blocks': blocks, 'Shared Read Blocks': 0 }

const demoPlan = (pass: Pass): RawExplain => {
  const slow = pass === 'cold' ? 1 : 0.18
  const ordersScan: RawPlanNode = {
    'Node Type': 'Seq Scan',
    'Relation Name': 'orders',
    'Actual Total Time': 412.6 * slow,
    'Actual Loops': 1,
    'Actual Rows': 182_340,
    'Plan Rows': 9_120,
    Filter: "(status = 'pending'::text)",
    ...io(pass, 52_118),
  }
  const usersIndex: RawPlanNode = {
    'Node Type': 'Index Scan',
    'Relation Name': 'users',
    'Index Name': 'users_pkey',
    'Actual Total Time': 0.011 * slow,
    'Actual Loops': 4_210,
    'Actual Rows': 1,
    'Plan Rows': 1,
    'Index Cond': '(id = orders.user_id)',
    ...io(pass, 12_640),
  }
  const hash: RawPlanNode = {
    'Node Type': 'Hash',
    'Actual Total Time': 96.4 * slow,
    'Actual Loops': 1,
    'Actual Rows': 4_210,
    'Temp Written Blocks': 1_904,
    ...io(pass, 12_640),
    Plans: [usersIndex],
  }
  const join: RawPlanNode = {
    'Node Type': 'Hash Join',
    'Join Type': 'Inner',
    'Actual Total Time': 548.2 * slow,
    'Actual Loops': 1,
    'Actual Rows': 182_340,
    'Plan Rows': 9_400,
    'Hash Cond': '(orders.user_id = users.id)',
    'Temp Read Blocks': 1_904,
    'Temp Written Blocks': 1_904,
    ...io(pass, 64_758),
    Plans: [ordersScan, hash],
  }
  const sort: RawPlanNode = {
    'Node Type': 'Sort',
    'Actual Total Time': 601.9 * slow,
    'Actual Loops': 1,
    'Actual Rows': 50,
    'Plan Rows': 9_400,
    ...io(pass, 64_758),
    Plans: [join],
  }
  sort['Temp Read Blocks'] = (join['Temp Read Blocks'] ?? 0) + 912
  sort['Temp Written Blocks'] = (join['Temp Written Blocks'] ?? 0) + 912
  return {
    'Planning Time': 0.412,
    'Execution Time': 602.3 * slow,
    Plan: {
      'Node Type': 'Limit',
      'Actual Total Time': 602.0 * slow,
      'Actual Loops': 1,
      'Actual Rows': 50,
      'Plan Rows': 50,
      'Temp Read Blocks': sort['Temp Read Blocks'],
      'Temp Written Blocks': sort['Temp Written Blocks'],
      ...io(pass, 64_758),
      Plans: [sort],
    },
  }
}

export const explain = (passes: PassMode): ExplainResponse => {
  const names: Pass[] = passes === 'both' ? ['cold', 'warm'] : [passes]
  return { passes: names.map((name) => ({ name, plan: [demoPlan(name)] })) }
}

export const joePlan = (cloneId: string, query: string): JoePlanResponse => ({
  clone_id: cloneId,
  query,
  plan_json: [demoPlan('warm')],
  plan_text: `Limit  (cost=1240.15..1240.28 rows=50 width=64)\n  ->  Sort  (cost=1240.15..1263.65 rows=9400 width=64)\n        ->  Hash Join  (cost=214.00..928.50 rows=9400 width=64)\n              ->  Seq Scan on orders  (cost=0.00..612.00 rows=9120 width=40)`,
  executed_at: new Date().toISOString(),
})

export const joeExec = (cloneId: string, query: string): JoeExecResponse => ({
  clone_id: cloneId,
  query,
  status: 'OK',
  command_tag: query.trim().toLowerCase().startsWith('create index') ? 'CREATE INDEX' : 'DO',
  duration_ms: 42.7,
  rows_affected: 0,
  executed_at: new Date().toISOString(),
})

export const joeReset = (cloneId: string): JoeResetResponse => ({
  clone_id: cloneId,
  status: 'reset',
  latest: true,
  executed_at: new Date().toISOString(),
})

export const joeHistory = (cloneId?: string): JoeHistoryResponse => {
  const entries = [
    {
      id: 'h-1',
      session_id: 'joe-sess-main-1',
      clone_id: cloneId || DEMO_CLONES[0].id,
      command: 'explain',
      query: "select o.id, o.total, u.email from orders o join users u on u.id = o.user_id where o.status = 'pending' order by o.created_at desc limit 50;",
      duration_ms: 602.3,
      passes: 2,
      executed_at: ago(4),
    },
    {
      id: 'h-2',
      session_id: 'joe-sess-main-1',
      clone_id: cloneId || DEMO_CLONES[0].id,
      command: 'exec',
      query: 'create index concurrently idx_orders_pending_created on orders (created_at desc) where status = \'pending\';',
      status: 'OK',
      duration_ms: 148.2,
      rows_affected: 0,
      executed_at: ago(7),
    },
    {
      id: 'h-3',
      session_id: 'joe-sess-main-1',
      clone_id: cloneId || DEMO_CLONES[0].id,
      command: 'plan',
      query: "select count(*) from orders where status = 'pending';",
      duration_ms: 1.4,
      executed_at: ago(12),
    },
  ]
  return { entries, total: entries.length }
}

// ── Verdicts & Diff ───────────────────────────────────────────────────────────

export const verify = (sql: string): VerifyResult => staticVerify(sql)

export const diff = (): DiffResponse => ({
  hasSchemaChanges: true,
  hasBreakingPostgREST: true,
  schemaDiff: {
    schemas: [],
    tables: [
      { schema: 'public', name: 'orders', change: 'modified', columns: [{ name: 'note', change: 'added' }] },
      { schema: 'public', name: 'users', change: 'modified', columns: [{ name: 'legacy_flags', change: 'dropped' }] },
    ],
    views: [],
    functions: [],
    enums: [],
  },
  migrationSQL: 'ALTER TABLE public.orders ADD COLUMN note text;\nALTER TABLE public.users DROP COLUMN legacy_flags;',
  postgrestWarnings: [
    {
      severity: 'breaking',
      code: 'column_dropped',
      object: 'public.users.legacy_flags',
      message: 'column removed from exposed table',
    },
  ],
  dataDeltas: [
    {
      schema: 'public',
      table: 'orders',
      sourceRows: 182340,
      targetRows: 182390,
      rowDelta: 50,
      sourceBytes: 24_500_000,
      targetBytes: 24_512_000,
      byteDelta: 12_000,
      exact: true,
    },
  ],
  changes: [
    { kind: 'added', object: 'orders.note', detail: 'new nullable text column', breaking: false },
    { kind: 'removed', object: 'users.legacy_flags', detail: 'column removed from schema', breaking: true },
  ],
  sql: 'ALTER TABLE public.orders ADD COLUMN note text;\nALTER TABLE public.users DROP COLUMN legacy_flags;',
})

// ── CDC & Masking ─────────────────────────────────────────────────────────────

let demoCdcState: CDCStatus = {
  running: true,
  slot_name: 'dblab_cdc_slot',
  publication: 'dblab_pub',
  state: 'streaming',
  restart_lsn: '0/18A42C10',
  applied_lsn: '0/18A49E00',
  slot_lost: false,
  lag_bytes: 4_194_304,
  max_slot_wal_keep_bytes: 1_073_741_824,
  lag_percent: 0.39,
  paused: false,
  alerts: [],
  samples_recorded: 142,
  last_sample_at: ago(1),
  initial_copy_completed: true,
  initial_rows_applied: 1_284_900,
  events_applied: 48_912,
  ddl_events_seen: 2,
  last_event_at: ago(1),
  ddl_capture_mode: 'event_trigger',
  last_ddl_at: ago(14),
  pending_resync_tables: [],
  held_promotion: true,
  hold_reasons: [
    'unreviewed column public.users.tax_id added by DDL (fail_closed policy)',
    'unreviewed column public.billing_contacts.mobile_phone added by DDL (fail_closed policy)',
  ],
  provenance: {
    masking_policy_sha: '9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08',
    git_sha: 'a3f19bc',
    config_version: '1',
    new_column_policy: 'fail_closed',
    validated_at: ago(60),
  },
}

export const cdcStatus = (): CDCStatus => ({ ...demoCdcState })

export const cdcCheck = (): CDCPreflightReport => ({
  ok: true,
  checks: [
    { name: 'wal_level', status: 'pass', detail: 'wal_level = logical' },
    { name: 'max_replication_slots', status: 'pass', detail: '4 of 10 slots available' },
    { name: 'replica_identity', status: 'pass', detail: 'All published tables have primary keys' },
    { name: 'masking_config', status: 'pass', detail: 'Masking YAML valid (3 rules, fail_closed)' },
  ],
  warnings: [],
  errors: [],
})

export const cdcStart = (): CDCStatus => {
  demoCdcState = { ...demoCdcState, running: true, state: 'streaming' }
  return cdcStatus()
}

export const cdcStop = (): CDCStatus => {
  demoCdcState = { ...demoCdcState, running: false, state: 'stopped' }
  return cdcStatus()
}

export const cdcApproveColumn = (table: string, column: string): CDCStatus => {
  const token = `${table}.${column}`.toLowerCase()
  const remaining = (demoCdcState.hold_reasons ?? []).filter((r) => !r.toLowerCase().includes(token))
  demoCdcState = {
    ...demoCdcState,
    hold_reasons: remaining,
    held_promotion: remaining.length > 0,
  }
  return cdcStatus()
}

export const maskingValidate = (): MaskingValidateResponse => ({
  valid: true,
  masking_policy_sha: '9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08',
  rules_applied: 3,
  warnings: [],
  errors: [],
})

export const maskingDiscover = (): MaskingDiscoverResponse => ({
  findings: [
    {
      table: 'public.users',
      column: 'email',
      category: 'email',
      confidence: 'high',
      recommended_transform: 'format_preserving_email',
      covered: true,
    },
    {
      table: 'public.users',
      column: 'phone',
      category: 'phone',
      confidence: 'high',
      recommended_transform: 'format_preserving_phone',
      covered: true,
    },
    {
      table: 'public.users',
      column: 'ssn',
      category: 'government_id',
      confidence: 'high',
      recommended_transform: 'redact',
      covered: true,
    },
  ],
})

export const maskingSubsetPlan = (): MaskingSubsetPlanResponse => ({
  mode: 'time_window',
  tables: [
    { table: 'public.orders', action: 'filter', predicate: "created_at >= now() - interval '30 days'" },
    { table: 'public.users', action: 'fk_closure', via: 'orders_user_id_fkey' },
  ],
  warnings: [],
})

// ── ZFS Pull / Push & Remotes ─────────────────────────────────────────────────

let demoRemotes: PullRemote[] = [
  { name: 'prod-masked', url: 'https://dblab-cloud.internal:2345', token_env: 'DBLAB_REMOTE_TOKEN', added_at: ago(300) },
  { name: 'staging-eu', url: 'https://dblab-eu.internal:2345', token_env: 'DBLAB_EU_TOKEN', added_at: ago(120) },
]

export const pullRemotes = (): PullRemote[] => [...demoRemotes]

export const addPullRemote = (remote: PullRemote): PullRemote => {
  const entry = { ...remote, added_at: new Date().toISOString() }
  demoRemotes = [...demoRemotes.filter((r) => r.name !== remote.name), entry]
  return entry
}

export const deletePullRemote = (name: string) => {
  demoRemotes = demoRemotes.filter((r) => r.name !== name)
}

export const pullManifest = (branch: string): SnapshotManifest => ({
  guid: '12849203847192837412',
  snapshot_name: `dblab_pool/branch/${branch}/r0@20261208220000`,
  branch,
  data_state_at: ago(15),
  arch: 'arm64',
  pg_major: 18,
  pg_minor: 2,
  glibc_version: '2.39',
  collation_version: '2.39',
  zfs_features: ['lz4_compress', 'extensible_dataset', 'block_cloning'],
  masking_policy_sha: '9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08',
  masked_only: true,
  has_brt_subclones: false,
  available_snapshots: [
    { guid: '12849203847192837412', snapshot_name: `dblab_pool/branch/${branch}/r0@20261208220000`, data_state_at: ago(15) },
    { guid: '12849203847192831100', snapshot_name: `dblab_pool/branch/${branch}/r0@20261208180000`, data_state_at: ago(255) },
  ],
})

export const pullSync = (remote: string, branch: string, dryRun = false): PullSyncResult => ({
  remote,
  branch,
  mode: 'incremental',
  base_guid: '12849203847192831100',
  target_guid: '12849203847192837412',
  local_snapshot: `dblab_pool/branch/${branch}/r0@20261208220000`,
  bytes_transferred: dryRun ? 0 : 18_432_000,
  resumed: false,
  properties_applied: 4,
  duration_ms: dryRun ? 45 : 812,
  plan: {
    mode: 'incremental',
    base_snapshot: `dblab_pool/branch/${branch}/r0@20261208180000`,
    target_snapshot: `dblab_pool/branch/${branch}/r0@20261208220000`,
    compatibility: { compatible: true, issues: [] },
  },
})

export const pullPush = (remote: string, branch: string, dryRun = false): PushResult => ({
  remote,
  branch,
  mode: 'incremental',
  base_guid: '12849203847192831100',
  target_guid: '12849203847192837412',
  local_snapshot: `dblab_pool/branch/${branch}/r0@20261208220000`,
  remote_snapshot: `dblab_pool/branch/${branch}/r0@20261208220000`,
  bytes_transferred: dryRun ? 0 : 9_216_000,
  duration_ms: dryRun ? 38 : 640,
  dry_run: dryRun,
  compatible: true,
  compatibility: { compatible: true, issues: [] },
})

export const abortReceive = (targetDataset = 'dblab_pool/received'): AbortReceiveResult => ({
  aborted: true,
  target_dataset: targetDataset,
})

// ── Supabase & Governance ─────────────────────────────────────────────────────

export const supabaseState = (profile: ProfileId = 'api'): SupabaseState => ({
  budgetMiB: 1024,
  profile,
  state: 'running',
  urls: {
    api: 'http://localhost:8000',
    rest: 'http://localhost:8000/rest/v1',
    auth: 'http://localhost:8000/auth/v1',
    mailpitUi: 'http://localhost:8025',
  },
  sinks: [
    { name: 'pg_net', blocked: true, captured: 14, lastTarget: 'https://hooks.slack.com/services/…' },
    { name: 'database webhooks', blocked: true, captured: 3, lastTarget: 'https://api.stripe.com/v1/…' },
    { name: 'smtp', blocked: true, captured: 2, lastTarget: 'mailpit:1025' },
  ],
})

export const jwt = (req: ImpersonationRequest) => ({
  token: unsignedJwt(buildClaims(req)),
  role: req.role,
  rlsSessionSql: `SET LOCAL role = '${req.role}';\nSELECT set_config('request.jwt.claims', '${JSON.stringify(buildClaims(req))}', true);`,
})

export const mail = (): MailMessage[] => [
  {
    id: 'm1',
    to: 'alice@example.com',
    subject: 'Your sign-in code',
    receivedAt: ago(2),
    text: 'Enter this code to sign in: 482913. It expires in 5 minutes.',
  },
  {
    id: 'm2',
    to: 'bob@example.com',
    subject: 'Confirm your sign up',
    receivedAt: ago(9),
    text: 'Follow this link to confirm: http://localhost:54321/auth/v1/verify?token=pkce_8f1c2e&type=signup',
  },
]

let demoPolicy: QuotaPolicy = {
  maxClonesPerUser: 5,
  maxClonesPerAgent: 3,
  maxStorageBytesPerUser: 10_737_418_240,
  defaultIdleTTLMinutes: 120,
  requireMaskedForAgents: true,
  requireMaskedForPull: true,
  require_network_isolation_for_pii: true,
  allowedMaskingShas: ['9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08'],
}

export const governancePolicy = (): QuotaPolicy => ({ ...demoPolicy })

export const updateGovernancePolicy = (policy: QuotaPolicy): QuotaPolicy => {
  demoPolicy = { ...policy }
  return governancePolicy()
}

export const provenance = (id: string): ProvenanceResponse => ({
  kind: id.includes('@') ? 'snapshot' : 'clone',
  id,
  stamped: true,
  provenance: {
    sourceDataStateAt: ago(25),
    lagSeconds: 1500,
    maskingPolicySha: '9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08',
    masked: true,
    pgVersion: '18.2',
    glibcVersion: '2.39',
    collationVersion: '2.39',
    parentBranch: 'main',
    snapshotId: 'dblab_pool/branch/main/r0@20261208210000',
    createdAt: ago(25),
  },
})

export const evaluateGovernance = (): GovernanceDecision => ({
  allowed: true,
  exit_code: 0,
  reason: 'Snapshot is stamped masked and matches allowedMaskingShas',
})
