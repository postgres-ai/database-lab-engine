import { request } from 'helpers/request'

import { RawExplain } from 'App/Studio/lib/plan'
import { Checkpoint, CloneEndpoint, RewindResult } from 'App/Studio/lib/checkpoints'
import { VerifyResult } from 'App/Studio/lib/verdict'
import { ImpersonationRequest, MailMessage, ProfileId, SinkStatus } from 'App/Studio/lib/supabase'

import * as demo from './demo'

export type Source = 'live' | 'demo'

// a real engine error never falls back to demo data: a made-up PASS verdict would be worse than none.
export type Result<T> = { data: T; source: Source; error: null } | { data: null; source: 'live'; error: string }

// endpoints that answer like this are not deployed on this engine yet; the studio falls back to
// demo data instead of failing. the request helper reports network failures as 500 "Unknown error".
const NOT_DEPLOYED = [404, 405, 501, 502, 503, 504]

export const isNotDeployed = (response: Pick<Response, 'status' | 'statusText'>) =>
  NOT_DEPLOYED.includes(response.status) || (response.status === 500 && response.statusText === 'Unknown error')

const errorMessage = async (response: Response) => {
  const body = await response.json().catch(() => null)
  return (body && (body.message || body.details)) || `${response.status} ${response.statusText}`.trim()
}

export const call = async <T>(path: string, fallback: () => T, init?: RequestInit): Promise<Result<T>> => {
  const response = await request(path, init)
  if (response.ok) return { data: (await response.json()) as T, source: 'live', error: null }
  if (isNotDeployed(response)) return { data: fallback(), source: 'demo', error: null }
  return { data: null, source: 'live', error: await errorMessage(response) }
}

const post = (body: unknown): RequestInit => ({ method: 'POST', body: JSON.stringify(body) })

export type Capability = { key: 'pg19' | 'zfs' | 'joe' | 'supabase'; label: string; enabled: boolean; detail?: string }

export type StudioStatus = { version: string | null; clones: CloneEndpoint[]; capabilities: Capability[] }

type StatusDto = {
  engine?: { version?: string }
  pools?: { fileSystem?: { mode?: string }; mode?: string }[]
  cloning?: { clones?: CloneEndpoint[] }
  cloneUpgrade?: { targetVersion?: number }
  capabilities?: Partial<Record<Capability['key'], boolean>>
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

export const getStudioStatus = async (): Promise<Result<StudioStatus>> => {
  const result = await call<StatusDto | StudioStatus>('/status', () => demo.status())
  if (result.data === null) return result
  if (result.source === 'demo') return { ...result, data: result.data as StudioStatus }
  const dto = result.data as StatusDto
  const clones = dto.cloning?.clones ?? []
  return {
    ...result,
    data: { version: dto.engine?.version ?? null, clones, capabilities: capabilitiesFromStatus(dto) },
  }
}

export const listCheckpoints = (cloneId: string) =>
  call<Checkpoint[]>(`/clone/${encodeURIComponent(cloneId)}/checkpoints`, () => demo.checkpoints(cloneId))

export const createCheckpoint = (cloneId: string, label: string) =>
  call<Checkpoint>(`/clone/${encodeURIComponent(cloneId)}/checkpoint`, () => demo.createCheckpoint(cloneId, label), post({ label }))

export const rewindClone = (clone: CloneEndpoint, checkpointId: string) =>
  call<RewindResult>(`/clone/${encodeURIComponent(clone.id)}/rewind`, () => demo.rewind(clone, checkpointId), post({ checkpointId }))

export type PassMode = 'cold' | 'warm' | 'both'

export type ExplainRequest = { cloneId: string; sql: string; passes: PassMode; rlsClaims?: Record<string, unknown> }

export type ExplainPass = { name: 'cold' | 'warm'; plan: RawExplain[] }

export type ExplainResponse = { passes: ExplainPass[] }

export const explainQuery = (req: ExplainRequest) =>
  call<ExplainResponse>('/joe/explain', () => demo.explain(req.passes), post(req))

export const verifyMigration = (cloneId: string, sql: string) =>
  call<VerifyResult>('/migration/verify', () => demo.verify(sql), post({ cloneId, sql }))

export type SupabaseState = { budgetMb: number; profile: ProfileId; sinks: SinkStatus[] }

export const getSupabaseState = () => call<SupabaseState>('/supabase/state', () => demo.supabaseState())

export const mintJwt = (req: ImpersonationRequest) =>
  call<{ token: string }>('/supabase/jwt', () => demo.jwt(req), post(req))

export const listMail = () => call<MailMessage[]>('/supabase/mailpit/messages', () => demo.mail())
