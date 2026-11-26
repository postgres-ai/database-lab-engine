import { request } from 'helpers/request'

import { RawExplain } from 'App/Studio/lib/plan'
import { Checkpoint, CloneEndpoint, RewindResult } from 'App/Studio/lib/checkpoints'
import { ApiDiffChange, VerifyResult } from 'App/Studio/lib/verdict'
import { ImpersonationRequest, MailMessage, ProfileId, SinkStatus } from 'App/Studio/lib/supabase'

import * as demo from './demo'

export type Source = 'live' | 'demo'

export type CallOptions = { demo?: boolean }

// Real engine errors and failed mutations never fall back to demo data: a made-up PASS verdict
// or fake sub-second rewind would be worse than surfacing the error.
export type Result<T> = { data: T; source: Source; error: null } | { data: null; source: 'live'; error: string }

// Only these status codes indicate a read-only v5 endpoint is not deployed on this engine yet.
// Real errors (500, 502-504, network failures) are never treated as "not deployed".
const NOT_DEPLOYED = [404, 405, 501]

const STATUS_TEXT: Record<number, string> = {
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
  if (body && (body.message || body.details)) return String(body.message || body.details)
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

// Read-only calls fall back to demo data only when Demo Mode is explicitly enabled or the engine
// answers 404/405/501 (not deployed). Real errors (500, 502-504, network failures) always surface.
export const call = async <T>(path: string, fallback: () => T, init?: RequestInit, options?: CallOptions): Promise<Result<T>> => {
  if (options?.demo) return { data: fallback(), source: 'demo', error: null }
  const { response, error } = await safeRequest(path, init)
  if (!response) return { data: null, source: 'live', error: error ?? 'Network error: unable to reach DBLab engine' }
  if (response.ok) return { data: (await response.json()) as T, source: 'live', error: null }
  if (isNotDeployed(response)) return { data: fallback(), source: 'demo', error: null }
  return { data: null, source: 'live', error: await errorMessage(response) }
}

// Mutating and execution calls NEVER fall back to fabricated demo data on any error (404, 500,
// 502-504, network error, etc.) unless the user explicitly opted into Demo Mode.
export const mutate = async <T>(path: string, fallback: () => T, init?: RequestInit, options?: CallOptions): Promise<Result<T>> => {
  if (options?.demo) return { data: fallback(), source: 'demo', error: null }
  const { response, error } = await safeRequest(path, init)
  if (!response) return { data: null, source: 'live', error: error ?? 'Network error: unable to reach DBLab engine' }
  if (response.ok) return { data: (await response.json()) as T, source: 'live', error: null }
  return { data: null, source: 'live', error: await errorMessage(response) }
}

const post = (body: unknown): RequestInit => ({ method: 'POST', body: JSON.stringify(body) })

export type Capability = { key: 'pg19' | 'zfs' | 'joe' | 'supabase'; label: string; enabled: boolean; detail?: string }

export type CapabilityMap = Partial<Record<Capability['key'], boolean>>

export type StudioStatus = { version: string | null; clones: CloneEndpoint[]; capabilities: Capability[] }

type StatusDto = {
  engine?: { version?: string }
  pools?: { fileSystem?: { mode?: string }; mode?: string }[]
  cloning?: { clones?: CloneEndpoint[] }
  cloneUpgrade?: { targetVersion?: number }
  capabilities?: CapabilityMap
}

type CapabilitiesPayload = CapabilityMap & { capabilities?: CapabilityMap }

const CAPABILITY_KEYS: Capability['key'][] = ['pg19', 'zfs', 'joe', 'supabase']

const extractCapabilities = (raw: CapabilitiesPayload): CapabilityMap => {
  const source = raw.capabilities ?? raw
  const map: CapabilityMap = {}
  CAPABILITY_KEYS.forEach((key) => {
    if (typeof source[key] === 'boolean') map[key] = source[key]
  })
  return map
}

export const capabilitiesFromStatus = (dto: StatusDto): Capability[] => {
  const declared = dto.capabilities ?? {}
  const zfs = dto.pools?.some((p) => (p.fileSystem?.mode ?? p.mode) === 'zfs') ?? false
  const pg19 = (dto.cloneUpgrade?.targetVersion ?? 0) >= 19
  return [
    { key: 'pg19', label: 'PG19', enabled: declared.pg19 ?? pg19, detail: 'Postgres 19 clones and upgrades' },
    { key: 'zfs', label: 'ZFS', enabled: declared.zfs ?? zfs, detail: 'Copy-on-write snapshots and rewind' },
    { key: 'joe', label: 'Embedded Joe', enabled: declared.joe ?? false, detail: 'EXPLAIN with buffers on clones' },
    { key: 'supabase', label: 'Supabase', enabled: declared.supabase ?? false, detail: 'Real-data Supabase branches' },
  ]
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

export const listCheckpoints = (cloneId: string, options?: CallOptions) =>
  call<Checkpoint[]>(`/clone/${encodeURIComponent(cloneId)}/checkpoints`, () => demo.checkpoints(cloneId), undefined, options)

export const createCheckpoint = (cloneId: string, label: string, options?: CallOptions) =>
  mutate<Checkpoint>(
    `/clone/${encodeURIComponent(cloneId)}/checkpoint`,
    () => demo.createCheckpoint(cloneId, label),
    post({ label }),
    options,
  )

export const rewindCheckpoint = (clone: CloneEndpoint, checkpointName: string, options?: CallOptions) =>
  mutate<RewindResult>(
    `/clone/${encodeURIComponent(clone.id)}/checkpoint/${encodeURIComponent(checkpointName)}/rewind`,
    () => demo.rewind(clone, checkpointName),
    post({}),
    options,
  )

export const rewindClone = rewindCheckpoint

export type PassMode = 'cold' | 'warm' | 'both'

export type ExplainRequest = { cloneId: string; sql: string; passes: PassMode; rlsClaims?: Record<string, unknown> }

export type ExplainPass = { name: 'cold' | 'warm'; plan: RawExplain[] }

export type ExplainResponse = { passes: ExplainPass[] }

export const explainQuery = (req: ExplainRequest, options?: CallOptions) =>
  mutate<ExplainResponse>('/joe/explain', () => demo.explain(req.passes), post(req), options)

export const verifyMigration = (cloneId: string, sql: string, options?: CallOptions) =>
  mutate<VerifyResult>(`/clone/${encodeURIComponent(cloneId)}/verify-migration`, () => demo.verify(sql), post({ sql }), options)

export type DiffRequest = { from: string; to: string }

export type DiffResponse = { changes: ApiDiffChange[]; sql?: string }

export const getDiff = (req: DiffRequest, options?: CallOptions) =>
  call<DiffResponse>(
    `/diff?from=${encodeURIComponent(req.from)}&to=${encodeURIComponent(req.to)}`,
    () => demo.diff(),
    undefined,
    options,
  )

export type SupabaseState = { budgetMiB: number; profile: ProfileId; sinks: SinkStatus[] }

type RawSupabaseState = Omit<SupabaseState, 'budgetMiB'> & { budgetMiB?: number; budgetMb?: number }

const normalizeSupabaseState = (raw: RawSupabaseState): SupabaseState => ({
  budgetMiB: raw.budgetMiB ?? raw.budgetMb ?? 0,
  profile: raw.profile,
  sinks: raw.sinks ?? [],
})

export const getSupabaseState = async (branchId = 'main', options?: CallOptions): Promise<Result<SupabaseState>> => {
  const result = await call<RawSupabaseState>(
    `/supabase/branch/${encodeURIComponent(branchId)}/stack`,
    () => demo.supabaseState(),
    undefined,
    options,
  )
  if (result.data === null) return result
  return { ...result, data: normalizeSupabaseState(result.data) }
}

export const updateSupabaseStack = async (branchId: string, profile: ProfileId, options?: CallOptions): Promise<Result<SupabaseState>> => {
  const result = await mutate<RawSupabaseState>(
    `/supabase/branch/${encodeURIComponent(branchId)}/stack`,
    () => demo.supabaseState(profile),
    post({ profile }),
    options,
  )
  if (result.data === null) return result
  return { ...result, data: normalizeSupabaseState(result.data) }
}

export const mintAuthJwt = (branchId: string, req: ImpersonationRequest, options?: CallOptions) =>
  mutate<{ token: string }>(
    `/supabase/branch/${encodeURIComponent(branchId)}/auth-as`,
    () => demo.jwt(req),
    post(req),
    options,
  )

export const listMail = (branchId = 'main', options?: CallOptions) =>
  call<MailMessage[]>(`/supabase/branch/${encodeURIComponent(branchId)}/inbox`, () => demo.mail(), undefined, options)
