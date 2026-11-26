import { request } from 'helpers/request'

import { RawExplain } from 'App/Studio/lib/plan'
import {
  Checkpoint,
  CloneEndpoint,
  normalizeCheckpoint,
  normalizeRewindResult,
  RawCheckpoint,
  RawRewindResponse,
  RewindResult,
} from 'App/Studio/lib/checkpoints'
import {
  ApiDiffChange,
  DEFAULT_MAX_ACCESS_EXCLUSIVE_MS,
  normalizeVerdict,
  RawVerifyResult,
  VerifyResult,
} from 'App/Studio/lib/verdict'
import {
  ImpersonationRequest,
  MailMessage,
  normalizeMailMessage,
  ProfileId,
  RawMailMessage,
  SinkStatus,
} from 'App/Studio/lib/supabase'

import * as demo from './demo'

export type Source = 'live' | 'demo'

export type CallOptions = { demo?: boolean }

// Real engine errors and failed mutations never fall back to demo data: a made-up PASS verdict
// or fake sub-second rewind would be worse than surfacing the error.
export type Result<T> = { data: T; source: Source; error: null } | { data: null; source: 'live'; error: string }

// Only 405/501 indicate an endpoint is genuinely not implemented on an older engine.
// HTTP 404 is an ordinary resource state (e.g. no Supabase stack started yet, unknown clone)
// and must NEVER substitute fabricated demo fixtures when Demo Mode is off.
const NOT_DEPLOYED = [405, 501]

const STATUS_TEXT: Record<number, string> = {
  400: 'Bad Request',
  404: 'Not Found',
  405: 'Method Not Allowed',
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
    if (body.message || body.details || body.detail) return String(body.message || body.details || body.detail)
    if (typeof body.summary === 'string' && body.summary) return body.summary
  }
  if (isNetworkErrorResponse(response)) return 'Network error: unable to reach DBLab engine'
  const text = response.statusText || STATUS_TEXT[response.status] || ''
  return `${response.status} ${text}`.trim()
}

const safeRequest = async (path: string, init?: RequestInit) => {
  try {
    return { response: await request(path, init), error: null as string | null }
  } catch (err) {
    return { response: null, error: err instanceof Error ? err.message : 'Network error: unable to reach DBLab engine' }
  }
}

const parseResponseJson = async <T>(response: Response): Promise<T> => {
  if (response.status === 204) return undefined as unknown as T
  return (await response.json()) as T
}

// Read-only calls fall back to demo data only when Demo Mode is explicitly enabled or the engine
// answers 404/405/501 (not deployed). Real errors (500, 502-504, network failures) always surface.
export const call = async <T>(path: string, fallback: () => T, init?: RequestInit, options?: CallOptions): Promise<Result<T>> => {
  if (options?.demo) return { data: fallback(), source: 'demo', error: null }
  const { response, error } = await safeRequest(path, init)
  if (!response) return { data: null, source: 'live', error: error ?? 'Network error: unable to reach DBLab engine' }
  if (response.ok) return { data: await parseResponseJson<T>(response), source: 'live', error: null }
  if (isNotDeployed(response)) return { data: fallback(), source: 'demo', error: null }
  return { data: null, source: 'live', error: await errorMessage(response) }
}

// Mutating and execution calls NEVER fall back to fabricated demo data on any error (404, 500,
// 502-504, network error, etc.) unless the user explicitly opted into Demo Mode.
export const mutate = async <T>(path: string, fallback: () => T, init?: RequestInit, options?: CallOptions): Promise<Result<T>> => {
  if (options?.demo) return { data: fallback(), source: 'demo', error: null }
  const { response, error } = await safeRequest(path, init)
  if (!response) return { data: null, source: 'live', error: error ?? 'Network error: unable to reach DBLab engine' }
  if (response.ok) return { data: await parseResponseJson<T>(response), source: 'live', error: null }
  return { data: null, source: 'live', error: await errorMessage(response) }
}

const post = (body: unknown): RequestInit => ({ method: 'POST', body: JSON.stringify(body) })
const del = (): RequestInit => ({ method: 'DELETE' })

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

export type Capability = { key: CapabilityKey; label: string; enabled: boolean; detail?: string }

export type CapabilityMap = Partial<Record<CapabilityKey, boolean>>

export type StudioStatus = { version: string | null; clones: CloneEndpoint[]; capabilities: Capability[] }

type StatusDto = {
  engine?: { version?: string }
  pools?: { fileSystem?: { mode?: string }; mode?: string }[]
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
]

const V5_FEATURE_IDS = new Set<CapabilityKey>([
  'joe',
  'supabase',
  'checkpoints',
  'migration-verdicts',
  'diff',
  'subclones',
  'pull',
])

const EXTRA_CAPABILITY_META: { key: CapabilityKey; label: string; detail: string }[] = [
  { key: 'checkpoints', label: 'Checkpoints', detail: 'Crash-consistent clone checkpoints and rewind' },
  { key: 'migration-verdicts', label: 'Verdicts', detail: 'Structured migration verification verdicts' },
  { key: 'diff', label: 'Diff', detail: 'Schema and data diff between clones or branches' },
  { key: 'subclones', label: 'Subclones', detail: 'Logical database subclones' },
  { key: 'pull', label: 'Pull', detail: 'Bidirectional ZFS snapshot sync' },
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

export const getCapabilities = async (options?: CallOptions): Promise<Result<CapabilityMap>> => {
  const result = await call<CapabilitiesPayload>(
    '/api/v5/capabilities',
    () => Object.fromEntries(demo.capabilities().map((c) => [c.key, c.enabled])) as CapabilityMap,
    undefined,
    options,
  )
  if (result.data === null) return result
  return { ...result, data: extractCapabilities(result.data) }
}

export const getStudioStatus = async (options?: CallOptions): Promise<Result<StudioStatus>> => {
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
    data: { version: dto.engine?.version ?? null, clones, capabilities: capabilitiesFromStatus(mergedDto) },
  }
}

export const listCheckpoints = async (cloneId: string, options?: CallOptions): Promise<Result<Checkpoint[]>> => {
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

export const createCheckpoint = async (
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

export const rewindCheckpoint = async (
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

export const deleteCheckpoint = async (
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

export const rewindClone = rewindCheckpoint

export type PassMode = 'cold' | 'warm' | 'both'

export type ExplainRequest = { cloneId: string; sql: string; passes: PassMode; rlsClaims?: Record<string, unknown> }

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
  }
}

export const explainQuery = async (req: ExplainRequest, options?: CallOptions): Promise<Result<ExplainResponse>> => {
  const payload: Record<string, unknown> = {
    clone_id: req.cloneId,
    query: req.sql,
    passes: passesToCount(req.passes),
  }
  if (req.rlsClaims) {
    payload.impersonate_jwt_claims = req.rlsClaims
  }
  const result = await mutate<RawJoeExplainResponse>(
    '/joe/explain',
    () => demo.explain(req.passes),
    post(payload),
    options,
  )
  if (result.data === null) return result
  return { ...result, data: normalizeExplainResponse(result.data, req.passes) }
}

export type VerifyMigrationOptions = CallOptions & {
  maxAccessExclusiveMs?: number
  resetAfter?: boolean
}

export const verifyMigration = async (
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

export const analyzeMigration = async (
  sql: string,
  options?: VerifyMigrationOptions,
): Promise<Result<VerifyResult>> => {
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
    postgrestWarnings.forEach((w) => {
      derived.push({
        kind: w.severity === 'breaking' ? 'removed' : 'changed',
        object: w.object,
        detail: w.message,
        breaking: w.severity === 'breaking',
      })
    })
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

export const getDiff = async (req: DiffRequest, options?: CallOptions): Promise<Result<DiffResponse>> => {
  const result = await mutate<RawDiffResponse>(
    '/diff',
    () => demo.diff(),
    post(buildDiffRequestBody(req)),
    options,
  )
  if (result.data === null) return result
  return { ...result, data: normalizeDiffResponse(result.data) }
}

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
  blockExternalWebhooks?: boolean
  blockExternalEmail?: boolean
  sinks: SinkStatus[]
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
  blockExternalWebhooks?: boolean
  blockExternalEmail?: boolean
  sinks?: SinkStatus[] | null
}

const normalizeSupabaseState = (raw: RawSupabaseState): SupabaseState => {
  // Only report database webhooks/pg_net as blocked when sinks were actually applied
  // or network isolation is enforced (never from safeSinksEnabled config alone).
  const sinksActive = Boolean(raw.sinksApplied || raw.networkIsolated)
  const blockExternalWebhooks = raw.blockExternalWebhooks ?? sinksActive
  const blockExternalEmail =
    raw.blockExternalEmail ?? (Boolean(raw.urls?.mailpitUi) || sinksActive)

  const sinks: SinkStatus[] = Array.isArray(raw.sinks)
    ? raw.sinks
    : raw.sinksApplied !== undefined ||
        raw.networkIsolated !== undefined ||
        raw.blockExternalWebhooks !== undefined ||
        raw.blockExternalEmail !== undefined ||
        Boolean(raw.urls?.mailpitUi)
      ? [
          {
            name: 'pg_net',
            blocked: sinksActive,
            captured: 0,
          },
          {
            name: 'database webhooks',
            blocked: Boolean(blockExternalWebhooks),
            captured: 0,
          },
          {
            name: 'smtp',
            blocked: Boolean(blockExternalEmail),
            captured: 0,
            lastTarget: raw.urls?.mailpitUi,
          },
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
    blockExternalWebhooks,
    blockExternalEmail,
    sinks,
  }
}

export const getSupabaseState = async (branchId = 'main', options?: CallOptions): Promise<Result<SupabaseState>> => {
  if (options?.demo) return { data: normalizeSupabaseState(demo.supabaseState()), source: 'demo', error: null }
  const { response, error } = await safeRequest(`/supabase/branch/${encodeURIComponent(branchId)}/stack`)
  if (!response) return { data: null, source: 'live', error: error ?? 'Network error: unable to reach DBLab engine' }
  if (response.status === 404) {
    // 404 on a live engine means no Supabase stack is started for this clone yet — NOT demo data.
    return {
      data: {
        branchId,
        budgetMiB: 0,
        profile: 'api',
        state: 'stopped',
        sinks: [],
      },
      source: 'live',
      error: null,
    }
  }
  if (response.ok) {
    return { data: normalizeSupabaseState(await parseResponseJson<RawSupabaseState>(response)), source: 'live', error: null }
  }
  if (isNotDeployed(response)) return { data: normalizeSupabaseState(demo.supabaseState()), source: 'demo', error: null }
  return { data: null, source: 'live', error: await errorMessage(response) }
}

export type UpdateSupabaseStackOptions = CallOptions & {
  piiIsolated?: boolean
}

export const updateSupabaseStack = async (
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
  const result = await mutate<RawSupabaseState>(
    `/supabase/branch/${encodeURIComponent(branchId)}/stack`,
    () => ({
      ...demo.supabaseState(profile),
      networkIsolated: Boolean(options?.piiIsolated),
      internalNetwork: options?.piiIsolated ? `dblab-pii-${branchId}` : undefined,
    }),
    post(body),
    options,
  )
  if (result.data === null) return result
  return { ...result, data: normalizeSupabaseState(result.data) }
}

export const deleteSupabaseStack = async (
  branchId: string,
  options?: CallOptions,
): Promise<Result<{ branchId: string; state: string }>> =>
  mutate<{ branchId: string; state: string }>(
    `/supabase/branch/${encodeURIComponent(branchId)}/stack`,
    () => ({ branchId, state: 'stopped' }),
    del(),
    options,
  )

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

export const mintAuthJwt = (branchId: string, req: ImpersonationRequest, options?: CallOptions) =>
  mutate<AuthImpersonateResponse>(
    `/supabase/branch/${encodeURIComponent(branchId)}/auth-as`,
    () => demo.jwt(req),
    post(req),
    options,
  )

type RawInboxResponse = RawMailMessage[] | { messages?: RawMailMessage[] | null } | null

export const listMail = async (branchId = 'main', options?: CallOptions): Promise<Result<MailMessage[]>> => {
  if (options?.demo) return { data: demo.mail().map((m, i) => normalizeMailMessage(m, i)), source: 'demo', error: null }
  const { response, error } = await safeRequest(`/supabase/branch/${encodeURIComponent(branchId)}/inbox`)
  if (!response) return { data: null, source: 'live', error: error ?? 'Network error: unable to reach DBLab engine' }
  if (response.status === 404) {
    // 404 on a live engine means no Mailpit inbox is active for this branch yet — return empty inbox, never demo emails.
    return { data: [], source: 'live', error: null }
  }
  if (response.ok) {
    const data = await parseResponseJson<RawInboxResponse>(response)
    const rawList = Array.isArray(data)
      ? data
      : data && Array.isArray(data.messages)
        ? data.messages
        : []
    return { data: rawList.map((m, i) => normalizeMailMessage(m, i)), source: 'live', error: null }
  }
  if (isNotDeployed(response)) return { data: demo.mail().map((m, i) => normalizeMailMessage(m, i)), source: 'demo', error: null }
  return { data: null, source: 'live', error: await errorMessage(response) }
}
