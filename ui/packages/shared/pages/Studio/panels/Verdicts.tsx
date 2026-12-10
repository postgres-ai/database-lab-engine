import React, { useEffect, useRef, useState } from 'react'
import cn from 'classnames'

import type { BranchMap, DiffResponse, Source } from '@postgres.ai/shared/v5/types'
import { formatMs } from '@postgres.ai/shared/v5/lib/plan'
import {
  ApiDiffChange,
  DEFAULT_LOCK_BUDGET_MS,
  lockMeter,
  maxExclusiveLockMs,
  resolveVerdict,
  verdictHeadline,
  VerifyResult,
} from '@postgres.ai/shared/v5/lib/verdict'

import { btn, Card, CodeBlock, ErrorNotice, isSubmitShortcut, Meter, Pill, Segmented, SourceBadge } from '../components'
import { CloneSelect } from '../components/CloneSelect'
import { useStudio } from '../context'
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
  const lockMs = maxExclusiveLockMs(result.locks ?? [])
  const budgetMs = result.lockBudgetMs ?? DEFAULT_LOCK_BUDGET_MS
  const meter = lockMeter(lockMs, budgetMs)
  return (
    <div className={styles.stack}>
      <div className={styles.row}>
        <strong>Longest AccessExclusiveLock</strong>
        <span className={styles.spacer} />
        <span className={styles.num} data-testid="lock-duration">
          {formatMs(lockMs)} / {formatMs(budgetMs)} budget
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
      <Pill tone={KIND_TONE[change.kind] ?? 'neutral'} plain>
        {change.kind}
      </Pill>
      {change.breaking && <Pill tone="bad">breaking</Pill>}
    </div>
    <code className={styles.num}>{change.object}</code>
    <span className={styles.muted}>{change.detail}</span>
  </div>
)

export const Findings = ({ result }: { result: VerifyResult }) => {
  const rewrites = result.rewrites ?? []
  const hazards = result.hazards ?? []
  const invalidConstraints = result.invalidConstraints ?? []
  const indexWarnings = result.indexWarnings ?? []
  const postgrestDiff = result.postgrestDiff ?? []

  return (
    <div className={styles.stack}>
      {result.error && (
        <div className={cn(styles.notice, local.alert, styles.bad)} data-testid="migration-error">
          <strong>Execution error</strong>
          {result.error.sqlState && (
            <Pill tone="bad" plain>
              {result.error.sqlState}
            </Pill>
          )}
          <span>{result.error.message}</span>
          {result.error.detail && <span className={styles.muted}>{result.error.detail}</span>}
          {result.error.hint && <span className={styles.muted}>Hint: {result.error.hint}</span>}
        </div>
      )}
      {rewrites.map((r, idx) => (
        <div key={`${r.relation}-${idx}`} className={cn(styles.notice, local.alert, styles.warn)} data-testid="rewrite-alert">
          <strong>Table rewrite</strong>
          <code className={styles.num}>{r.relation}</code>
          {r.oldRelfilenode > 0 && (
            <span className={styles.num}>
              relfilenode {r.oldRelfilenode} → {r.newRelfilenode}
            </span>
          )}
        </div>
      ))}
      {hazards.length > 0 && (
        <div className={styles.stack}>
          <span className={styles.eyebrow}>Migration hazards</span>
          <ul className={local.list}>
            {hazards.map((h, idx) => (
              <li key={`${h.kind}-${h.object}-${idx}`}>
                <Pill tone={h.severity === 'warning' ? 'warn' : h.severity === 'info' ? 'info' : 'bad'} plain>
                  {h.kind}
                </Pill>
                {h.object && <code className={styles.num}>{h.object}</code>}
                <span className={styles.muted}>{h.detail}</span>
                {h.suggestion && <span className={styles.muted}>({h.suggestion})</span>}
              </li>
            ))}
          </ul>
        </div>
      )}
      {invalidConstraints.length > 0 && (
        <div className={styles.stack} data-testid="invalid-constraints">
          <span className={styles.eyebrow}>Invalid constraints</span>
          <ul className={local.list}>
            {invalidConstraints.map((c, idx) => (
              <li key={`${c.schema}.${c.table}.${c.constraintName}-${idx}`}>
                <Pill tone="warn" plain>
                  not valid
                </Pill>
                <code className={styles.num}>
                  {c.schema ? `${c.schema}.` : ''}
                  {c.table}.{c.constraintName}
                </code>
              </li>
            ))}
          </ul>
        </div>
      )}
      {indexWarnings.map((w, idx) => (
        <div key={`${w.index}-${idx}`} className={cn(styles.notice, local.alert, styles.warn)} data-testid="index-warning">
          <strong>Non-concurrent index</strong>
          <code className={styles.num}>{w.index}</code>
          <span>blocks writes while it builds. Use CREATE INDEX CONCURRENTLY.</span>
        </div>
      ))}
      {postgrestDiff.length > 0 && (
        <div className={styles.stack}>
          <span className={styles.eyebrow}>PostgREST API diff</span>
          <div className={local.diffGrid}>
            {postgrestDiff.map((c, idx) => (
              <DiffCard key={`${c.kind}-${c.object}-${idx}`} change={c} />
            ))}
          </div>
        </div>
      )}
    </div>
  )
}

export const DiffResults = ({ diff }: { diff: DiffResponse }) => {
  const changes = diff.changes ?? []
  const warnings = diff.postgrestWarnings ?? []
  const deltas = diff.dataDeltas ?? []
  const sql = diff.migrationSQL || diff.sql || ''

  return (
    <div className={styles.stack} data-testid="diff-results">
      {warnings.length > 0 && (
        <div className={styles.stack}>
          <span className={styles.eyebrow}>PostgREST warnings</span>
          <div className={local.diffGrid}>
            {warnings.map((w, idx) => (
              <DiffCard
                key={`${w.code}-${w.object}-${idx}`}
                change={{
                  kind: w.severity === 'breaking' ? 'removed' : 'changed',
                  object: w.object,
                  detail: w.message,
                  breaking: w.severity === 'breaking',
                }}
              />
            ))}
          </div>
        </div>
      )}
      {changes.length > 0 && (
        <div className={styles.stack}>
          <span className={styles.eyebrow}>Schema changes</span>
          <div className={local.diffGrid}>
            {changes.map((c, idx) => (
              <DiffCard key={`${c.kind}-${c.object}-${idx}`} change={c} />
            ))}
          </div>
        </div>
      )}
      {deltas.length > 0 && (
        <div className={styles.stack}>
          <span className={styles.eyebrow}>Data deltas</span>
          <table className={styles.table}>
            <thead>
              <tr>
                <th>Table</th>
                <th className={styles.right}>Source rows</th>
                <th className={styles.right}>Target rows</th>
                <th className={styles.right}>Delta</th>
              </tr>
            </thead>
            <tbody>
              {deltas.map((d) => (
                <tr key={`${d.schema}.${d.table}`}>
                  <td>
                    <code className={styles.num}>
                      {d.schema ? `${d.schema}.` : ''}
                      {d.table}
                    </code>
                  </td>
                  <td className={cn(styles.num, styles.right)}>{d.sourceRows.toLocaleString()}</td>
                  <td className={cn(styles.num, styles.right)}>{d.targetRows.toLocaleString()}</td>
                  <td className={cn(styles.num, styles.right)}>
                    {d.rowDelta >= 0 ? `+${d.rowDelta.toLocaleString()}` : d.rowDelta.toLocaleString()}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {sql && <CodeBlock title="Generated migration SQL" code={sql} />}
      {!sql && changes.length === 0 && warnings.length === 0 && deltas.length === 0 && (
        <div className={styles.notice}>No schema or data differences detected.</div>
      )}
    </div>
  )
}

type DiffMode = 'clones' | 'branches'

const DIFF_MODES: { value: DiffMode; label: string }[] = [
  { value: 'clones', label: 'Clone / Checkpoint' },
  { value: 'branches', label: 'Branch to Branch' },
]

export const Verdicts = () => {
  const { client, clone, clones, demoMode, setDemoMode } = useStudio()
  const [sql, setSql] = useState(DEFAULT_SQL)
  const [result, setResult] = useState<VerifyResult | null>(null)
  const [source, setSource] = useState<Source | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [running, setRunning] = useState(false)

  const [diffMode, setDiffMode] = useState<DiffMode>('clones')
  const [branches, setBranches] = useState<string[]>([])
  const [sourceBranch, setSourceBranch] = useState('main')
  const [targetBranch, setTargetBranch] = useState('')
  const [targetCloneId, setTargetCloneId] = useState('')
  const [checkpointName, setCheckpointName] = useState('')
  const [includeData, setIncludeData] = useState(false)
  const [diffResult, setDiffResult] = useState<DiffResponse | null>(null)
  const [diffSource, setDiffSource] = useState<Source | null>(null)
  const [diffError, setDiffError] = useState<string | null>(null)
  const [diffRunning, setDiffRunning] = useState(false)

  const generationRef = useRef(0)
  const diffGenRef = useRef(0)
  const canRun = Boolean(clone && sql.trim() && !running)
  const canAnalyze = Boolean(sql.trim() && !running)

  useEffect(() => {
    generationRef.current += 1
    setRunning(false)
    setError(null)
    setResult(null)
    setSource(null)
  }, [clone?.id, demoMode])

  useEffect(() => {
    const other = clones.find((c) => c.id !== clone?.id)
    setTargetCloneId((prev) => (prev && clones.some((c) => c.id === prev) && prev !== clone?.id ? prev : other?.id ?? ''))
  }, [clones, clone?.id])

  useEffect(() => {
    client.listBranches({ demo: demoMode }).then((r) => {
      const names = r.data ? Object.keys(r.data as BranchMap) : []
      setBranches(names)
      if (names.length > 0 && !names.includes(sourceBranch)) setSourceBranch(names[0])
      if (names.length > 1 && !targetBranch) setTargetBranch(names[1])
    })
  }, [client, demoMode])

  const run = async () => {
    if (!clone || !canRun) return
    const gen = generationRef.current
    setRunning(true)
    setError(null)
    const r = await client.verifyMigration(clone.id, sql, { demo: demoMode })
    if (generationRef.current !== gen) return
    setRunning(false)
    setSource(r.source)
    setError(r.error)
    setResult(r.data)
  }

  const runAnalyze = async () => {
    if (!canAnalyze) return
    const gen = generationRef.current
    setRunning(true)
    setError(null)
    const r = await client.analyzeMigration(sql, { demo: demoMode })
    if (generationRef.current !== gen) return
    setRunning(false)
    setSource(r.source)
    setError(r.error)
    setResult(r.data)
  }

  const canDiff =
    diffMode === 'branches'
      ? Boolean(sourceBranch.trim() && targetBranch.trim() && !diffRunning)
      : Boolean(clone && (targetCloneId || checkpointName.trim()) && !diffRunning)

  const runDiff = async () => {
    if (!canDiff) return
    const gen = diffGenRef.current + 1
    diffGenRef.current = gen
    setDiffRunning(true)
    setDiffError(null)

    const req =
      diffMode === 'branches'
        ? {
            sourceBranch: sourceBranch.trim(),
            targetBranch: targetBranch.trim(),
            includeData,
            includePostgREST: true,
          }
        : checkpointName.trim()
          ? {
              sourceCloneId: clone?.id,
              checkpointName: checkpointName.trim(),
              includeData,
              includePostgREST: true,
            }
          : {
              sourceCloneId: clone?.id,
              targetCloneId,
              includeData,
              includePostgREST: true,
            }

    const r = await client.getDiff(req, { demo: demoMode })
    if (diffGenRef.current !== gen) return
    setDiffRunning(false)
    setDiffSource(r.source)
    setDiffError(r.error)
    setDiffResult(r.data)
  }

  return (
    <div className={styles.stack}>
      <div className={styles.split}>
        <Card
          eyebrow="Migration Verdicts"
          title="Verify a migration"
          description="Runs the migration on a throwaway clone and measures locks, rewrites and API changes — or statically analyze SQL with no clone."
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
            <button type="button" className={btn()} onClick={runAnalyze} disabled={!canAnalyze}>
              Analyze SQL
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
            <div className={styles.notice}>Paste migration SQL and run verify or static analyze.</div>
          )}
        </Card>
      </div>

      <Card
        eyebrow="Schema & Data Diff"
        title="Schema & data diff"
        description="Compare branches, two clones, or a clone against a checkpoint via POST /diff."
        actions={
          <div className={styles.row}>
            <Segmented label="Diff mode" value={diffMode} options={DIFF_MODES} onChange={setDiffMode} />
            {diffSource && <SourceBadge source={diffSource} />}
          </div>
        }
      >
        <div className={styles.row}>
          {diffMode === 'clones' ? (
            <>
              <label className={styles.label}>
                Target clone
                <select
                  className={styles.select}
                  aria-label="Target clone"
                  value={targetCloneId}
                  onChange={(e) => setTargetCloneId(e.target.value)}
                  disabled={clones.length < 2}
                >
                  {clones.filter((c) => c.id !== clone?.id).length === 0 && <option value="">No other clone</option>}
                  {clones
                    .filter((c) => c.id !== clone?.id)
                    .map((c) => (
                      <option key={c.id} value={c.id}>
                        {c.id}
                        {c.branch ? ` · ${c.branch}` : ''}
                      </option>
                    ))}
                </select>
              </label>
              <label className={styles.label}>
                Or checkpoint name
                <input
                  className={styles.input}
                  aria-label="Diff checkpoint"
                  placeholder="before-migration"
                  value={checkpointName}
                  onChange={(e) => setCheckpointName(e.target.value)}
                />
              </label>
            </>
          ) : (
            <>
              <label className={styles.label}>
                Source branch
                <input
                  className={styles.input}
                  aria-label="Source branch"
                  list="studio-diff-branches"
                  value={sourceBranch}
                  onChange={(e) => setSourceBranch(e.target.value)}
                  placeholder="main"
                />
              </label>
              <label className={styles.label}>
                Target branch
                <input
                  className={styles.input}
                  aria-label="Target branch"
                  list="studio-diff-branches"
                  value={targetBranch}
                  onChange={(e) => setTargetBranch(e.target.value)}
                  placeholder="feature/rls"
                />
              </label>
              <datalist id="studio-diff-branches">
                {branches.map((b) => (
                  <option key={b} value={b} />
                ))}
              </datalist>
            </>
          )}
          <label className={styles.row}>
            <input type="checkbox" checked={includeData} onChange={(e) => setIncludeData(e.target.checked)} />
            <span>Include data deltas</span>
          </label>
          <button type="button" className={btn('primary')} onClick={runDiff} disabled={!canDiff}>
            {diffRunning ? 'Diffing…' : 'Run diff'}
          </button>
        </div>
        <ErrorNotice error={diffError} onTryDemo={!demoMode ? () => setDemoMode(true) : undefined} />
        {diffResult && <DiffResults diff={diffResult} />}
      </Card>
    </div>
  )
}
