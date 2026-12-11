import React, { useEffect, useRef, useState } from 'react'
import cn from 'classnames'

import type { Source } from '@postgres.ai/shared/v5/types'
import {
  Checkpoint,
  latencyPill,
  normalizeLabel,
  relativeTime,
  RewindResult,
  sameDsnEndpoint,
  sortTimeline,
  stableDsn,
} from '@postgres.ai/shared/v5/lib/checkpoints'

import { btn, Card, CodeBlock, ErrorNotice, Pill, SourceBadge } from '../components'
import { CloneSelect } from '../components/CloneSelect'
import { useStudio } from '../context'
import styles from '../styles.module.scss'
import local from './Checkpoints.module.scss'

type TimelineProps = {
  checkpoints: Checkpoint[]
  headId: string | null
  busyId: string | null
  busyAction?: 'rewind' | 'delete' | null
  onRewind: (id: string) => void
  onDelete?: (id: string) => void
}

export const CheckpointTimeline = ({
  checkpoints,
  headId,
  busyId,
  busyAction = 'rewind',
  onRewind,
  onDelete,
}: TimelineProps) => {
  if (checkpoints.length === 0) return <div className={styles.notice}>No savepoints yet. Create one before a risky step.</div>
  return (
    <ol className={local.timeline} aria-label="savepoint timeline">
      {sortTimeline(checkpoints).map((cp) => {
        const display = cp.label || cp.name || cp.id
        const isRewinding = busyId === cp.id && busyAction !== 'delete'
        const isDeleting = busyId === cp.id && busyAction === 'delete'
        return (
          <li key={cp.id} className={cn(local.item, cp.id === headId && local.head)}>
            <span className={local.dot} aria-hidden />
            <div className={local.body}>
              <div className={styles.row}>
                <strong className={local.title}>{display}</strong>
                {cp.id === headId && <Pill tone="info">current</Pill>}
              </div>
              {cp.message && cp.message !== display && <span className={styles.muted}>{cp.message}</span>}
              <span className={cn(styles.muted, styles.num)} title={cp.createdAt}>
                {relativeTime(cp.createdAt)}
              </span>
            </div>
            <div className={local.actions}>
              <button
                type="button"
                className={btn(undefined, 'small')}
                onClick={() => onRewind(cp.id)}
                disabled={busyId !== null}
                aria-label={`Rewind to ${display}`}
              >
                {isRewinding ? 'Rewinding…' : 'Rewind'}
              </button>
              {onDelete && (
                <button
                  type="button"
                  className={btn('danger', 'small')}
                  onClick={() => onDelete(cp.id)}
                  disabled={busyId !== null}
                  aria-label={`Delete ${display}`}
                >
                  {isDeleting ? 'Deleting…' : 'Delete'}
                </button>
              )}
            </div>
          </li>
        )
      })}
    </ol>
  )
}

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

export type CheckpointsProps = {
  fixedCloneId?: string
  hideCloneSelect?: boolean
  hideConnectionCard?: boolean
}

export const Checkpoints = ({
  fixedCloneId,
  hideCloneSelect = false,
  hideConnectionCard = false,
}: CheckpointsProps = {}) => {
  const { client, clone: selectedClone, clones, demoMode, setDemoMode } = useStudio()
  const clone = fixedCloneId
    ? clones.find((c) => c.id === fixedCloneId) ??
      (selectedClone?.id === fixedCloneId ? selectedClone : null)
    : selectedClone
  const [items, setItems] = useState<Checkpoint[]>([])
  const [source, setSource] = useState<Source | null>(null)
  const [label, setLabel] = useState('')
  const [creating, setCreating] = useState(false)
  const [busyId, setBusyId] = useState<string | null>(null)
  const [busyAction, setBusyAction] = useState<'rewind' | 'delete' | null>(null)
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
    setBusyAction(null)
    setCreating(false)
    setError(null)
    if (!clone) {
      setItems([])
      setSource(null)
      return
    }

    client.listCheckpoints(clone.id, { demo: demoMode }).then((r) => {
      if (generationRef.current !== gen || activeCloneIdRef.current !== clone.id) return
      setItems(r.data ?? [])
      setSource(r.source)
      setError(r.error)
    })
  }, [client, clone, demoMode])

  const onCreate = async () => {
    const clean = normalizeLabel(label)
    if (!clone || !clean || creating) return
    const targetCloneId = clone.id
    const gen = generationRef.current
    setCreating(true)
    setError(null)
    const r = await client.createCheckpoint(targetCloneId, clean, { demo: demoMode })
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
    setBusyAction('rewind')
    setError(null)
    const r = await client.rewindCheckpoint(targetClone, checkpointId, { demo: demoMode })
    if (generationRef.current !== gen || activeCloneIdRef.current !== targetClone.id) return
    setBusyId(null)
    setBusyAction(null)
    setSource(r.source)
    setError(r.error)
    setRewind(r.data)
  }

  const onDelete = async (checkpointId: string) => {
    if (!clone || busyId !== null) return
    const targetCloneId = clone.id
    const gen = generationRef.current
    setBusyId(checkpointId)
    setBusyAction('delete')
    setError(null)
    const r = await client.deleteCheckpoint(targetCloneId, checkpointId, { demo: demoMode })
    if (generationRef.current !== gen || activeCloneIdRef.current !== targetCloneId) return
    setBusyId(null)
    setBusyAction(null)
    setSource(r.source)
    setError(r.error)
    if (r.error === null) {
      setItems((prev) => prev.filter((c) => c.id !== checkpointId))
      setRewind((prev) => (prev?.checkpointId === checkpointId ? null : prev))
    }
  }

  const headId = rewind?.checkpointId ?? sortTimeline(items).at(-1)?.id ?? null

  const savepointsCard = (
    <Card
      eyebrow="Savepoints · Rewind"
      title="Savepoints"
      description="Save the clone state in place. Rewind swaps data under the same DSN."
      actions={source && <SourceBadge source={source} />}
    >
      {!hideCloneSelect && !fixedCloneId && (
        <div className={styles.row}>
          <CloneSelect />
        </div>
      )}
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
          aria-label="Savepoint label"
          value={label}
          onChange={(e) => setLabel(e.target.value)}
          disabled={!clone || creating}
        />
        <button type="submit" className={btn('primary')} disabled={!clone || !normalizeLabel(label) || creating}>
          {creating ? 'Creating…' : 'Create savepoint'}
        </button>
      </form>
      <ErrorNotice error={error} onTryDemo={!demoMode ? () => setDemoMode(true) : undefined} />
      <CheckpointTimeline
        checkpoints={items}
        headId={headId}
        busyId={busyId}
        busyAction={busyAction}
        onRewind={onRewind}
        onDelete={onDelete}
      />
      {hideConnectionCard && clone && rewind && (
        <RewindSummary result={rewind} expectedDsn={stableDsn(clone)} />
      )}
    </Card>
  )

  if (hideConnectionCard) {
    return savepointsCard
  }

  return (
    <div className={styles.split}>
      {savepointsCard}
      <Card title="Connection" description="Host, port and user stay fixed for the life of the clone.">
        {clone ? <CodeBlock title={`${clone.id} · DSN`} code={stableDsn(clone)} /> : <div className={styles.notice}>Pick a clone.</div>}
        {clone && rewind && <RewindSummary result={rewind} expectedDsn={stableDsn(clone)} />}
      </Card>
    </div>
  )
}
