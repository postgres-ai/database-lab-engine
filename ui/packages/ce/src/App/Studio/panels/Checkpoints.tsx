import { useEffect, useRef, useState } from 'react'
import cn from 'classnames'

import { createCheckpoint, deleteCheckpoint, listCheckpoints, rewindCheckpoint, Source } from 'api/v5/client'
import { useStudio } from 'App/Studio/context'
import {
  Checkpoint,
  latencyPill,
  normalizeLabel,
  relativeTime,
  RewindResult,
  sameDsnEndpoint,
  sortTimeline,
  stableDsn,
} from 'App/Studio/lib/checkpoints'
import { btn, Card, CodeBlock, ErrorNotice, Pill, SourceBadge } from 'App/Studio/components'
import { CloneSelect } from 'App/Studio/components/CloneSelect'

import styles from '../styles.module.scss'
import local from './Checkpoints.module.scss'

type TimelineProps = {
  checkpoints: Checkpoint[]
  headId: string | null
  busyId: string | null
  onRewind: (id: string) => void
  onDelete?: (id: string) => void
}

export const CheckpointTimeline = ({ checkpoints, headId, busyId, onRewind, onDelete }: TimelineProps) => {
  if (checkpoints.length === 0) return <div className={styles.notice}>No checkpoints yet. Create one before a risky step.</div>
  return (
    <ol className={local.timeline} aria-label="checkpoint timeline">
      {sortTimeline(checkpoints).map((cp) => {
        const display = cp.label || cp.name || cp.id
        return (
          <li key={cp.id} className={cn(local.item, cp.id === headId && local.head)}>
            <span className={local.dot} aria-hidden />
            <div className={local.body}>
              <div className={styles.row}>
                <strong>{display}</strong>
                {cp.id === headId && <Pill tone="info">current</Pill>}
              </div>
              {cp.message && cp.message !== display && <span className={styles.muted}>{cp.message}</span>}
              <span className={cn(styles.muted, styles.num)} title={cp.createdAt}>
                {relativeTime(cp.createdAt)}
              </span>
            </div>
            <div className={styles.row}>
              <button
                type="button"
                className={btn(undefined, 'small')}
                onClick={() => onRewind(cp.id)}
                disabled={busyId !== null}
                aria-label={`Rewind to ${display}`}
              >
                {busyId === cp.id ? 'Rewinding…' : 'Rewind'}
              </button>
              {onDelete && (
                <button
                  type="button"
                  className={btn(undefined, 'small')}
                  onClick={() => onDelete(cp.id)}
                  disabled={busyId !== null}
                  aria-label={`Delete ${display}`}
                >
                  Delete
                </button>
              )}
            </div>
          </li>
        )
      })}
    </ol>
  )
}

// RewindSummary confirms the agent's DSN survived the rewind; a changed DSN is called out loudly
// because every connected agent would silently keep talking to the old endpoint.
export const RewindSummary = ({ result, expectedDsn }: { result: RewindResult; expectedDsn: string }) => {
  const latency = latencyPill(result.durationMs)
  const preserved = sameDsnEndpoint(result.dsn, expectedDsn)
  return (
    <div className={styles.stack} data-testid="rewind-summary">
      <div className={styles.row}>
        <Pill tone={latency.subSecond ? 'ok' : 'warn'} testId="rewind-latency">
          {latency.subSecond ? 'sub-second' : 'slow'} · {latency.text}
        </Pill>
        <Pill tone={preserved ? 'ok' : 'bad'} testId="rewind-dsn">
          {preserved ? 'DSN preserved' : 'DSN changed'}
        </Pill>
        {preserved && <span className={styles.muted}>Connected agents keep working without a reconnect.</span>}
      </div>
      {!preserved && <CodeBlock title="new DSN: update agent configs" code={result.dsn} />}
    </div>
  )
}

export const Checkpoints = () => {
  const { clone, demoMode, setDemoMode } = useStudio()
  const [items, setItems] = useState<Checkpoint[]>([])
  const [source, setSource] = useState<Source | null>(null)
  const [label, setLabel] = useState('')
  const [creating, setCreating] = useState(false)
  const [busyId, setBusyId] = useState<string | null>(null)
  const [rewind, setRewind] = useState<RewindResult | null>(null)
  const [error, setError] = useState<string | null>(null)
  const activeCloneIdRef = useRef<string | null>(null)
  const generationRef = useRef(0)

  useEffect(() => {
    const nextId = clone?.id ?? null
    activeCloneIdRef.current = nextId
    generationRef.current += 1
    const gen = generationRef.current

    setRewind(null)
    setBusyId(null)
    setCreating(false)
    setError(null)
    if (!clone) {
      setItems([])
      setSource(null)
      return
    }

    listCheckpoints(clone.id, { demo: demoMode }).then((r) => {
      if (generationRef.current !== gen || activeCloneIdRef.current !== clone.id) return
      setItems(r.data ?? [])
      setSource(r.source)
      setError(r.error)
    })
  }, [clone, demoMode])

  const onCreate = async () => {
    const clean = normalizeLabel(label)
    if (!clone || !clean || creating) return
    const targetCloneId = clone.id
    const gen = generationRef.current
    setCreating(true)
    setError(null)
    const r = await createCheckpoint(targetCloneId, clean, { demo: demoMode })
    if (generationRef.current !== gen || activeCloneIdRef.current !== targetCloneId) return
    setCreating(false)
    setSource(r.source)
    setError(r.error)
    if (!r.data) return
    const created = r.data
    setItems((prev) => [...prev.filter((c) => c.id !== created.id), created])
    setLabel('')
  }

  const onRewind = async (checkpointId: string) => {
    if (!clone || busyId !== null) return
    const targetClone = clone
    const gen = generationRef.current
    setBusyId(checkpointId)
    setError(null)
    const r = await rewindCheckpoint(targetClone, checkpointId, { demo: demoMode })
    if (generationRef.current !== gen || activeCloneIdRef.current !== targetClone.id) return
    setBusyId(null)
    setSource(r.source)
    setError(r.error)
    setRewind(r.data)
  }

  const onDelete = async (checkpointId: string) => {
    if (!clone || busyId !== null) return
    const targetCloneId = clone.id
    const gen = generationRef.current
    setBusyId(checkpointId)
    setError(null)
    const r = await deleteCheckpoint(targetCloneId, checkpointId, { demo: demoMode })
    if (generationRef.current !== gen || activeCloneIdRef.current !== targetCloneId) return
    setBusyId(null)
    setSource(r.source)
    setError(r.error)
    if (r.error === null) {
      setItems((prev) => prev.filter((c) => c.id !== checkpointId))
      setRewind((prev) => (prev?.checkpointId === checkpointId ? null : prev))
    }
  }

  const headId = rewind?.checkpointId ?? sortTimeline(items).at(-1)?.id ?? null

  return (
    <div className={styles.split}>
      <Card
        eyebrow="G1"
        title="Checkpoints"
        description="Snapshot the clone in place. Rewind swaps data under the same DSN."
        actions={source && <SourceBadge source={source} />}
      >
        <div className={styles.row}>
          <CloneSelect />
        </div>
        <form
          className={styles.row}
          onSubmit={(e) => {
            e.preventDefault()
            onCreate()
          }}
        >
          <input
            className={styles.input}
            style={{ flex: 1 }}
            placeholder="Name, e.g. before-migration"
            aria-label="Checkpoint label"
            value={label}
            onChange={(e) => setLabel(e.target.value)}
            disabled={!clone || creating}
          />
          <button type="submit" className={btn('primary')} disabled={!clone || !normalizeLabel(label) || creating}>
            {creating ? 'Creating…' : 'Create checkpoint'}
          </button>
        </form>
        <ErrorNotice error={error} onTryDemo={!demoMode ? () => setDemoMode(true) : undefined} />
        <CheckpointTimeline checkpoints={items} headId={headId} busyId={busyId} onRewind={onRewind} onDelete={onDelete} />
      </Card>
      <Card title="Connection" description="Host, port and user stay fixed for the life of the clone.">
        {clone ? <CodeBlock title={`${clone.id} · DSN`} code={stableDsn(clone)} /> : <div className={styles.notice}>Pick a clone.</div>}
        {clone && rewind && <RewindSummary result={rewind} expectedDsn={stableDsn(clone)} />}
      </Card>
    </div>
  )
}
