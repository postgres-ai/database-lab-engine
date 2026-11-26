export type Verdict = 'PASS' | 'WARN' | 'FAIL'

export type LockFinding = { relation: string; mode: string; durationMs: number }
export type RewriteFinding = { relation: string; oldRelfilenode: number; newRelfilenode: number; sizeBytes?: number }
export type HazardFinding = { kind: string; object: string; detail: string }
export type IndexWarning = { statement: string; index: string }
export type ApiDiffChange = { kind: 'added' | 'removed' | 'changed'; object: string; detail: string; breaking: boolean }

export type VerifyResult = {
  verdict?: Verdict
  exitCode?: number
  durationMs: number
  lockBudgetMs: number
  locks: LockFinding[]
  rewrites: RewriteFinding[]
  hazards: HazardFinding[]
  indexWarnings: IndexWarning[]
  postgrestDiff: ApiDiffChange[]
}

export type Tone = 'ok' | 'warn' | 'bad' | 'info' | 'neutral'

export const EXIT_CODES: Record<Verdict, number> = { PASS: 0, WARN: 1, FAIL: 2 }

export const DEFAULT_LOCK_BUDGET_MS = 1000

const ACCESS_EXCLUSIVE = 'AccessExclusiveLock'

export const verdictTone = (verdict: Verdict): Tone => ({ PASS: 'ok', WARN: 'warn', FAIL: 'bad' } as const)[verdict]

export const maxExclusiveLockMs = (locks: LockFinding[]) =>
  locks.filter((l) => l.mode === ACCESS_EXCLUSIVE).reduce((acc, l) => Math.max(acc, l.durationMs), 0)

// deriveVerdict is used when the engine omits a verdict: data loss, breaking api changes and locks
// past the budget fail; rewrites, non-concurrent indexes and any exclusive lock warn.
export const deriveVerdict = (r: VerifyResult): Verdict => {
  const lockMs = maxExclusiveLockMs(r.locks)
  const fails = r.hazards.length > 0 || r.postgrestDiff.some((c) => c.breaking) || lockMs > r.lockBudgetMs
  if (fails) return 'FAIL'
  const warns = r.rewrites.length > 0 || r.indexWarnings.length > 0 || lockMs > 0
  return warns ? 'WARN' : 'PASS'
}

export const resolveVerdict = (r: VerifyResult) => {
  const verdict = r.verdict ?? deriveVerdict(r)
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

export const verdictHeadline = (r: VerifyResult) => {
  const { verdict } = resolveVerdict(r)
  const counts = [
    r.hazards.length && `${r.hazards.length} data-loss hazard${r.hazards.length > 1 ? 's' : ''}`,
    r.rewrites.length && `${r.rewrites.length} table rewrite${r.rewrites.length > 1 ? 's' : ''}`,
    r.indexWarnings.length && `${r.indexWarnings.length} blocking index build${r.indexWarnings.length > 1 ? 's' : ''}`,
    r.postgrestDiff.filter((c) => c.breaking).length && 'breaking API change',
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
