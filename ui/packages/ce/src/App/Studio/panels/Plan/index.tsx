import { useEffect, useMemo, useRef, useState } from 'react'
import copyToClipboard from 'copy-to-clipboard'

import { ExplainPass, explainQuery, PassMode, Source } from 'api/v5/client'
import { useStudio } from 'App/Studio/context'
import { buildPgprismPayload, parsePlan, PGPRISM_URL, planToText, PlanSummary } from 'App/Studio/lib/plan'
import { btn, Card, CodeBlock, CopyButton, ErrorNotice, isSubmitShortcut, Segmented, SourceBadge } from 'App/Studio/components'
import { CloneSelect } from 'App/Studio/components/CloneSelect'

import { Breakdown, Flamegraph, PlanTotals, PlanTree } from './PlanViews'

import styles from '../../styles.module.scss'

const PASSES: { value: PassMode; label: string }[] = [
  { value: 'cold', label: 'Cold' },
  { value: 'warm', label: 'Warm' },
  { value: 'both', label: 'Cold + warm' },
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
  const { clone, demoMode, setDemoMode } = useStudio()
  const [sql, setSql] = useState(DEFAULT_SQL)
  const [passes, setPasses] = useState<PassMode>('both')
  const [claimsInput, setClaimsInput] = useState('')
  const [result, setResult] = useState<ExplainPass[]>([])
  const [active, setActive] = useState<'cold' | 'warm'>('cold')
  const [source, setSource] = useState<Source | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [running, setRunning] = useState(false)
  const [selectedId, setSelectedId] = useState<string | null>(null)
  const [pgprismCopied, setPgprismCopied] = useState(false)
  const generationRef = useRef(0)
  const pgprismTimerRef = useRef<number | null>(null)

  const claims = parseClaims(claimsInput)
  const pass = result.find((p) => p.name === active) ?? result[0]
  const parsed = useMemo(() => safeParse(pass), [pass])
  const canRun = Boolean(clone && sql.trim() && !claims.error && !running)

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
    setSource(null)
    setSelectedId(null)
    setPgprismCopied(false)
  }, [clone?.id, demoMode])

  const openInPgprism = () => {
    if (!pass) return
    const payload = buildPgprismPayload(pass.plan, sql)
    copyToClipboard(payload.planJson)
    setPgprismCopied(true)
    if (pgprismTimerRef.current !== null) window.clearTimeout(pgprismTimerRef.current)
    pgprismTimerRef.current = window.setTimeout(() => setPgprismCopied(false), 1800)
  }

  const run = async () => {
    if (!clone || !canRun) return
    const gen = generationRef.current
    setRunning(true)
    setError(null)
    const r = await explainQuery({ cloneId: clone.id, sql, passes, rlsClaims: claims.claims }, { demo: demoMode })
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

  return (
    <div className={styles.stack}>
      <Card
        eyebrow="E1 · E4 · E6"
        title="Buffers-first plan"
        description="EXPLAIN (ANALYZE, BUFFERS) on a thin clone. Read pages first, then time — or open in Console / pgprism.dev."
        actions={source && <SourceBadge source={source} />}
      >
        <div className={styles.row}>
          <CloneSelect />
          <label className={styles.label}>
            Passes
            <Segmented label="Cache passes" value={passes} options={PASSES} onChange={setPasses} />
          </label>
        </div>
        <textarea
          className={styles.textarea}
          aria-label="SQL"
          spellCheck={false}
          value={sql}
          onChange={(e) => setSql(e.target.value)}
          onKeyDown={(e) => isSubmitShortcut(e) && run()}
        />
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
        <ErrorNotice
          error={claims.error ?? error ?? parsed.error}
          onTryDemo={!claims.error && !parsed.error && error && !demoMode ? () => setDemoMode(true) : undefined}
        />
        <div className={styles.row}>
          <button type="button" className={btn('primary')} onClick={run} disabled={!canRun}>
            {running ? 'Running…' : 'Explain'}
          </button>
          <span className={styles.muted}>
            <span className={styles.kbd}>⌘</span> <span className={styles.kbd}>↵</span> to run
          </span>
        </div>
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
    </div>
  )
}
