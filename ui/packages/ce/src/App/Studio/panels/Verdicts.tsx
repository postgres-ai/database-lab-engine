import { useEffect, useRef, useState } from 'react'
import cn from 'classnames'

import { Source, verifyMigration } from 'api/v5/client'
import { useStudio } from 'App/Studio/context'
import { formatMs } from 'App/Studio/lib/plan'
import { ApiDiffChange, lockMeter, maxExclusiveLockMs, resolveVerdict, verdictHeadline, VerifyResult } from 'App/Studio/lib/verdict'
import { btn, Card, ErrorNotice, isSubmitShortcut, Meter, Pill, SourceBadge } from 'App/Studio/components'
import { CloneSelect } from 'App/Studio/components/CloneSelect'

import styles from '../styles.module.scss'
import local from './Verdicts.module.scss'

const DEFAULT_SQL = `alter table orders add column note text;
create index orders_status_idx on orders (status);
alter table users drop column legacy_flags;`

export const VerdictBanner = ({ result }: { result: VerifyResult }) => {
  const { verdict, exitCode, tone } = resolveVerdict(result)
  return (
    <div className={cn(local.banner, styles[tone])} role="status" data-testid="verdict-banner">
      <strong className={local.verdict}>{verdict}</strong>
      <span className={local.headline}>{verdictHeadline(result)}</span>
      <span className={styles.spacer} />
      <Pill tone={tone} plain testId="exit-code">
        exit <span className={styles.num}>{exitCode}</span>
      </Pill>
    </div>
  )
}

export const LockMeterRow = ({ result }: { result: VerifyResult }) => {
  const lockMs = maxExclusiveLockMs(result.locks)
  const meter = lockMeter(lockMs, result.lockBudgetMs)
  return (
    <div className={styles.stack}>
      <div className={styles.row}>
        <strong>Longest AccessExclusiveLock</strong>
        <span className={styles.spacer} />
        <span className={styles.num} data-testid="lock-duration">
          {formatMs(lockMs)} / {formatMs(result.lockBudgetMs)} budget
        </span>
      </div>
      <Meter ratio={meter.ratio} tone={meter.tone} label="AccessExclusiveLock duration against budget" />
    </div>
  )
}

const KIND_TONE = { added: 'ok', removed: 'bad', changed: 'warn' } as const

const DiffCard = ({ change }: { change: ApiDiffChange }) => (
  <div className={cn(local.diffCard, change.breaking && local.breaking)}>
    <div className={styles.row}>
      <Pill tone={KIND_TONE[change.kind]} plain>
        {change.kind}
      </Pill>
      {change.breaking && <Pill tone="bad">breaking</Pill>}
    </div>
    <code className={styles.num}>{change.object}</code>
    <span className={styles.muted}>{change.detail}</span>
  </div>
)

export const Findings = ({ result }: { result: VerifyResult }) => (
  <div className={styles.stack}>
    {result.rewrites.map((r) => (
      <div key={r.relation} className={cn(styles.notice, local.alert, styles.warn)} data-testid="rewrite-alert">
        <strong>Table rewrite</strong>
        <code className={styles.num}>{r.relation}</code>
        {r.oldRelfilenode > 0 && (
          <span className={styles.num}>
            relfilenode {r.oldRelfilenode} → {r.newRelfilenode}
          </span>
        )}
      </div>
    ))}
    {result.hazards.length > 0 && (
      <div className={styles.stack}>
        <span className={styles.eyebrow}>Data-loss hazards</span>
        <ul className={local.list}>
          {result.hazards.map((h) => (
            <li key={`${h.kind}-${h.object}`}>
              <Pill tone="bad" plain>
                {h.kind}
              </Pill>
              <code className={styles.num}>{h.object}</code>
              <span className={styles.muted}>{h.detail}</span>
            </li>
          ))}
        </ul>
      </div>
    )}
    {result.indexWarnings.map((w) => (
      <div key={w.index} className={cn(styles.notice, local.alert, styles.warn)} data-testid="index-warning">
        <strong>Non-concurrent index</strong>
        <code className={styles.num}>{w.index}</code>
        <span>blocks writes while it builds. Use CREATE INDEX CONCURRENTLY.</span>
      </div>
    ))}
    {result.postgrestDiff.length > 0 && (
      <div className={styles.stack}>
        <span className={styles.eyebrow}>PostgREST API diff</span>
        <div className={local.diffGrid}>
          {result.postgrestDiff.map((c) => (
            <DiffCard key={`${c.kind}-${c.object}`} change={c} />
          ))}
        </div>
      </div>
    )}
  </div>
)

export const Verdicts = () => {
  const { clone, demoMode, setDemoMode } = useStudio()
  const [sql, setSql] = useState(DEFAULT_SQL)
  const [result, setResult] = useState<VerifyResult | null>(null)
  const [source, setSource] = useState<Source | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [running, setRunning] = useState(false)
  const generationRef = useRef(0)
  const canRun = Boolean(clone && sql.trim() && !running)

  useEffect(() => {
    generationRef.current += 1
    setRunning(false)
    setError(null)
    setResult(null)
    setSource(null)
  }, [clone?.id, demoMode])

  const run = async () => {
    if (!clone || !canRun) return
    const gen = generationRef.current
    setRunning(true)
    setError(null)
    const r = await verifyMigration(clone.id, sql, { demo: demoMode })
    if (generationRef.current !== gen) return
    setRunning(false)
    setSource(r.source)
    setError(r.error)
    setResult(r.data)
  }

  return (
    <div className={styles.split}>
      <Card
        eyebrow="G3 · G4"
        title="Verify a migration"
        description="Runs the migration on a throwaway clone and measures locks, rewrites and API changes."
      >
        <CloneSelect />
        <textarea
          className={styles.textarea}
          aria-label="Migration SQL"
          spellCheck={false}
          value={sql}
          onChange={(e) => setSql(e.target.value)}
          onKeyDown={(e) => isSubmitShortcut(e) && run()}
        />
        <div className={styles.row}>
          <button type="button" className={btn('primary')} onClick={run} disabled={!canRun}>
            {running ? 'Verifying…' : 'Run verify'}
          </button>
          <span className={styles.muted}>
            <span className={styles.kbd}>⌘</span> <span className={styles.kbd}>↵</span>
          </span>
        </div>
        <ErrorNotice error={error} onTryDemo={!demoMode ? () => setDemoMode(true) : undefined} />
      </Card>
      <Card title="Verdict" actions={source && <SourceBadge source={source} />}>
        {source === 'demo' && result && (
          <div className={styles.notice}>Static analysis only. Lock times are estimates until the engine verifier is enabled.</div>
        )}
        {result ? (
          <>
            <VerdictBanner result={result} />
            <LockMeterRow result={result} />
            <Findings result={result} />
          </>
        ) : (
          <div className={styles.notice}>Paste migration SQL and run verify.</div>
        )}
      </Card>
    </div>
  )
}
