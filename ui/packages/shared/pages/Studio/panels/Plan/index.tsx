import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import cn from 'classnames'
import copyToClipboard from 'copy-to-clipboard'

import type {
  ExplainPass,
  JoeExecResponse,
  JoeHistoryEntry,
  JoePlanResponse,
  JoeResetResponse,
  JoeSession,
  PassMode,
  Source,
} from '@postgres.ai/shared/v5/types'
import { relativeTime } from '@postgres.ai/shared/v5/lib/checkpoints'
import { buildPgprismPayload, formatMs, parsePlan, PGPRISM_URL, PlanSummary, planToText } from '@postgres.ai/shared/v5/lib/plan'

import {
  btn,
  Card,
  CodeBlock,
  CopyButton,
  ErrorNotice,
  isSubmitShortcut,
  Pill,
  Segmented,
  SourceBadge,
} from '../../components'
import { CloneSelect } from '../../components/CloneSelect'
import { useStudio } from '../../context'
import styles from '../../styles.module.scss'
import { Breakdown, Flamegraph, PlanTotals, PlanTree } from './PlanViews'

const PASSES: { value: PassMode; label: string }[] = [
  { value: 'cold', label: 'Cold' },
  { value: 'warm', label: 'Warm' },
  { value: 'both', label: 'Cold + warm' },
]

type JoeMode = 'explain' | 'plan' | 'exec' | 'history'

const JOE_MODES: { value: JoeMode; label: string }[] = [
  { value: 'explain', label: 'Analyze' },
  { value: 'plan', label: 'Plan only' },
  { value: 'exec', label: 'Exec DDL/DML' },
  { value: 'history', label: 'History' },
]

const DEFAULT_SQL = `select o.id, o.total, u.email
from orders o
join users u on u.id = o.user_id
where o.status = 'pending'
order by o.created_at desc
limit 50;`

export const parseClaims = (input: string): { claims?: Record<string, unknown>; error: string | null } => {
  if (!input.trim()) return { error: null }
  try {
    const parsed = JSON.parse(input)
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) return { error: 'claims must be a JSON object' }
    return { claims: parsed, error: null }
  } catch {
    return { error: 'claims are not valid JSON' }
  }
}

const safeParse = (pass: ExplainPass | undefined): { summary: PlanSummary | null; error: string | null } => {
  if (!pass) return { summary: null, error: null }
  try {
    return { summary: parsePlan(pass.plan), error: null }
  } catch (e) {
    return { summary: null, error: e instanceof Error ? e.message : 'cannot read plan' }
  }
}

export const PlanVisualizer = () => {
  const { client, clone, demoMode, setDemoMode } = useStudio()

  // Sessions state
  const [sessions, setSessions] = useState<JoeSession[]>([])
  const [activeSessionId, setActiveSessionId] = useState<string | null>(null)
  const [newSessionName, setNewSessionName] = useState('')
  const [newSessionBranch, setNewSessionBranch] = useState('')
  const [switchBranchInput, setSwitchBranchInput] = useState('')
  const [sessionBusy, setSessionBusy] = useState(false)
  const [sessionError, setSessionError] = useState<string | null>(null)

  // Query & execution state
  const [mode, setMode] = useState<JoeMode>('explain')
  const [sql, setSql] = useState(DEFAULT_SQL)
  const [passes, setPasses] = useState<PassMode>('both')
  const [claimsInput, setClaimsInput] = useState('')
  const [result, setResult] = useState<ExplainPass[]>([])
  const [active, setActive] = useState<'cold' | 'warm'>('cold')
  const [planResult, setPlanResult] = useState<JoePlanResponse | null>(null)
  const [execResult, setExecResult] = useState<JoeExecResponse | null>(null)
  const [resetResult, setResetResult] = useState<JoeResetResponse | null>(null)
  const [historyEntries, setHistoryEntries] = useState<JoeHistoryEntry[]>([])
  const [historyFilter, setHistoryFilter] = useState('')
  const [source, setSource] = useState<Source | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [running, setRunning] = useState(false)
  const [selectedId, setSelectedId] = useState<string | null>(null)
  const [pgprismCopied, setPgprismCopied] = useState(false)

  const generationRef = useRef(0)
  const sessionsGenRef = useRef(0)
  const historyGenRef = useRef(0)
  const pgprismTimerRef = useRef<number | null>(null)

  const activeSession = sessions.find((s) => s.id === activeSessionId) ?? null
  const targetCloneId = activeSession?.clone_id || clone?.id || ''

  const claims = parseClaims(claimsInput)
  const pass = result.find((p) => p.name === active) ?? result[0]
  const parsed = useMemo(() => safeParse(pass), [pass])
  const canRun = Boolean((targetCloneId || activeSessionId) && sql.trim() && !claims.error && !running)

  const loadSessions = useCallback(() => {
    const gen = sessionsGenRef.current + 1
    sessionsGenRef.current = gen
    client.listJoeSessions({ demo: demoMode }).then((r) => {
      if (sessionsGenRef.current !== gen) return
      const list = r.data ?? []
      setSessions(list)
      setActiveSessionId((prev) => (prev && list.some((s) => s.id === prev) ? prev : null))
      setSessionError(r.error)
    })
  }, [client, demoMode])

  const loadHistory = useCallback(() => {
    const gen = historyGenRef.current + 1
    historyGenRef.current = gen
    client
      .getJoeHistory(
        {
          sessionId: activeSessionId || undefined,
          cloneId: activeSessionId ? undefined : targetCloneId || undefined,
          command: historyFilter || undefined,
          limit: 30,
        },
        { demo: demoMode },
      )
      .then((r) => {
        if (historyGenRef.current !== gen) return
        setHistoryEntries(r.data?.entries ?? [])
      })
  }, [client, activeSessionId, targetCloneId, historyFilter, demoMode])

  useEffect(() => {
    sessionsGenRef.current += 1
    setSessions([])
    setActiveSessionId(null)
    setSessionError(null)
    setHistoryEntries([])
    loadSessions()
  }, [loadSessions])

  useEffect(() => {
    if (mode === 'history') loadHistory()
  }, [mode, loadHistory])

  useEffect(
    () => () => {
      if (pgprismTimerRef.current !== null) window.clearTimeout(pgprismTimerRef.current)
    },
    [],
  )

  useEffect(() => {
    generationRef.current += 1
    setRunning(false)
    setError(null)
    setResult([])
    setPlanResult(null)
    setExecResult(null)
    setResetResult(null)
    setSource(null)
    setSelectedId(null)
    setPgprismCopied(false)
  }, [clone?.id, activeSessionId, demoMode])

  const onCreateSession = async (e: React.FormEvent) => {
    e.preventDefault()
    if (sessionBusy) return
    setSessionBusy(true)
    setSessionError(null)
    const req: { name?: string; clone_id?: string; branch?: string } = {}
    if (newSessionName.trim()) req.name = newSessionName.trim()
    if (newSessionBranch.trim()) {
      req.branch = newSessionBranch.trim()
    } else if (clone?.id) {
      req.clone_id = clone.id
    }
    const r = await client.createJoeSession(req, { demo: demoMode })
    setSessionBusy(false)
    if (r.error) {
      setSessionError(r.error)
      return
    }
    if (r.data) {
      setSessions((prev) => [r.data, ...prev.filter((s) => s.id !== r.data.id)])
      setActiveSessionId(r.data.id)
      setNewSessionName('')
      setNewSessionBranch('')
    }
  }

  const onSwitchSessionBranch = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!activeSession || !switchBranchInput.trim() || sessionBusy) return
    setSessionBusy(true)
    setSessionError(null)
    const r = await client.updateJoeSession(activeSession.id, { branch: switchBranchInput.trim() }, { demo: demoMode })
    setSessionBusy(false)
    if (r.error) {
      setSessionError(r.error)
      return
    }
    if (r.data) {
      setSessions((prev) => prev.map((s) => (s.id === r.data.id ? r.data : s)))
      setSwitchBranchInput('')
    }
  }

  const onDeleteSession = async (sessionId: string) => {
    if (sessionBusy) return
    setSessionBusy(true)
    setSessionError(null)
    const r = await client.deleteJoeSession(sessionId, { demo: demoMode })
    setSessionBusy(false)
    if (r.error) {
      setSessionError(r.error)
      return
    }
    setSessions((prev) => prev.filter((s) => s.id !== sessionId))
    if (activeSessionId === sessionId) setActiveSessionId(null)
  }

  const openInPgprism = () => {
    if (!pass) return
    const payload = buildPgprismPayload(pass.plan, sql)
    copyToClipboard(payload.planJson)
    setPgprismCopied(true)
    if (pgprismTimerRef.current !== null) window.clearTimeout(pgprismTimerRef.current)
    pgprismTimerRef.current = window.setTimeout(() => setPgprismCopied(false), 1800)
  }

  const runExplain = async () => {
    if (!canRun) return
    const gen = generationRef.current
    setRunning(true)
    setError(null)
    setPlanResult(null)
    setExecResult(null)
    const r = await client.explainQuery(
      {
        cloneId: activeSessionId ? undefined : targetCloneId,
        sessionId: activeSessionId || undefined,
        sql,
        passes,
        rlsClaims: claims.claims,
      },
      { demo: demoMode },
    )
    if (generationRef.current !== gen) return
    setRunning(false)
    setSource(r.source)
    setError(r.error)
    setResult(r.data?.passes ?? [])
    const defaultActive =
      passes === 'warm'
        ? r.data?.passes.find((p) => p.name === 'warm')?.name ?? r.data?.passes[0]?.name ?? 'cold'
        : r.data?.passes[0]?.name ?? 'cold'
    setActive(defaultActive)
    setSelectedId(null)
  }

  const runPlanOnly = async () => {
    if (!canRun) return
    const gen = generationRef.current
    setRunning(true)
    setError(null)
    setResult([])
    setExecResult(null)
    const r = await client.planQuery(
      {
        cloneId: activeSessionId ? undefined : targetCloneId,
        sessionId: activeSessionId || undefined,
        sql,
        rlsClaims: claims.claims,
      },
      { demo: demoMode },
    )
    if (generationRef.current !== gen) return
    setRunning(false)
    setSource(r.source)
    setError(r.error)
    setPlanResult(r.data)
  }

  const runExec = async () => {
    if (!canRun) return
    const gen = generationRef.current
    setRunning(true)
    setError(null)
    setResult([])
    setPlanResult(null)
    const r = await client.execQuery(
      {
        cloneId: activeSessionId ? undefined : targetCloneId,
        sessionId: activeSessionId || undefined,
        sql,
      },
      { demo: demoMode },
    )
    if (generationRef.current !== gen) return
    setRunning(false)
    setSource(r.source)
    setError(r.error)
    setExecResult(r.data)
  }

  const runReset = async () => {
    if ((!targetCloneId && !activeSessionId) || running) return
    const gen = generationRef.current
    setRunning(true)
    setError(null)
    const r = await client.resetJoe(
      {
        cloneId: activeSessionId ? undefined : targetCloneId,
        sessionId: activeSessionId || undefined,
        latest: true,
      },
      { demo: demoMode },
    )
    if (generationRef.current !== gen) return
    setRunning(false)
    setSource(r.source)
    setError(r.error)
    setResetResult(r.data)
  }

  const runActiveMode = () => {
    if (mode === 'plan') return runPlanOnly()
    if (mode === 'exec') return runExec()
    return runExplain()
  }

  return (
    <div className={styles.sidebarLayout}>
      <Card
        eyebrow="Joe Sessions"
        title="Sessions"
        description="Per-user experimentation sessions that persist and follow branches."
      >
        <div className={styles.stack}>
          <button
            type="button"
            className={cn(styles.listItem, activeSessionId === null && styles.listItemActive)}
            onClick={() => setActiveSessionId(null)}
          >
            <strong>Direct clone mode</strong>
            <span className={cn(styles.muted, styles.num)}>{clone?.id ?? 'Pick a clone'}</span>
          </button>

          {sessions.map((s) => (
            <div
              key={s.id}
              className={cn(styles.listItem, activeSessionId === s.id && styles.listItemActive)}
              role="button"
              tabIndex={0}
              onClick={() => setActiveSessionId(s.id)}
              onKeyDown={(e) => (e.key === 'Enter' || e.key === ' ') && setActiveSessionId(s.id)}
              data-testid={`joe-session-${s.id}`}
            >
              <div className={styles.row}>
                <strong>{s.name || s.id}</strong>
                <span className={styles.spacer} />
                <button
                  type="button"
                  className={btn(undefined, 'small')}
                  aria-label={`Delete session ${s.name || s.id}`}
                  onClick={(e) => {
                    e.stopPropagation()
                    onDeleteSession(s.id)
                  }}
                >
                  ×
                </button>
              </div>
              <div className={styles.row}>
                <Pill tone="neutral" plain>
                  {s.branch || s.clone_id}
                </Pill>
                <span className={cn(styles.muted, styles.num)}>{s.history_count} runs</span>
              </div>
            </div>
          ))}
        </div>

        <hr className={styles.divider} />

        <form className={styles.stack} onSubmit={onCreateSession}>
          <span className={styles.eyebrow}>New session</span>
          <input
            className={styles.input}
            aria-label="New session name"
            placeholder="Session name (optional)"
            value={newSessionName}
            onChange={(e) => setNewSessionName(e.target.value)}
            disabled={sessionBusy}
          />
          <input
            className={styles.input}
            aria-label="New session branch"
            placeholder="Branch (or leave blank for current clone)"
            value={newSessionBranch}
            onChange={(e) => setNewSessionBranch(e.target.value)}
            disabled={sessionBusy}
          />
          <button type="submit" className={btn('primary', 'small')} disabled={sessionBusy}>
            {sessionBusy ? 'Creating…' : 'Create session'}
          </button>
        </form>

        {activeSession && (
          <>
            <hr className={styles.divider} />
            <form className={styles.stack} onSubmit={onSwitchSessionBranch}>
              <span className={styles.eyebrow}>Switch session branch</span>
              <input
                className={styles.input}
                aria-label="Switch session branch"
                placeholder="e.g. feature/rls"
                value={switchBranchInput}
                onChange={(e) => setSwitchBranchInput(e.target.value)}
                disabled={sessionBusy}
              />
              <button type="submit" className={btn(undefined, 'small')} disabled={sessionBusy || !switchBranchInput.trim()}>
                Follow branch
              </button>
            </form>
          </>
        )}

        <ErrorNotice error={sessionError} />
      </Card>

      <div className={styles.stack}>
        <Card
          eyebrow="Embedded Joe · Buffers-first"
          title="Buffers-first plan"
          description="EXPLAIN (ANALYZE, BUFFERS), plan-only, DDL/DML experimentation, clone reset, and query history."
          actions={
            <div className={styles.row}>
              <Segmented label="Joe mode" value={mode} options={JOE_MODES} onChange={setMode} />
              {source && <SourceBadge source={source} />}
            </div>
          }
        >
          {mode !== 'history' ? (
            <>
              <div className={styles.row}>
                {!activeSession ? (
                  <CloneSelect />
                ) : (
                  <Pill tone="info" plain>
                    session <span className={styles.num}>{activeSession.name || activeSession.id}</span> · clone{' '}
                    <span className={styles.num}>{activeSession.clone_id}</span>
                  </Pill>
                )}
                {mode === 'explain' && (
                  <label className={styles.label}>
                    Passes
                    <Segmented label="Cache passes" value={passes} options={PASSES} onChange={setPasses} />
                  </label>
                )}
                <span className={styles.spacer} />
                <button
                  type="button"
                  className={btn(undefined, 'small')}
                  onClick={runReset}
                  disabled={running || (!targetCloneId && !activeSessionId)}
                >
                  Reset clone
                </button>
              </div>
              <textarea
                className={styles.textarea}
                aria-label="SQL"
                spellCheck={false}
                value={sql}
                onChange={(e) => setSql(e.target.value)}
                onKeyDown={(e) => isSubmitShortcut(e) && runActiveMode()}
              />
              {(mode === 'explain' || mode === 'plan') && (
                <label className={styles.label}>
                  Supabase RLS JWT claims (optional)
                  <input
                    className={styles.input}
                    placeholder='{"role": "authenticated", "sub": "…"}'
                    value={claimsInput}
                    onChange={(e) => setClaimsInput(e.target.value)}
                    spellCheck={false}
                  />
                </label>
              )}
              <ErrorNotice
                error={claims.error ?? error ?? parsed.error}
                onTryDemo={!claims.error && !parsed.error && error && !demoMode ? () => setDemoMode(true) : undefined}
              />
              {resetResult && (
                <div className={cn(styles.notice, styles.okNotice)} role="status">
                  Clone <code className={styles.num}>{resetResult.clone_id}</code> reset ({resetResult.status}).
                </div>
              )}
              <div className={styles.row}>
                <button type="button" className={btn('primary')} onClick={runActiveMode} disabled={!canRun}>
                  {running
                    ? 'Running…'
                    : mode === 'plan'
                      ? 'Plan'
                      : mode === 'exec'
                        ? 'Execute SQL'
                        : 'Explain'}
                </button>
                <span className={styles.muted}>
                  <span className={styles.kbd}>⌘</span> <span className={styles.kbd}>↵</span> to run
                </span>
              </div>
            </>
          ) : (
            <div className={styles.stack}>
              <div className={styles.row}>
                <label className={styles.label}>
                  Command filter
                  <select
                    className={styles.select}
                    aria-label="History command filter"
                    value={historyFilter}
                    onChange={(e) => setHistoryFilter(e.target.value)}
                  >
                    <option value="">All commands</option>
                    <option value="explain">explain</option>
                    <option value="plan">plan</option>
                    <option value="exec">exec</option>
                    <option value="reset">reset</option>
                  </select>
                </label>
                <button type="button" className={btn(undefined, 'small')} style={{ alignSelf: 'flex-end' }} onClick={loadHistory}>
                  Refresh
                </button>
              </div>
              {historyEntries.length === 0 ? (
                <div className={styles.notice}>No Joe history entries recorded yet.</div>
              ) : (
                <table className={styles.table} aria-label="Joe history">
                  <thead>
                    <tr>
                      <th>Command</th>
                      <th>Query</th>
                      <th className={styles.right}>Duration</th>
                      <th className={styles.right}>When</th>
                      <th className={styles.right}>Action</th>
                    </tr>
                  </thead>
                  <tbody>
                    {historyEntries.map((entry) => (
                      <tr key={entry.id}>
                        <td>
                          <Pill tone={entry.command === 'exec' ? 'warn' : 'info'} plain>
                            {entry.command}
                          </Pill>
                        </td>
                        <td>
                          <code className={styles.num}>{(entry.query || '—').slice(0, 120)}</code>
                        </td>
                        <td className={cn(styles.num, styles.right)}>
                          {entry.duration_ms !== undefined ? formatMs(entry.duration_ms) : '—'}
                        </td>
                        <td className={cn(styles.num, styles.right, styles.muted)}>{relativeTime(entry.executed_at)}</td>
                        <td className={styles.right}>
                          {entry.query && (
                            <button
                              type="button"
                              className={btn(undefined, 'small')}
                              onClick={() => {
                                setSql(entry.query || '')
                                setMode(entry.command === 'exec' ? 'exec' : entry.command === 'plan' ? 'plan' : 'explain')
                              }}
                            >
                              Load
                            </button>
                          )}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              )}
            </div>
          )}
        </Card>

        {parsed.summary && pass && (
          <Card
            title="Plan"
            description="Local offline buffers-first view. For hosted visualization and sharing, open this plan in Console / pgprism.dev."
            actions={
              <div className={styles.row}>
                {result.length > 1 && (
                  <Segmented
                    label="Pass"
                    value={active}
                    options={result.map((p) => ({ value: p.name, label: p.name }))}
                    onChange={setActive}
                  />
                )}
                <span className={styles.copyGroup}>
                  <CopyButton text={planToText(parsed.summary)} label="Copy text" />
                  <CopyButton text={JSON.stringify(pass.plan, null, 2)} label="Copy JSON" />
                  <a
                    href={PGPRISM_URL}
                    target="_blank"
                    rel="noopener noreferrer"
                    onClick={openInPgprism}
                    title="Copies EXPLAIN JSON to clipboard and opens pgprism.dev"
                    data-testid="open-pgprism-link"
                  >
                    {pgprismCopied ? 'Copied · pgprism.dev ↗' : 'Open in pgprism.dev ↗'}
                  </a>
                </span>
              </div>
            }
          >
            <PlanTotals summary={parsed.summary} />
            <PlanTree summary={parsed.summary} selectedId={selectedId} onSelect={setSelectedId} />
            <div className={styles.split}>
              <Breakdown summary={parsed.summary} />
              <Flamegraph summary={parsed.summary} onSelect={setSelectedId} />
            </div>
          </Card>
        )}

        {!parsed.summary && pass?.planText && (
          <Card title="Plan" description="Text execution plan returned by Joe.">
            <CodeBlock title={`EXPLAIN (${pass.name})`} code={pass.planText} />
          </Card>
        )}

        {planResult && (
          <Card title="Estimated plan (no ANALYZE)" description="Returned by POST /joe/plan without executing the query.">
            <CodeBlock title={`EXPLAIN · ${planResult.clone_id}`} code={planResult.plan_text || JSON.stringify(planResult.plan_json, null, 2)} />
          </Card>
        )}

        {execResult && (
          <Card title="Execution result" description="DDL/DML statement executed on the thin clone via POST /joe/exec.">
            <div className={styles.row}>
              <Pill tone="ok">{execResult.status || 'OK'}</Pill>
              {execResult.command_tag && (
                <Pill tone="neutral" plain>
                  {execResult.command_tag}
                </Pill>
              )}
              <Pill tone="neutral" plain>
                duration <span className={styles.num}>{formatMs(execResult.duration_ms)}</span>
              </Pill>
              <Pill tone="neutral" plain>
                rows <span className={styles.num}>{execResult.rows_affected}</span>
              </Pill>
            </div>
          </Card>
        )}
      </div>
    </div>
  )
}
