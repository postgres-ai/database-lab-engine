export type Verdict = 'PASS' | 'WARN' | 'FAIL'

export type LockFinding = { relation: string; mode: string; durationMs: number; maxDurationMs?: number }
export type RewriteFinding = { relation: string; oldRelfilenode: number; newRelfilenode: number; sizeBytes?: number }
export type HazardFinding = { kind: string; object: string; detail: string; severity?: string; suggestion?: string }
export type InvalidConstraintFinding = { schema: string; table: string; constraintName: string }
export type IndexWarning = { statement: string; index: string }
export type ApiDiffChange = { kind: 'added' | 'removed' | 'changed'; object: string; detail: string; breaking: boolean }
export type MigrationErrorFinding = {
  statementIndex?: number
  sqlState?: string
  message: string
  detail?: string
  hint?: string
}

export type VerifyResult = {
  verdict?: Verdict | string
  exitCode?: number
  succeeded?: boolean
  durationMs: number
  lockBudgetMs: number
  locks: LockFinding[]
  rewrites: RewriteFinding[]
  hazards: HazardFinding[]
  invalidConstraints?: InvalidConstraintFinding[]
  indexWarnings: IndexWarning[]
  postgrestDiff: ApiDiffChange[]
  summary?: string
  error?: MigrationErrorFinding | null
}

type RawLock = {
  relation?: string
  mode?: string
  lock_mode?: string
  durationMs?: number
  duration_ms?: number
  maxDurationMs?: number
  max_duration_ms?: number
}

type RawRewrite = {
  relation?: string
  schema?: string
  table?: string
  oldRelfilenode?: number
  old_relfilenode?: number
  newRelfilenode?: number
  new_relfilenode?: number
  sizeBytes?: number
  size_bytes?: number
}

type RawHazard = {
  kind?: string
  code?: string
  severity?: string
  object?: string
  relation?: string
  detail?: string
  message?: string
  suggestion?: string
}

type RawInvalidConstraint = {
  schema?: string
  table?: string
  constraintName?: string
  constraint_name?: string
}

type RawMigrationError = {
  statementIndex?: number
  statement_index?: number
  sqlState?: string
  sqlstate?: string
  message?: string
  detail?: string
  hint?: string
}

export type RawVerifyResult = {
  verdict?: string
  exitCode?: number
  exit_code?: number
  succeeded?: boolean
  durationMs?: number
  execution_time_ms?: number
  lockBudgetMs?: number
  max_access_exclusive_ms?: number
  locks?: RawLock[] | null
  rewrites?: RawRewrite[] | null
  hazards?: RawHazard[] | null
  invalidConstraints?: RawInvalidConstraint[] | null
  invalid_constraints?: RawInvalidConstraint[] | null
  indexWarnings?: IndexWarning[] | null
  postgrestDiff?: ApiDiffChange[] | null
  summary?: string | { message?: string } | null
  error?: RawMigrationError | null
}

export type Tone = 'ok' | 'warn' | 'bad' | 'info' | 'neutral'

export const EXIT_CODES: Record<Verdict, number> = { PASS: 0, WARN: 1, FAIL: 2 }

export const DEFAULT_LOCK_BUDGET_MS = 1000

export const DEFAULT_MAX_ACCESS_EXCLUSIVE_MS = 500

const ACCESS_EXCLUSIVE = 'AccessExclusiveLock'

export const normalizeVerdictValue = (value?: string | null): Verdict | undefined => {
  if (!value) return undefined
  const upper = value.trim().toUpperCase()
  if (upper === 'PASS' || upper === 'WARN' || upper === 'FAIL') return upper
  return undefined
}

const formatRelation = (schema?: string, table?: string) => {
  if (schema && table) return `${schema}.${table}`
  return table || schema || ''
}

export const normalizeVerdict = (
  raw: RawVerifyResult,
  defaultLockBudgetMs = DEFAULT_MAX_ACCESS_EXCLUSIVE_MS,
): VerifyResult => {
  const locks: LockFinding[] = (raw.locks ?? []).map((l) => ({
    relation: l.relation ?? '',
    mode: l.mode ?? l.lock_mode ?? '',
    durationMs: l.durationMs ?? l.duration_ms ?? 0,
    maxDurationMs: l.maxDurationMs ?? l.max_duration_ms,
  }))

  const rewrites: RewriteFinding[] = (raw.rewrites ?? []).map((rw) => ({
    relation: rw.relation ?? formatRelation(rw.schema, rw.table),
    oldRelfilenode: rw.oldRelfilenode ?? rw.old_relfilenode ?? 0,
    newRelfilenode: rw.newRelfilenode ?? rw.new_relfilenode ?? 0,
    sizeBytes: rw.sizeBytes ?? rw.size_bytes,
  }))

  const hazards: HazardFinding[] = (raw.hazards ?? []).map((h) => ({
    kind: h.kind ?? h.code ?? 'hazard',
    object: h.object ?? h.relation ?? '',
    detail: h.detail ?? h.message ?? '',
    severity: h.severity,
    suggestion: h.suggestion,
  }))

  const rawConstraints = raw.invalidConstraints ?? raw.invalid_constraints ?? []
  const invalidConstraints: InvalidConstraintFinding[] = rawConstraints.map((c) => ({
    schema: c.schema ?? '',
    table: c.table ?? '',
    constraintName: c.constraintName ?? c.constraint_name ?? '',
  }))

  const lockMaxFromFindings = locks.find((l) => (l.maxDurationMs ?? 0) > 0)?.maxDurationMs
  const lockBudgetMs = raw.lockBudgetMs ?? raw.max_access_exclusive_ms ?? lockMaxFromFindings ?? defaultLockBudgetMs

  const summary =
    typeof raw.summary === 'string'
      ? raw.summary
      : raw.summary && typeof raw.summary === 'object' && typeof raw.summary.message === 'string'
        ? raw.summary.message
        : undefined

  const error: MigrationErrorFinding | null = raw.error
    ? {
        statementIndex: raw.error.statementIndex ?? raw.error.statement_index,
        sqlState: raw.error.sqlState ?? raw.error.sqlstate,
        message: raw.error.message ?? 'Migration execution failed',
        detail: raw.error.detail,
        hint: raw.error.hint,
      }
    : null

  return {
    verdict: normalizeVerdictValue(raw.verdict),
    exitCode: raw.exitCode ?? raw.exit_code,
    succeeded: raw.succeeded,
    durationMs: raw.durationMs ?? raw.execution_time_ms ?? 0,
    lockBudgetMs,
    locks,
    rewrites,
    hazards,
    invalidConstraints,
    indexWarnings: raw.indexWarnings ?? [],
    postgrestDiff: raw.postgrestDiff ?? [],
    summary,
    error,
  }
}

export const verdictTone = (verdict: Verdict): Tone => ({ PASS: 'ok', WARN: 'warn', FAIL: 'bad' } as const)[verdict]

export const maxExclusiveLockMs = (locks?: LockFinding[] | null) =>
  (locks ?? []).filter((l) => l.mode === ACCESS_EXCLUSIVE).reduce((acc, l) => Math.max(acc, l.durationMs), 0)

// deriveVerdict is used when the engine omits a verdict: data loss, breaking api changes and locks
// past the budget fail; rewrites, non-concurrent indexes and any exclusive lock warn.
export const deriveVerdict = (r: Partial<VerifyResult>): Verdict => {
  const locks = r.locks ?? []
  const rewrites = r.rewrites ?? []
  const hazards = r.hazards ?? []
  const indexWarnings = r.indexWarnings ?? []
  const postgrestDiff = r.postgrestDiff ?? []
  const invalidConstraints = r.invalidConstraints ?? []
  const lockBudgetMs = r.lockBudgetMs ?? DEFAULT_LOCK_BUDGET_MS

  const lockMs = maxExclusiveLockMs(locks)
  const fails =
    Boolean(r.error) ||
    r.succeeded === false ||
    hazards.length > 0 ||
    postgrestDiff.some((c) => c.breaking) ||
    lockMs > lockBudgetMs
  if (fails) return 'FAIL'
  const warns = rewrites.length > 0 || indexWarnings.length > 0 || invalidConstraints.length > 0 || lockMs > 0
  return warns ? 'WARN' : 'PASS'
}

export const resolveVerdict = (r: Partial<VerifyResult>) => {
  const verdict = normalizeVerdictValue(r.verdict) ?? deriveVerdict(r)
  return { verdict, exitCode: r.exitCode ?? EXIT_CODES[verdict], tone: verdictTone(verdict) }
}

export type LockMeter = { ratio: number; tone: Tone; overBudget: boolean }

const WARN_LOCK_SHARE = 0.5

const lockTone = (ratio: number): Tone => {
  if (ratio > 1) return 'bad'
  if (ratio >= WARN_LOCK_SHARE) return 'warn'
  return 'ok'
}

export const lockMeter = (durationMs: number, budgetMs: number): LockMeter => {
  const ratio = budgetMs > 0 ? durationMs / budgetMs : 0
  return { ratio: Math.min(1, ratio), tone: lockTone(ratio), overBudget: ratio > 1 }
}

export const verdictHeadline = (r: Partial<VerifyResult>) => {
  if (typeof r.summary === 'string' && r.summary.trim()) return r.summary.trim()
  const { verdict } = resolveVerdict(r)
  const hazards = r.hazards ?? []
  const rewrites = r.rewrites ?? []
  const indexWarnings = r.indexWarnings ?? []
  const postgrestDiff = r.postgrestDiff ?? []
  const invalidConstraints = r.invalidConstraints ?? []

  const counts = [
    hazards.length && `${hazards.length} data-loss hazard${hazards.length > 1 ? 's' : ''}`,
    rewrites.length && `${rewrites.length} table rewrite${rewrites.length > 1 ? 's' : ''}`,
    indexWarnings.length && `${indexWarnings.length} blocking index build${indexWarnings.length > 1 ? 's' : ''}`,
    invalidConstraints.length &&
      `${invalidConstraints.length} invalid constraint${invalidConstraints.length > 1 ? 's' : ''}`,
    postgrestDiff.filter((c) => c.breaking).length && 'breaking API change',
  ].filter(Boolean)
  if (verdict === 'PASS') return 'Safe to ship: no blocking locks, rewrites or hazards found'
  return counts.length ? counts.join(' · ') : 'AccessExclusiveLock held during migration'
}

type Rule = { test: RegExp; apply: (m: RegExpMatchArray, r: VerifyResult) => void }

const ident = '"?([\\w.]+)"?'

// static rules give a useful answer when no engine verifier is reachable. they never replace a
// real run on a clone: lock durations here are estimates, not measurements.
const RULES: Rule[] = [
  {
    test: new RegExp(`create\\s+(?:unique\\s+)?index\\s+(?!concurrently)(?:if\\s+not\\s+exists\\s+)?${ident}`, 'i'),
    apply: (m, r) => r.indexWarnings.push({ statement: m[0], index: m[1] }),
  },
  {
    test: new RegExp(`alter\\s+table\\s+${ident}\\s+drop\\s+column\\s+(?:if\\s+exists\\s+)?${ident}`, 'i'),
    apply: (m, r) => {
      r.hazards.push({ kind: 'drop_column', object: `${m[1]}.${m[2]}`, detail: 'column data is discarded' })
      r.postgrestDiff.push({ kind: 'removed', object: `${m[1]}.${m[2]}`, detail: 'field removed from API', breaking: true })
    },
  },
  {
    test: new RegExp(`drop\\s+table\\s+(?:if\\s+exists\\s+)?${ident}`, 'i'),
    apply: (m, r) => {
      r.hazards.push({ kind: 'drop_table', object: m[1], detail: 'table and all rows are discarded' })
      r.postgrestDiff.push({ kind: 'removed', object: `/${m[1]}`, detail: 'endpoint removed', breaking: true })
    },
  },
  {
    test: new RegExp(`alter\\s+table\\s+${ident}\\s+alter\\s+column\\s+${ident}\\s+(?:set\\s+data\\s+)?type`, 'i'),
    apply: (m, r) => {
      r.rewrites.push({ relation: m[1], oldRelfilenode: 0, newRelfilenode: 0 })
      r.locks.push({ relation: m[1], mode: ACCESS_EXCLUSIVE, durationMs: 1500 })
      r.postgrestDiff.push({ kind: 'changed', object: `${m[1]}.${m[2]}`, detail: 'column type changed', breaking: true })
    },
  },
  {
    test: new RegExp(`alter\\s+table\\s+${ident}\\s+alter\\s+column\\s+${ident}\\s+set\\s+not\\s+null`, 'i'),
    apply: (m, r) => r.locks.push({ relation: m[1], mode: ACCESS_EXCLUSIVE, durationMs: 400 }),
  },
  {
    test: new RegExp(`alter\\s+table\\s+${ident}\\s+add\\s+column\\s+${ident}`, 'i'),
    apply: (m, r) => {
      r.locks.push({ relation: m[1], mode: ACCESS_EXCLUSIVE, durationMs: 5 })
      r.postgrestDiff.push({ kind: 'added', object: `${m[1]}.${m[2]}`, detail: 'new field', breaking: false })
    },
  },
]

export const staticVerify = (sql: string, lockBudgetMs = DEFAULT_LOCK_BUDGET_MS): VerifyResult => {
  const result: VerifyResult = {
    durationMs: 0,
    lockBudgetMs,
    locks: [],
    rewrites: [],
    hazards: [],
    invalidConstraints: [],
    indexWarnings: [],
    postgrestDiff: [],
  }
  sql
    .split(';')
    .map((s) => s.trim())
    .filter(Boolean)
    .forEach((statement) => {
      const rule = RULES.find((r) => r.test.test(statement))
      const match = rule && statement.match(rule.test)
      if (rule && match) rule.apply(match, result)
    })
  return result
}
