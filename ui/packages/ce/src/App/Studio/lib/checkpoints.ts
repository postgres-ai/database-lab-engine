export type Checkpoint = { id: string; cloneId: string; label: string; createdAt: string; sizeBytes?: number }

export type RewindResult = { checkpointId: string; dsn: string; durationMs: number }

export type CloneEndpoint = {
  id: string
  branch?: string
  status: { code: string; message?: string }
  db: { username: string; host: string; port: string; dbName?: string }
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

export const sortTimeline = (checkpoints: Checkpoint[]) =>
  [...checkpoints].sort((a, b) => Date.parse(a.createdAt) - Date.parse(b.createdAt))

export const latencyPill = (ms: number) => ({
  text: ms < SUB_SECOND_MS ? `${Math.round(ms)} ms` : `${(ms / 1000).toFixed(2)} s`,
  subSecond: ms < SUB_SECOND_MS,
})

export const relativeTime = (iso: string, now = Date.now()) => {
  const seconds = Math.max(0, Math.round((now - Date.parse(iso)) / 1000))
  if (seconds < 60) return `${seconds}s ago`
  const minutes = Math.round(seconds / 60)
  if (minutes < 60) return `${minutes}m ago`
  const hours = Math.round(minutes / 60)
  if (hours < 48) return `${hours}h ago`
  return `${Math.round(hours / 24)}d ago`
}

export const normalizeLabel = (label: string) => label.trim().replace(/\s+/g, ' ').slice(0, 64)
