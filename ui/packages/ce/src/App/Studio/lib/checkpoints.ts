export type Checkpoint = {
  id: string
  name?: string
  cloneId: string
  label: string
  snapshotId?: string
  createdAt: string
  message?: string
  sizeBytes?: number
}

export type RewindResult = { checkpointId: string; dsn: string; durationMs: number }

export type CloneEndpoint = {
  id: string
  branch?: string
  status: { code: string; message?: string }
  db: { username: string; host: string; port: string; dbName?: string }
}

export type RawCheckpoint = {
  id?: string
  name?: string
  cloneId?: string
  label?: string
  snapshotId?: string
  createdAt?: string | null
  message?: string
  sizeBytes?: number
}

export type RawRewindResponse = {
  checkpointId?: string
  checkpoint?: RawCheckpoint
  dsn?: string
  host?: string
  port?: string
  rewindDurationMs?: number
  durationMs?: number
}

export const SUB_SECOND_MS = 1000

export const DEFAULT_DATABASE = 'postgres'

// stableDsn is what agents keep in their config: rewinding a clone swaps its data underneath
// but host, port and user never change. the password is never embedded.
export const stableDsn = (clone: CloneEndpoint, database?: string) => {
  const host = clone.db.host || 'localhost'
  const user = encodeURIComponent(clone.db.username || 'postgres')
  const dbName = encodeURIComponent(database?.trim() || clone.db.dbName?.trim() || DEFAULT_DATABASE)
  return `postgresql://${user}@${host}:${clone.db.port}/${dbName}`
}

export const normalizeCheckpoint = (raw: RawCheckpoint, fallbackCloneId = ''): Checkpoint => {
  const name = raw.name ?? raw.id ?? raw.label ?? ''
  const id = raw.name ?? raw.id ?? ''
  return {
    id,
    name: name || undefined,
    cloneId: raw.cloneId ?? fallbackCloneId,
    label: raw.label ?? raw.name ?? raw.id ?? '',
    snapshotId: raw.snapshotId,
    createdAt: raw.createdAt ?? '',
    message: raw.message,
    sizeBytes: raw.sizeBytes,
  }
}

export const normalizeRewindResult = (
  raw: RawRewindResponse,
  clone: CloneEndpoint,
  checkpointName: string,
): RewindResult => ({
  checkpointId: raw.checkpointId ?? raw.checkpoint?.name ?? raw.checkpoint?.id ?? checkpointName,
  dsn: raw.dsn || stableDsn(clone),
  durationMs: raw.rewindDurationMs ?? raw.durationMs ?? 0,
})

const safeTimestamp = (iso: string) => {
  const ts = Date.parse(iso)
  return Number.isNaN(ts) ? 0 : ts
}

export const sortTimeline = (checkpoints: Checkpoint[]) =>
  [...checkpoints].sort((a, b) => safeTimestamp(a.createdAt) - safeTimestamp(b.createdAt))

export const latencyPill = (ms: number) => ({
  text: ms < SUB_SECOND_MS ? `${Math.round(ms)} ms` : `${(ms / 1000).toFixed(2)} s`,
  subSecond: ms < SUB_SECOND_MS,
})

export const relativeTime = (iso: string, now = Date.now()) => {
  const parsed = Date.parse(iso)
  if (Number.isNaN(parsed)) return '—'
  const seconds = Math.max(0, Math.round((now - parsed) / 1000))
  if (seconds < 60) return `${seconds}s ago`
  const minutes = Math.round(seconds / 60)
  if (minutes < 60) return `${minutes}m ago`
  const hours = Math.round(minutes / 60)
  if (hours < 48) return `${hours}h ago`
  return `${Math.round(hours / 24)}d ago`
}

export const normalizeLabel = (label: string) => label.trim().replace(/\s+/g, ' ').slice(0, 64)
