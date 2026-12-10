import {
  Checkpoint,
  CloneEndpoint,
  normalizeCheckpoint,
  normalizeRewindResult,
  RawCheckpoint,
  RawRewindResponse,
  RewindResult,
} from './lib/checkpoints'
import { RawExplain } from './lib/plan'
import {
  ImpersonationRequest,
  MailMessage,
  normalizeMailMessage,
  ProfileId,
  RawMailMessage,
  SinkStatus,
} from './lib/supabase'
import {
  ApiDiffChange,
  DEFAULT_MAX_ACCESS_EXCLUSIVE_MS,
  normalizeVerdict,
  RawVerifyResult,
  VerifyResult,
} from './lib/verdict'
import * as demo from './demo'
import { getDefaultV5Transport, V5ApiTransport, V5HttpMethod } from './transport'
import type {
  AbortReceiveResult,
  AuthImpersonateResponse,
  BranchMap,
  BranchView,
  CallOptions,
  Capability,
  CapabilityKey,
  CapabilityMap,
  CDCApproveColumnOptions,
  CDCPreflightReport,
  CDCStartRequest,
  CDCStatus,
  CDCStopRequest,
  CreateJoeSessionRequest,
  CreateSubclonesRequest,
  CreateSubclonesResponse,
  DiffChangeKind,
  DiffRequest,
  DiffResponse,
  ExplainPass,
  ExplainPassSummary,
  ExplainRequest,
  ExplainResponse,
  GovernanceDecision,
  GovernanceEvaluateRequest,
  JoeExecRequest,
  JoeExecResponse,
  JoeHistoryResponse,
  JoePlanRequest,
  JoePlanResponse,
  JoeResetRequest,
  JoeResetResponse,
  JoeSession,
  MaskingDiscoverResponse,
  MaskingSubsetPlanResponse,
  MaskingValidateResponse,
  PassMode,
  PostgRESTWarningDto,
  ProvenanceResponse,
  PullRemote,
  PullSyncRequest,
  PullSyncResult,
  PushRequest,
  PushResult,
  QuotaPolicy,
  Result,
  SchemaDiffDto,
  SnapshotManifest,
  StudioStatus,
  SubcloneInfo,
  SupabaseServiceState,
  SupabaseState,
  SupabaseUrls,
  TableDataDeltaDto,
  UpdateJoeSessionRequest,
  UpdateSupabaseStackOptions,
} from './types'

export * from './types'

const NOT_DEPLOYED = [405, 501]

const STATUS_TEXT: Record<number, string> = {
  400: 'Bad Request',
  401: 'Unauthorized',
  403: 'Forbidden',
  404: 'Not Found',
  405: 'Method Not Allowed',
  409: 'Conflict',
  500: 'Internal Server Error',
  501: 'Not Implemented',
  502: 'Bad Gateway',
  503: 'Service Unavailable',
  504: 'Gateway Timeout',
}

export const isNotDeployed = (response: Pick<Response, 'status' | 'statusText'>) =>
  NOT_DEPLOYED.includes(response.status)

const isNetworkErrorResponse = (response: Pick<Response, 'status' | 'statusText'>) =>
  response.status === 500 && response.statusText === 'Unknown error'

const errorMessage = async (response: Response) => {
  const body = await response.json().catch(() => null)
  if (body) {
    if (body.error && typeof body.error === 'object' && (body.error.message || body.error.detail)) {
      return String(body.error.message || body.error.detail)
    }
    if (body.message || body.details || body.detail || body.reason) {
      return String(body.message || body.details || body.detail || body.reason)
    }
    if (typeof body.summary === 'string' && body.summary) return body.summary
  }
  if (isNetworkErrorResponse(response)) return 'Network error: unable to reach DBLab engine'
  const text = response.statusText || STATUS_TEXT[response.status] || ''
  return `${response.status} ${text}`.trim()
}

const parseResponseJson = async <T>(response: Response): Promise<T> => {
  if (response.status === 204) return undefined as unknown as T
  if (typeof response.text === 'function') {
    const text = await response.text()
    if (!text.trim()) return undefined as unknown as T
    return JSON.parse(text) as T
  }
  return (await response.json()) as T
}

const initToMethodAndBody = (init?: RequestInit): { method: V5HttpMethod; body?: unknown } => {
  const rawMethod = (init?.method ?? 'GET').toUpperCase()
  const method: V5HttpMethod =
    rawMethod === 'POST' || rawMethod === 'PATCH' || rawMethod === 'PUT' || rawMethod === 'DELETE' ? rawMethod : 'GET'
  if (init?.body === undefined || init.body === null) return { method }
  return { method, body: init.body }
}

type StatusDto = {
  engine?: { version?: string }
  pools?: { name?: string; fileSystem?: { mode?: string }; mode?: string }[]
  cloning?: { clones?: CloneEndpoint[] }
  cloneUpgrade?: { targetVersion?: number }
  capabilities?: CapabilityMap
}

type V5FeatureDto = {
  id?: string
  status?: string
  endpoints?: { method?: string; path?: string; available?: boolean }[]
}

type V5RuntimeDto = {
  postgres?: {
    major?: number
    supportedMajors?: number[]
    cloneUpgradeTarget?: number
  }
  pools?: { name?: string; mode?: string; status?: string }[]
}

type V5CapabilitiesDataDto = {
  apiVersion?: string
  basePath?: string
  runtime?: V5RuntimeDto
  features?: V5FeatureDto[]
}

type CapabilitiesPayload = CapabilityMap & {
  capabilities?: CapabilityMap
  ok?: boolean
  requestId?: string
  exitCode?: number
  data?: V5CapabilitiesDataDto
  runtime?: V5RuntimeDto
  features?: V5FeatureDto[]
}

const CAPABILITY_KEYS: CapabilityKey[] = [
  'pg19',
  'zfs',
  'joe',
  'supabase',
  'checkpoints',
  'migration-verdicts',
  'diff',
  'subclones',
  'pull',
  'masking',
  'cdc',
  'governance',
  'parity',
]

const V5_FEATURE_IDS = new Set<CapabilityKey>([
  'joe',
  'supabase',
  'checkpoints',
  'migration-verdicts',
  'diff',
  'subclones',
  'pull',
  'masking',
  'cdc',
  'governance',
  'parity',
])

const EXTRA_CAPABILITY_META: { key: CapabilityKey; label: string; detail: string }[] = [
  { key: 'checkpoints', label: 'Checkpoints', detail: 'Crash-consistent clone checkpoints and rewind' },
  { key: 'migration-verdicts', label: 'Verdicts', detail: 'Structured migration verification verdicts' },
  { key: 'diff', label: 'Diff', detail: 'Schema and data diff between clones or branches' },
  { key: 'subclones', label: 'Subclones', detail: 'PG18 logical database subclones' },
  { key: 'cdc', label: 'Logical CDC', detail: 'Continuous logical replication with PII masking' },
  { key: 'masking', label: 'Masking', detail: 'Declarative GitOps PII masking & subsetting' },
  { key: 'pull', label: 'Pull/Push', detail: 'Bidirectional ZFS snapshot sync' },
  { key: 'governance', label: 'Governance', detail: 'Quotas, masking policy, and provenance' },
]

const isFeatureEnabled = (status?: string) => status === 'available' || status === 'partial'

export const extractCapabilities = (raw: CapabilitiesPayload): CapabilityMap => {
  const map: CapabilityMap = {}
  const envelopeData = raw.data ?? (raw.features || raw.runtime ? raw : undefined)

  if (envelopeData?.runtime) {
    const { pools, postgres } = envelopeData.runtime
    if (Array.isArray(pools)) {
      map.zfs = pools.some((p) => p.mode === 'zfs')
    }
    if (postgres) {
      const supported = Array.isArray(postgres.supportedMajors) ? postgres.supportedMajors : []
      map.pg19 = supported.includes(19) || (postgres.major ?? 0) >= 19 || (postgres.cloneUpgradeTarget ?? 0) >= 19
    }
  }

  if (envelopeData && Array.isArray(envelopeData.features)) {
    envelopeData.features.forEach((f) => {
      if (f.id && V5_FEATURE_IDS.has(f.id as CapabilityKey)) {
        map[f.id as CapabilityKey] = isFeatureEnabled(f.status)
      }
    })
  }

  const source = raw.capabilities ?? raw
  CAPABILITY_KEYS.forEach((key) => {
    if (typeof source[key] === 'boolean' && map[key] === undefined) {
      map[key] = source[key]
    }
  })
  return map
}

export const capabilitiesFromStatus = (dto: StatusDto): Capability[] => {
  const declared = dto.capabilities ?? {}
  const zfs = dto.pools?.some((p) => (p.fileSystem?.mode ?? p.mode) === 'zfs') ?? false
  const pg19 = (dto.cloneUpgrade?.targetVersion ?? 0) >= 19
  const base: Capability[] = [
    { key: 'pg19', label: 'PG19', enabled: declared.pg19 ?? pg19, detail: 'Postgres 19 clones and upgrades' },
    { key: 'zfs', label: 'ZFS', enabled: declared.zfs ?? zfs, detail: 'Copy-on-write snapshots and rewind' },
    { key: 'joe', label: 'Embedded Joe', enabled: declared.joe ?? false, detail: 'EXPLAIN with buffers on clones' },
    { key: 'supabase', label: 'Supabase', enabled: declared.supabase ?? false, detail: 'Real-data Supabase branches' },
  ]
  EXTRA_CAPABILITY_META.forEach((meta) => {
    if (typeof declared[meta.key] === 'boolean') {
      base.push({ key: meta.key, label: meta.label, enabled: declared[meta.key] as boolean, detail: meta.detail })
    }
  })
  return base
}

type RawJoeSummary = {
  execution_time_ms?: number
  planning_time_ms?: number
  shared_hit_blocks?: number
  shared_read_blocks?: number
  executionTimeMs?: number
  planningTimeMs?: number
  sharedHitBlocks?: number
  sharedReadBlocks?: number
}

type RawJoePass = {
  name?: string
  label?: string
  pass?: number
  pass_number?: number
  plan?: RawExplain | RawExplain[] | string
  plan_json?: RawExplain | RawExplain[] | string
  plan_text?: string
  planText?: string
  summary?: RawJoeSummary
  execution_time_ms?: number
  planning_time_ms?: number
  shared_hit_blocks?: number
  shared_read_blocks?: number
}

type RawJoeExplainResponse = {
  passes?: RawJoePass[] | null
  plan?: RawExplain | RawExplain[] | string
  plan_json?: RawExplain | RawExplain[] | string
  plan_text?: string
  planText?: string
  summary?: RawJoeSummary
  execution_time_ms?: number
  planning_time_ms?: number
  fingerprint?: string
}

const passesToCount = (passes: PassMode): number => (passes === 'cold' ? 1 : 2)

const normalizeRawExplainPlan = (input: RawExplain | RawExplain[] | string | undefined): RawExplain[] => {
  if (!input) return []
  let parsed: unknown = input
  if (typeof input === 'string') {
    try {
      parsed = JSON.parse(input)
    } catch {
      return []
    }
  }
  if (Array.isArray(parsed)) return parsed as RawExplain[]
  if (parsed && typeof parsed === 'object' && 'Plan' in (parsed as Record<string, unknown>)) {
    return [parsed as RawExplain]
  }
  return []
}

const normalizePassName = (
  raw: RawJoePass,
  index: number,
  total: number,
  requested: PassMode,
): 'cold' | 'warm' => {
  const candidate = (raw.name ?? raw.label ?? '').toLowerCase()
  if (candidate === 'cold' || candidate === 'warm') return candidate
  if (total === 1 && requested === 'warm') return 'warm'
  const num = raw.pass ?? raw.pass_number ?? index + 1
  return num >= 2 ? 'warm' : 'cold'
}

const extractPassSummary = (raw: RawJoePass): ExplainPassSummary | undefined => {
  const s = raw.summary
  const executionTimeMs = s?.execution_time_ms ?? raw.execution_time_ms
  const planningTimeMs = s?.planning_time_ms ?? raw.planning_time_ms
  const sharedHitBlocks = s?.shared_hit_blocks ?? raw.shared_hit_blocks
  const sharedReadBlocks = s?.shared_read_blocks ?? raw.shared_read_blocks
  if (
    executionTimeMs === undefined &&
    planningTimeMs === undefined &&
    sharedHitBlocks === undefined &&
    sharedReadBlocks === undefined
  ) {
    return undefined
  }
  return { executionTimeMs, planningTimeMs, sharedHitBlocks, sharedReadBlocks }
}

const normalizeExplainResponse = (raw: RawJoeExplainResponse, requested: PassMode): ExplainResponse => {
  const rawPasses = Array.isArray(raw.passes) ? raw.passes : []
  let passes: ExplainPass[] = rawPasses.map((p, index) => ({
    name: normalizePassName(p, index, rawPasses.length, requested),
    passNumber: p.pass ?? p.pass_number ?? index + 1,
    plan: normalizeRawExplainPlan(p.plan_json ?? p.plan),
    planText: p.plan_text ?? p.planText,
    summary: extractPassSummary(p),
  }))

  if (passes.length === 0) {
    const topPlan = normalizeRawExplainPlan(raw.plan_json ?? raw.plan)
    if (topPlan.length > 0 || raw.plan_text || raw.planText) {
      passes = [
        {
          name: requested === 'warm' ? 'warm' : 'cold',
          passNumber: 1,
          plan: topPlan,
          planText: raw.plan_text ?? raw.planText,
          summary: {
            executionTimeMs: raw.summary?.execution_time_ms ?? raw.execution_time_ms,
            planningTimeMs: raw.summary?.planning_time_ms ?? raw.planning_time_ms,
            sharedHitBlocks: raw.summary?.shared_hit_blocks,
            sharedReadBlocks: raw.summary?.shared_read_blocks,
          },
        },
      ]
    }
  }

  return {
    passes,
    planText: raw.plan_text ?? raw.planText,
    executionTimeMs: raw.summary?.execution_time_ms ?? raw.execution_time_ms,
    planningTimeMs: raw.summary?.planning_time_ms ?? raw.planning_time_ms,
    fingerprint: raw.fingerprint,
  }
}

export type VerifyMigrationOptions = CallOptions & {
  maxAccessExclusiveMs?: number
  resetAfter?: boolean
}

type RawDiffResponse = {
  sourceCloneId?: string
  targetCloneId?: string
  sourceBranch?: string
  targetBranch?: string
  checkpointName?: string
  hasSchemaChanges?: boolean
  hasBreakingPostgREST?: boolean
  schemaDiff?: SchemaDiffDto | null
  migrationSQL?: string
  postgrestWarnings?: PostgRESTWarningDto[] | null
  dataDeltas?: TableDataDeltaDto[] | null
  changes?: ApiDiffChange[] | null
  sql?: string
}

const mapDiffChangeKind = (change: DiffChangeKind): ApiDiffChange['kind'] => {
  if (change === 'added') return 'added'
  if (change === 'dropped') return 'removed'
  return 'changed'
}

const normalizeDiffResponse = (raw: RawDiffResponse): DiffResponse => {
  const sd = raw.schemaDiff ?? {}
  const schemaDiff = {
    schemas: sd.schemas ?? [],
    tables: sd.tables ?? [],
    views: sd.views ?? [],
    functions: sd.functions ?? [],
    enums: sd.enums ?? [],
  }
  const postgrestWarnings = raw.postgrestWarnings ?? []
  const dataDeltas = raw.dataDeltas ?? []
  const migrationSQL = raw.migrationSQL ?? raw.sql ?? ''

  let changes: ApiDiffChange[] = Array.isArray(raw.changes) ? raw.changes : []
  if (changes.length === 0) {
    const derived: ApiDiffChange[] = []
    schemaDiff.tables.forEach((t) => {
      const fq = t.schema ? `${t.schema}.${t.name}` : t.name
      if (t.columns && t.columns.length > 0 && t.change === 'modified') {
        t.columns.forEach((col) => {
          derived.push({
            kind: mapDiffChangeKind(col.change),
            object: `${fq}.${col.name}`,
            detail: `column ${col.change}`,
            breaking: col.change === 'dropped',
          })
        })
      } else {
        derived.push({
          kind: mapDiffChangeKind(t.change),
          object: fq,
          detail: `table ${t.change}`,
          breaking: t.change === 'dropped',
        })
      }
    })
    schemaDiff.views.forEach((v) => {
      derived.push({
        kind: mapDiffChangeKind(v.change),
        object: v.schema ? `${v.schema}.${v.name}` : v.name,
        detail: `view ${v.change}`,
        breaking: v.change === 'dropped',
      })
    })
    schemaDiff.functions.forEach((fn) => {
      derived.push({
        kind: mapDiffChangeKind(fn.change),
        object: fn.schema ? `${fn.schema}.${fn.name}` : fn.name,
        detail: `function ${fn.change}`,
        breaking: fn.change === 'dropped',
      })
    })
    schemaDiff.enums.forEach((e) => {
      derived.push({
        kind: mapDiffChangeKind(e.change),
        object: e.schema ? `${e.schema}.${e.name}` : e.name,
        detail: `enum ${e.change}`,
        breaking: e.change === 'dropped',
      })
    })
    changes = derived
  }

  return {
    sourceCloneId: raw.sourceCloneId,
    targetCloneId: raw.targetCloneId,
    sourceBranch: raw.sourceBranch,
    targetBranch: raw.targetBranch,
    checkpointName: raw.checkpointName,
    hasSchemaChanges: raw.hasSchemaChanges,
    hasBreakingPostgREST: raw.hasBreakingPostgREST,
    schemaDiff,
    migrationSQL,
    postgrestWarnings,
    dataDeltas,
    changes,
    sql: migrationSQL || undefined,
  }
}

const buildDiffRequestBody = (req: DiffRequest): Record<string, unknown> => {
  const body: Record<string, unknown> = {}
  if (req.sourceCloneId) body.sourceCloneId = req.sourceCloneId
  else if (req.sourceBranch) body.sourceBranch = req.sourceBranch
  else if (req.from) body.sourceBranch = req.from

  if (req.targetCloneId) body.targetCloneId = req.targetCloneId
  else if (req.targetBranch) body.targetBranch = req.targetBranch
  else if (req.to) body.targetBranch = req.to

  if (req.checkpointName) body.checkpointName = req.checkpointName
  if (req.schemas) body.schemas = req.schemas
  if (req.includeData !== undefined) body.includeData = req.includeData
  body.includePostgREST = req.includePostgREST ?? true
  if (req.postgrestSchemas) body.postgrestSchemas = req.postgrestSchemas
  return body
}

type RawSupabaseState = {
  branchId?: string
  budgetMiB?: number
  budgetMb?: number
  perBranchMemoryMB?: number
  sharedMemoryMB?: number
  profile?: ProfileId
  state?: string
  status?: string
  urls?: SupabaseUrls
  services?: SupabaseServiceState[]
  safeSinksEnabled?: boolean
  sinksApplied?: boolean
  networkIsolated?: boolean
  internalNetwork?: string
  cloneEgressWarning?: string
  blockExternalWebhooks?: boolean
  blockExternalEmail?: boolean
  sinks?: SinkStatus[] | null
}

const normalizeSupabaseState = (raw: RawSupabaseState): SupabaseState => {
  const sinksActive = Boolean(raw.sinksApplied || raw.networkIsolated)
  const blockExternalWebhooks = raw.blockExternalWebhooks ?? sinksActive
  const blockExternalEmail = raw.blockExternalEmail ?? (Boolean(raw.urls?.mailpitUi) || sinksActive)

  const sinks: SinkStatus[] = Array.isArray(raw.sinks)
    ? raw.sinks
    : raw.sinksApplied !== undefined ||
        raw.networkIsolated !== undefined ||
        raw.blockExternalWebhooks !== undefined ||
        raw.blockExternalEmail !== undefined ||
        Boolean(raw.urls?.mailpitUi)
      ? [
          { name: 'pg_net', blocked: sinksActive, captured: 0 },
          { name: 'database webhooks', blocked: Boolean(blockExternalWebhooks), captured: 0 },
          { name: 'smtp', blocked: Boolean(blockExternalEmail), captured: 0, lastTarget: raw.urls?.mailpitUi },
        ]
      : []

  return {
    branchId: raw.branchId,
    budgetMiB: raw.budgetMiB ?? raw.budgetMb ?? raw.perBranchMemoryMB ?? 0,
    perBranchMemoryMB: raw.perBranchMemoryMB,
    sharedMemoryMB: raw.sharedMemoryMB,
    profile: raw.profile ?? 'api',
    state: raw.state ?? raw.status,
    urls: raw.urls,
    services: raw.services,
    safeSinksEnabled: raw.safeSinksEnabled,
    sinksApplied: raw.sinksApplied,
    networkIsolated: raw.networkIsolated,
    internalNetwork: raw.internalNetwork,
    cloneEgressWarning: raw.cloneEgressWarning,
    blockExternalWebhooks,
    blockExternalEmail,
    sinks,
  }
}

type RawInboxResponse = RawMailMessage[] | { messages?: RawMailMessage[] | null } | null

export const createV5Client = (resolveTransport: V5ApiTransport | (() => V5ApiTransport)) => {
  const getTransport = (): V5ApiTransport =>
    typeof resolveTransport === 'function' ? resolveTransport() : resolveTransport

  const safeRequest = async (method: V5HttpMethod, path: string, body?: unknown) => {
    try {
      return { response: await getTransport().request(method, path, body), error: null as string | null }
    } catch (err) {
      return {
        response: null,
        error: err instanceof Error ? err.message : 'Network error: unable to reach DBLab engine',
      }
    }
  }

  const call = async <T>(
    path: string,
    fallback: () => T,
    init?: RequestInit,
    options?: CallOptions,
  ): Promise<Result<T>> => {
    if (options?.demo) return { data: fallback(), source: 'demo', error: null }
    const { method, body } = initToMethodAndBody(init)
    const { response, error } = await safeRequest(method, path, body)
    if (!response) return { data: null, source: 'live', error: error ?? 'Network error: unable to reach DBLab engine' }
    if (response.ok) return { data: await parseResponseJson<T>(response), source: 'live', error: null }
    if (isNotDeployed(response)) return { data: fallback(), source: 'demo', error: null }
    return { data: null, source: 'live', error: await errorMessage(response) }
  }

  const mutate = async <T>(
    path: string,
    fallback: () => T,
    init?: RequestInit,
    options?: CallOptions,
  ): Promise<Result<T>> => {
    if (options?.demo) return { data: fallback(), source: 'demo', error: null }
    const { method, body } = initToMethodAndBody(init)
    const { response, error } = await safeRequest(method, path, body)
    if (!response) return { data: null, source: 'live', error: error ?? 'Network error: unable to reach DBLab engine' }
    if (response.ok) return { data: await parseResponseJson<T>(response), source: 'live', error: null }
    return { data: null, source: 'live', error: await errorMessage(response) }
  }

  const post = (body: unknown): RequestInit => ({ method: 'POST', body: JSON.stringify(body) })
  const patch = (body: unknown): RequestInit => ({ method: 'PATCH', body: JSON.stringify(body) })
  const put = (body: unknown): RequestInit => ({ method: 'PUT', body: JSON.stringify(body) })
  const del = (): RequestInit => ({ method: 'DELETE' })

  // ── Status & Capabilities ───────────────────────────────────────────────────

  const getCapabilities = async (options?: CallOptions): Promise<Result<CapabilityMap>> => {
    const result = await call<CapabilitiesPayload>(
      '/api/v5/capabilities',
      () => Object.fromEntries(demo.capabilities().map((c) => [c.key, c.enabled])) as CapabilityMap,
      undefined,
      options,
    )
    if (result.data === null) return result
    return { ...result, data: extractCapabilities(result.data) }
  }

  const getStudioStatus = async (options?: CallOptions): Promise<Result<StudioStatus>> => {
    const result = await call<StatusDto | StudioStatus>('/status', () => demo.status(), undefined, options)
    if (result.data === null) return result
    if (result.source === 'demo') return { ...result, data: result.data as StudioStatus }
    const dto = result.data as StatusDto
    const capsResult = await getCapabilities(options)
    const declaredCaps = capsResult.source === 'live' && capsResult.data ? capsResult.data : undefined
    const mergedDto: StatusDto = declaredCaps ? { ...dto, capabilities: { ...dto.capabilities, ...declaredCaps } } : dto
    const clones = dto.cloning?.clones ?? []
    return {
      ...result,
      data: {
        version: dto.engine?.version ?? null,
        clones,
        capabilities: capabilitiesFromStatus(mergedDto),
        pools: (dto.pools ?? []).flatMap(({ name }) => name ? [name] : []),
      },
    }
  }

  // ── Branches, Clones & PG18 Subclones ───────────────────────────────────────

  const listBranches = async (options?: CallOptions): Promise<Result<BranchMap>> => {
    const result = await call<BranchView[]>('/branches', () => demo.branches(), undefined, options)
    if (result.data === null) return result
    return { ...result, data: Object.fromEntries(result.data.map(({ name, snapshotID }) => [name, snapshotID])) }
  }

  const resetClone = async (cloneId: string, latest = true, options?: CallOptions): Promise<Result<unknown>> =>
    mutate<unknown>(`/clone/${encodeURIComponent(cloneId)}/reset`, () => ({ id: cloneId, reset: true }), post({ latest }), options)

  const toggleCloneProtection = async (
    cloneId: string,
    isProtected: boolean,
    options?: CallOptions,
  ): Promise<Result<unknown>> =>
    mutate<unknown>(
      `/clone/${encodeURIComponent(cloneId)}`,
      () => ({ id: cloneId, protected: isProtected }),
      patch({ protected: isProtected }),
      options,
    )

  const destroyClone = async (cloneId: string, options?: CallOptions): Promise<Result<{ deleted: boolean }>> => {
    const res = await mutate<unknown>(`/clone/${encodeURIComponent(cloneId)}`, () => ({ deleted: true }), del(), options)
    if (res.error !== null) return res as Result<{ deleted: boolean }>
    return { data: { deleted: true }, source: res.source, error: null }
  }

  const listSubclones = async (cloneId: string, options?: CallOptions): Promise<Result<SubcloneInfo[]>> => {
    const res = await call<SubcloneInfo[] | null>(
      `/clone/${encodeURIComponent(cloneId)}/subclones`,
      () => demo.subclones(cloneId),
      undefined,
      options,
    )
    if (res.error !== null) return res as Result<SubcloneInfo[]>
    return { ...res, data: Array.isArray(res.data) ? res.data : [] }
  }

  const createSubclones = async (
    cloneId: string,
    req: CreateSubclonesRequest,
    options?: CallOptions,
  ): Promise<Result<CreateSubclonesResponse>> =>
    mutate<CreateSubclonesResponse>(
      `/clone/${encodeURIComponent(cloneId)}/subclones`,
      () => ({ subclones: demo.createSubclones(cloneId, req.name, req.count ?? 1, req.templateDb || req.targetDb) }),
      post(req),
      options,
    )

  const resetSubclone = async (cloneId: string, dbName: string, options?: CallOptions): Promise<Result<SubcloneInfo>> =>
    mutate<SubcloneInfo>(
      `/clone/${encodeURIComponent(cloneId)}/subclones/${encodeURIComponent(dbName)}/reset`,
      () => demo.resetSubclone(cloneId, dbName),
      post({}),
      options,
    )

  const deleteSubclone = async (
    cloneId: string,
    dbName: string,
    options?: CallOptions,
  ): Promise<Result<{ deleted: boolean; name: string }>> => {
    const res = await mutate<unknown>(
      `/clone/${encodeURIComponent(cloneId)}/subclones/${encodeURIComponent(dbName)}`,
      () => {
        demo.deleteSubclone(cloneId, dbName)
        return { deleted: true, name: dbName }
      },
      del(),
      options,
    )
    if (res.error !== null) return res as Result<{ deleted: boolean; name: string }>
    return { data: { deleted: true, name: dbName }, source: res.source, error: null }
  }

  // ── Checkpoints ─────────────────────────────────────────────────────────────

  const listCheckpoints = async (cloneId: string, options?: CallOptions): Promise<Result<Checkpoint[]>> => {
    const result = await call<RawCheckpoint[] | null>(
      `/clone/${encodeURIComponent(cloneId)}/checkpoints`,
      () => demo.checkpoints(cloneId),
      undefined,
      options,
    )
    if (result.error !== null) return result
    const list = Array.isArray(result.data) ? result.data : []
    return { ...result, data: list.map((cp) => normalizeCheckpoint(cp, cloneId)) }
  }

  const createCheckpoint = async (
    cloneId: string,
    name: string,
    options?: CallOptions & { message?: string },
  ): Promise<Result<Checkpoint>> => {
    const body: { name: string; message?: string } = { name }
    if (options?.message) body.message = options.message
    const result = await mutate<RawCheckpoint>(
      `/clone/${encodeURIComponent(cloneId)}/checkpoint`,
      () => demo.createCheckpoint(cloneId, name),
      post(body),
      options,
    )
    if (result.data === null) return result
    return { ...result, data: normalizeCheckpoint(result.data, cloneId) }
  }

  const rewindCheckpoint = async (
    clone: CloneEndpoint,
    checkpointName: string,
    options?: CallOptions,
  ): Promise<Result<RewindResult>> => {
    const result = await mutate<RawRewindResponse>(
      `/clone/${encodeURIComponent(clone.id)}/checkpoint/${encodeURIComponent(checkpointName)}/rewind`,
      () => demo.rewind(clone, checkpointName),
      post({}),
      options,
    )
    if (result.data === null) return result
    return { ...result, data: normalizeRewindResult(result.data, clone, checkpointName) }
  }

  const deleteCheckpoint = async (
    cloneId: string,
    checkpointName: string,
    options?: CallOptions,
  ): Promise<Result<{ deleted: boolean; name: string }>> => {
    const result = await mutate<unknown>(
      `/clone/${encodeURIComponent(cloneId)}/checkpoint/${encodeURIComponent(checkpointName)}`,
      () => ({ deleted: true, name: checkpointName }),
      del(),
      options,
    )
    if (result.error !== null) return result as Result<{ deleted: boolean; name: string }>
    return { data: { deleted: true, name: checkpointName }, source: result.source, error: null }
  }

  // ── Embedded Joe ────────────────────────────────────────────────────────────

  const listJoeSessions = async (options?: CallOptions): Promise<Result<JoeSession[]>> => {
    const res = await call<JoeSession[] | null>('/joe/sessions', () => demo.joeSessions(), undefined, options)
    if (res.error !== null) return res as Result<JoeSession[]>
    return { ...res, data: Array.isArray(res.data) ? res.data : [] }
  }

  const createJoeSession = async (req: CreateJoeSessionRequest, options?: CallOptions): Promise<Result<JoeSession>> =>
    mutate<JoeSession>(
      '/joe/sessions',
      () => demo.createJoeSession(req.name, req.clone_id, req.branch),
      post(req),
      options,
    )

  const updateJoeSession = async (
    sessionId: string,
    req: UpdateJoeSessionRequest,
    options?: CallOptions,
  ): Promise<Result<JoeSession>> =>
    mutate<JoeSession>(
      `/joe/sessions/${encodeURIComponent(sessionId)}`,
      () => demo.updateJoeSession(sessionId, req),
      patch(req),
      options,
    )

  const deleteJoeSession = async (
    sessionId: string,
    options?: CallOptions,
  ): Promise<Result<{ deleted: boolean; id: string }>> => {
    const res = await mutate<unknown>(
      `/joe/sessions/${encodeURIComponent(sessionId)}`,
      () => {
        demo.deleteJoeSession(sessionId)
        return { deleted: true, id: sessionId }
      },
      del(),
      options,
    )
    if (res.error !== null) return res as Result<{ deleted: boolean; id: string }>
    return { data: { deleted: true, id: sessionId }, source: res.source, error: null }
  }

  const explainQuery = async (req: ExplainRequest, options?: CallOptions): Promise<Result<ExplainResponse>> => {
    const payload: Record<string, unknown> = {}
    if (req.sessionId) payload.session_id = req.sessionId
    if (req.cloneId) payload.clone_id = req.cloneId
    payload.query = req.sql
    payload.passes = passesToCount(req.passes)
    if (req.rlsClaims) payload.impersonate_jwt_claims = req.rlsClaims
    const result = await mutate<RawJoeExplainResponse>(
      '/joe/explain',
      () => demo.explain(req.passes),
      post(payload),
      options,
    )
    if (result.data === null) return result
    return { ...result, data: normalizeExplainResponse(result.data, req.passes) }
  }

  const planQuery = async (req: JoePlanRequest, options?: CallOptions): Promise<Result<JoePlanResponse>> => {
    const payload: Record<string, unknown> = { query: req.sql }
    if (req.sessionId) payload.session_id = req.sessionId
    if (req.cloneId) payload.clone_id = req.cloneId
    if (req.rlsClaims) payload.impersonate_jwt_claims = req.rlsClaims
    return mutate<JoePlanResponse>(
      '/joe/plan',
      () => demo.joePlan(req.cloneId ?? 'demo', req.sql),
      post(payload),
      options,
    )
  }

  const execQuery = async (req: JoeExecRequest, options?: CallOptions): Promise<Result<JoeExecResponse>> => {
    const payload: Record<string, unknown> = { query: req.sql }
    if (req.sessionId) payload.session_id = req.sessionId
    if (req.cloneId) payload.clone_id = req.cloneId
    return mutate<JoeExecResponse>(
      '/joe/exec',
      () => demo.joeExec(req.cloneId ?? 'demo', req.sql),
      post(payload),
      options,
    )
  }

  const resetJoe = async (req: JoeResetRequest, options?: CallOptions): Promise<Result<JoeResetResponse>> => {
    const payload: Record<string, unknown> = {}
    if (req.sessionId) payload.session_id = req.sessionId
    if (req.cloneId) payload.clone_id = req.cloneId
    if (req.snapshotId) payload.snapshot_id = req.snapshotId
    if (req.latest !== undefined) payload.latest = req.latest
    return mutate<JoeResetResponse>('/joe/reset', () => demo.joeReset(req.cloneId ?? 'demo'), post(payload), options)
  }

  const getJoeHistory = async (
    filter?: { sessionId?: string; cloneId?: string; command?: string; limit?: number },
    options?: CallOptions,
  ): Promise<Result<JoeHistoryResponse>> => {
    const params = new URLSearchParams()
    if (filter?.sessionId) params.set('session_id', filter.sessionId)
    if (filter?.cloneId) params.set('clone_id', filter.cloneId)
    if (filter?.command) params.set('command', filter.command)
    if (filter?.limit) params.set('limit', String(filter.limit))
    const qs = params.toString()
    return call<JoeHistoryResponse>(
      `/joe/history${qs ? `?${qs}` : ''}`,
      () => demo.joeHistory(filter?.cloneId),
      undefined,
      options,
    )
  }

  // ── Migration Verdicts & Diff ───────────────────────────────────────────────

  const verifyMigration = async (
    cloneId: string,
    sql: string,
    options?: VerifyMigrationOptions,
  ): Promise<Result<VerifyResult>> => {
    const maxAccessExclusiveMs = options?.maxAccessExclusiveMs ?? DEFAULT_MAX_ACCESS_EXCLUSIVE_MS
    const resetAfter = options?.resetAfter ?? true
    const result = await mutate<RawVerifyResult>(
      `/clone/${encodeURIComponent(cloneId)}/verify-migration`,
      () => demo.verify(sql),
      post({ sql, max_access_exclusive_ms: maxAccessExclusiveMs, reset_after: resetAfter }),
      options,
    )
    if (result.data === null) return result
    if (result.source === 'demo') return { ...result, data: result.data as VerifyResult }
    return { ...result, data: normalizeVerdict(result.data, maxAccessExclusiveMs) }
  }

  const analyzeMigration = async (sql: string, options?: VerifyMigrationOptions): Promise<Result<VerifyResult>> => {
    const maxAccessExclusiveMs = options?.maxAccessExclusiveMs ?? DEFAULT_MAX_ACCESS_EXCLUSIVE_MS
    const result = await mutate<RawVerifyResult>(
      '/verify-migration/analyze',
      () => demo.verify(sql),
      post({ sql, max_access_exclusive_ms: maxAccessExclusiveMs }),
      options,
    )
    if (result.data === null) return result
    if (result.source === 'demo') return { ...result, data: result.data as VerifyResult }
    return { ...result, data: normalizeVerdict(result.data, maxAccessExclusiveMs) }
  }

  const getDiff = async (req: DiffRequest, options?: CallOptions): Promise<Result<DiffResponse>> => {
    const result = await mutate<RawDiffResponse>(
      '/diff',
      () => demo.diff(),
      post(buildDiffRequestBody(req)),
      options,
    )
    if (result.data === null) return result
    return { ...result, data: normalizeDiffResponse(result.data) }
  }

  // ── Logical CDC & Unified PII Masking ───────────────────────────────────────

  const getCDCStatus = async (options?: CallOptions): Promise<Result<CDCStatus>> =>
    call<CDCStatus>('/cdc/status', () => demo.cdcStatus(), undefined, options)

  const checkCDC = async (req: CDCStartRequest, options?: CallOptions): Promise<Result<CDCPreflightReport>> =>
    mutate<CDCPreflightReport>('/cdc/check', () => demo.cdcCheck(), post(req), options)

  const startCDC = async (req: CDCStartRequest, options?: CallOptions): Promise<Result<CDCStatus>> =>
    mutate<CDCStatus>('/cdc/start', () => demo.cdcStart(), post(req), options)

  const stopCDC = async (req: CDCStopRequest = {}, options?: CallOptions): Promise<Result<CDCStatus>> =>
    mutate<CDCStatus>('/cdc/stop', () => demo.cdcStop(), post(req), options)

  const approveCDCColumn = async (
    table: string,
    column: string,
    options?: CDCApproveColumnOptions,
  ): Promise<Result<CDCStatus>> => {
    const payload: Record<string, unknown> = {
      table,
      column,
      resume: options?.resume ?? true,
    }
    if (options?.rule?.trim()) {
      payload.rule = options.rule.trim()
    } else if (options?.allowUnmasked) {
      payload.allow_unmasked = true
    }
    return mutate<CDCStatus>('/cdc/approve-column', () => demo.cdcApproveColumn(table, column), post(payload), options)
  }

  const validateMasking = async (
    configYaml: string,
    schema?: unknown,
    options?: CallOptions,
  ): Promise<Result<MaskingValidateResponse>> =>
    mutate<MaskingValidateResponse>(
      '/masking/validate',
      () => demo.maskingValidate(),
      post({ config_yaml: configYaml, ...(schema !== undefined ? { schema } : {}) }),
      options,
    )

  const discoverMaskingPII = async (
    schema: unknown,
    baseConfigYaml?: string,
    options?: CallOptions,
  ): Promise<Result<MaskingDiscoverResponse>> =>
    mutate<MaskingDiscoverResponse>(
      '/masking/discover',
      () => demo.maskingDiscover(),
      post({ schema, ...(baseConfigYaml?.trim() ? { base_config_yaml: baseConfigYaml } : {}) }),
      options,
    )

  const planMaskingSubset = async (
    configYaml: string,
    schema: unknown,
    options?: CallOptions,
  ): Promise<Result<MaskingSubsetPlanResponse>> =>
    mutate<MaskingSubsetPlanResponse>(
      '/masking/subset-plan',
      () => demo.maskingSubsetPlan(),
      post({ config_yaml: configYaml, schema }),
      options,
    )

  // ── ZFS Pull / Push & Remotes ───────────────────────────────────────────────

  const listPullRemotes = async (options?: CallOptions): Promise<Result<PullRemote[]>> => {
    const res = await call<PullRemote[] | null>('/pull/remotes', () => demo.pullRemotes(), undefined, options)
    if (res.error !== null) return res as Result<PullRemote[]>
    return { ...res, data: Array.isArray(res.data) ? res.data : [] }
  }

  const addPullRemote = async (remote: PullRemote, options?: CallOptions): Promise<Result<PullRemote>> =>
    mutate<PullRemote>('/pull/remotes', () => demo.addPullRemote(remote), post(remote), options)

  const deletePullRemote = async (
    name: string,
    options?: CallOptions,
  ): Promise<Result<{ deleted: boolean; name: string }>> => {
    const res = await mutate<unknown>(
      `/pull/remotes/${encodeURIComponent(name)}`,
      () => {
        demo.deletePullRemote(name)
        return { deleted: true, name }
      },
      del(),
      options,
    )
    if (res.error !== null) return res as Result<{ deleted: boolean; name: string }>
    return { data: { deleted: true, name }, source: res.source, error: null }
  }

  const getPullManifest = async (branch: string, options?: CallOptions): Promise<Result<SnapshotManifest>> =>
    call<SnapshotManifest>(
      `/pull/manifest/${encodeURIComponent(branch)}`,
      () => demo.pullManifest(branch),
      undefined,
      options,
    )

  const syncPull = async (req: PullSyncRequest, options?: CallOptions): Promise<Result<PullSyncResult>> =>
    mutate<PullSyncResult>('/pull/sync', () => demo.pullSync(req.remote, req.branch, req.dry_run), post(req), options)

  const pushPull = async (req: PushRequest, options?: CallOptions): Promise<Result<PushResult>> =>
    mutate<PushResult>('/pull/push', () => demo.pullPush(req.remote, req.branch, req.dry_run), post(req), options)

  const abortPullReceive = async (
    targetDataset?: string,
    options?: CallOptions,
  ): Promise<Result<AbortReceiveResult>> =>
    mutate<AbortReceiveResult>(
      '/pull/abort-receive',
      () => demo.abortReceive(targetDataset),
      post(targetDataset ? { target_dataset: targetDataset } : {}),
      options,
    )

  // ── Supabase Companion Stack ────────────────────────────────────────────────

  const getSupabaseState = async (branchId = 'main', options?: CallOptions): Promise<Result<SupabaseState>> => {
    if (options?.demo) return { data: normalizeSupabaseState(demo.supabaseState()), source: 'demo', error: null }
    const { response, error } = await safeRequest('GET', `/supabase/branch/${encodeURIComponent(branchId)}/stack`)
    if (!response) return { data: null, source: 'live', error: error ?? 'Network error: unable to reach DBLab engine' }
    if (response.status === 404) {
      return {
        data: { branchId, budgetMiB: 0, profile: 'api', state: 'stopped', sinks: [] },
        source: 'live',
        error: null,
      }
    }
    if (response.ok) {
      return {
        data: normalizeSupabaseState(await parseResponseJson<RawSupabaseState>(response)),
        source: 'live',
        error: null,
      }
    }
    if (isNotDeployed(response)) {
      return { data: normalizeSupabaseState(demo.supabaseState()), source: 'demo', error: null }
    }
    return { data: null, source: 'live', error: await errorMessage(response) }
  }

  const updateSupabaseStack = async (
    branchId: string,
    profile: ProfileId,
    options?: UpdateSupabaseStackOptions,
  ): Promise<Result<SupabaseState>> => {
    const body: Record<string, unknown> = { profile }
    if (options?.piiIsolated === true) {
      body.piiIsolated = true
      body.networkIsolation = 'pii_isolated'
    } else if (options?.piiIsolated === false) {
      body.piiIsolated = false
      body.networkIsolation = 'none'
    }
    if (options?.appContainerImage?.trim()) {
      body.appContainerImage = options.appContainerImage.trim()
      if (options.appContainerPort) body.appContainerPort = options.appContainerPort
      if (options.appContainerMemoryMB) body.appContainerMemoryMB = options.appContainerMemoryMB
    }
    const result = await mutate<RawSupabaseState>(
      `/supabase/branch/${encodeURIComponent(branchId)}/stack`,
      () => ({
        ...demo.supabaseState(profile),
        networkIsolated: Boolean(options?.piiIsolated),
        internalNetwork: options?.piiIsolated ? `dblab-pii-${branchId}` : undefined,
        urls: {
          ...demo.supabaseState(profile).urls,
          ...(options?.appContainerImage?.trim() ? { app: 'http://localhost:8080' } : {}),
        },
      }),
      post(body),
      options,
    )
    if (result.data === null) return result
    return { ...result, data: normalizeSupabaseState(result.data) }
  }

  const deleteSupabaseStack = async (
    branchId: string,
    options?: CallOptions,
  ): Promise<Result<{ branchId: string; state: string }>> =>
    mutate<{ branchId: string; state: string }>(
      `/supabase/branch/${encodeURIComponent(branchId)}/stack`,
      () => ({ branchId, state: 'stopped' }),
      del(),
      options,
    )

  const applySupabaseSinks = async (branchId: string, options?: CallOptions): Promise<Result<unknown>> =>
    mutate<unknown>(
      `/supabase/branch/${encodeURIComponent(branchId)}/sinks/apply`,
      () => ({ applied: true }),
      post({}),
      options,
    )

  const mintAuthJwt = (branchId: string, req: ImpersonationRequest, options?: CallOptions) =>
    mutate<AuthImpersonateResponse>(
      `/supabase/branch/${encodeURIComponent(branchId)}/auth-as`,
      () => demo.jwt(req),
      post(req),
      options,
    )

  const listMail = async (branchId = 'main', options?: CallOptions): Promise<Result<MailMessage[]>> => {
    if (options?.demo) return { data: demo.mail().map((m, i) => normalizeMailMessage(m, i)), source: 'demo', error: null }
    const { response, error } = await safeRequest('GET', `/supabase/branch/${encodeURIComponent(branchId)}/inbox`)
    if (!response) return { data: null, source: 'live', error: error ?? 'Network error: unable to reach DBLab engine' }
    if (response.status === 404) return { data: [], source: 'live', error: null }
    if (response.ok) {
      const data = await parseResponseJson<RawInboxResponse>(response)
      const rawList = Array.isArray(data) ? data : data && Array.isArray(data.messages) ? data.messages : []
      return { data: rawList.map((m, i) => normalizeMailMessage(m, i)), source: 'live', error: null }
    }
    if (isNotDeployed(response)) {
      return { data: demo.mail().map((m, i) => normalizeMailMessage(m, i)), source: 'demo', error: null }
    }
    return { data: null, source: 'live', error: await errorMessage(response) }
  }

  // ── Governance & Provenance ─────────────────────────────────────────────────

  const getGovernancePolicy = async (options?: CallOptions): Promise<Result<QuotaPolicy>> =>
    call<QuotaPolicy>('/governance/policy', () => demo.governancePolicy(), undefined, options)

  const updateGovernancePolicy = async (policy: QuotaPolicy, options?: CallOptions): Promise<Result<QuotaPolicy>> =>
    mutate<QuotaPolicy>('/governance/policy', () => demo.updateGovernancePolicy(policy), put(policy), options)

  const getProvenance = async (id: string, options?: CallOptions): Promise<Result<ProvenanceResponse>> =>
    call<ProvenanceResponse>(`/governance/provenance/${encodeURIComponent(id)}`, () => demo.provenance(id), undefined, options)

  const evaluateGovernance = async (
    req: GovernanceEvaluateRequest,
    options?: CallOptions,
  ): Promise<Result<GovernanceDecision>> =>
    mutate<GovernanceDecision>('/governance/evaluate', () => demo.evaluateGovernance(), post(req), options)

  return {
    call,
    mutate,
    getCapabilities,
    getStudioStatus,
    listBranches,
    resetClone,
    toggleCloneProtection,
    destroyClone,
    listSubclones,
    createSubclones,
    resetSubclone,
    deleteSubclone,
    listCheckpoints,
    createCheckpoint,
    rewindCheckpoint,
    rewindClone: rewindCheckpoint,
    deleteCheckpoint,
    listJoeSessions,
    createJoeSession,
    updateJoeSession,
    deleteJoeSession,
    explainQuery,
    planQuery,
    execQuery,
    resetJoe,
    getJoeHistory,
    verifyMigration,
    analyzeMigration,
    getDiff,
    getCDCStatus,
    checkCDC,
    startCDC,
    stopCDC,
    approveCDCColumn,
    validateMasking,
    discoverMaskingPII,
    planMaskingSubset,
    listPullRemotes,
    addPullRemote,
    deletePullRemote,
    getPullManifest,
    syncPull,
    pushPull,
    abortPullReceive,
    getSupabaseState,
    updateSupabaseStack,
    deleteSupabaseStack,
    applySupabaseSinks,
    mintAuthJwt,
    listMail,
    getGovernancePolicy,
    updateGovernancePolicy,
    getProvenance,
    evaluateGovernance,
  }
}

export type V5Client = ReturnType<typeof createV5Client>

// Default client delegates dynamically to whichever V5ApiTransport is registered.
const defaultClient = createV5Client(() => getDefaultV5Transport())

export const {
  call,
  mutate,
  getCapabilities,
  getStudioStatus,
  listBranches,
  resetClone,
  toggleCloneProtection,
  destroyClone,
  listSubclones,
  createSubclones,
  resetSubclone,
  deleteSubclone,
  listCheckpoints,
  createCheckpoint,
  rewindCheckpoint,
  rewindClone,
  deleteCheckpoint,
  listJoeSessions,
  createJoeSession,
  updateJoeSession,
  deleteJoeSession,
  explainQuery,
  planQuery,
  execQuery,
  resetJoe,
  getJoeHistory,
  verifyMigration,
  analyzeMigration,
  getDiff,
  getCDCStatus,
  checkCDC,
  startCDC,
  stopCDC,
  approveCDCColumn,
  validateMasking,
  discoverMaskingPII,
  planMaskingSubset,
  listPullRemotes,
  addPullRemote,
  deletePullRemote,
  getPullManifest,
  syncPull,
  pushPull,
  abortPullReceive,
  getSupabaseState,
  updateSupabaseStack,
  deleteSupabaseStack,
  applySupabaseSinks,
  mintAuthJwt,
  listMail,
  getGovernancePolicy,
  updateGovernancePolicy,
  getProvenance,
  evaluateGovernance,
} = defaultClient
