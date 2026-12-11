import React, { useCallback, useEffect, useRef, useState } from 'react'
import cn from 'classnames'

import type { BranchMap, ProvenanceResponse, Source, SubcloneInfo } from '@postgres.ai/shared/v5/types'
import { relativeTime, stableDsn } from '@postgres.ai/shared/v5/lib/checkpoints'
import { formatBytes } from '@postgres.ai/shared/v5/lib/plan'

import { btn, Card, CopyButton, ErrorNotice, Pill, SourceBadge } from '../components'
import { CloneSelect } from '../components/CloneSelect'
import { useStudio } from '../context'
import styles from '../styles.module.scss'
import { Checkpoints } from './Checkpoints'

export const BranchesClones = () => {
  const { client, status, clones, clone, setCloneId, demoMode, reload } = useStudio()

  const [branches, setBranches] = useState<BranchMap>({})
  const [branchSource, setBranchSource] = useState<Source | null>(null)
  const [branchError, setBranchError] = useState<string | null>(null)

  const [subclones, setSubclones] = useState<SubcloneInfo[]>([])
  const [subSource, setSubSource] = useState<Source | null>(null)
  const [subError, setSubError] = useState<string | null>(null)
  const [subBusy, setSubBusy] = useState<string | null>(null)
  const [subName, setSubName] = useState('')
  const [subCount, setSubCount] = useState('1')
  const [subTemplate, setSubTemplate] = useState('')

  const [cloneBusyId, setCloneBusyId] = useState<string | null>(null)
  const [cloneError, setCloneError] = useState<string | null>(null)
  const [provenanceMap, setProvenanceMap] = useState<Record<string, ProvenanceResponse>>({})

  const branchGenRef = useRef(0)
  const subGenRef = useRef(0)

  const loadBranches = useCallback(() => {
    const gen = branchGenRef.current + 1
    branchGenRef.current = gen
    client.listBranches({ demo: demoMode }).then((r) => {
      if (branchGenRef.current !== gen) return
      setBranchSource(r.source)
      setBranchError(r.error)
      setBranches(r.data ?? {})
    })
  }, [client, demoMode])

  const loadSubclones = useCallback(() => {
    const gen = subGenRef.current + 1
    subGenRef.current = gen
    if (!clone) {
      setSubclones([])
      setSubSource(null)
      setSubError(null)
      return
    }
    client.listSubclones(clone.id, { demo: demoMode }).then((r) => {
      if (subGenRef.current !== gen) return
      setSubSource(r.source)
      setSubError(r.error)
      setSubclones(r.data ?? [])
    })
  }, [client, clone, demoMode])

  useEffect(() => {
    setBranches({})
    setBranchError(null)
    setCloneError(null)
    loadBranches()
  }, [loadBranches])

  useEffect(loadSubclones, [loadSubclones])

  // Load provenance badges for active clones when available.
  useEffect(() => {
    if (clones.length === 0) {
      setProvenanceMap((prev) => (Object.keys(prev).length === 0 ? prev : {}))
      return
    }
    let active = true
    setProvenanceMap((prev) => (Object.keys(prev).length === 0 ? prev : {}))
    Promise.all(
      clones.slice(0, 8).map(async (c) => {
        const res = await client.getProvenance(c.id, { demo: demoMode })
        return [c.id, res.data] as const
      }),
    ).then((pairs) => {
      if (!active) return
      const next: Record<string, ProvenanceResponse> = {}
      pairs.forEach(([id, data]) => {
        if (data) next[id] = data
      })
      setProvenanceMap(next)
    })
    return () => {
      active = false
    }
  }, [client, clones, demoMode])

  const onResetClone = async (id: string) => {
    setCloneBusyId(id)
    setCloneError(null)
    const r = await client.resetClone(id, true, { demo: demoMode })
    setCloneBusyId(null)
    if (r.error) {
      setCloneError(r.error)
    } else {
      reload()
    }
  }

  const onToggleProtection = async (id: string, currentlyProtected: boolean) => {
    setCloneBusyId(id)
    setCloneError(null)
    const r = await client.toggleCloneProtection(id, !currentlyProtected, { demo: demoMode })
    setCloneBusyId(null)
    if (r.error) {
      setCloneError(r.error)
    } else {
      reload()
    }
  }

  const onCreateSubclones = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!clone || subBusy) return
    setSubBusy('create')
    setSubError(null)
    const trimmedName = subName.trim()
    const countNum = Math.max(1, parseInt(subCount, 10) || 1)
    const req = trimmedName
      ? { name: trimmedName, ...(subTemplate.trim() ? { templateDb: subTemplate.trim() } : {}) }
      : { count: countNum, ...(subTemplate.trim() ? { templateDb: subTemplate.trim() } : {}) }
    const r = await client.createSubclones(clone.id, req, { demo: demoMode })
    setSubBusy(null)
    setSubSource(r.source)
    if (r.error) {
      setSubError(r.error)
      return
    }
    setSubName('')
    loadSubclones()
  }

  const onResetSubclone = async (dbName: string) => {
    if (!clone || subBusy) return
    setSubBusy(dbName)
    setSubError(null)
    const r = await client.resetSubclone(clone.id, dbName, { demo: demoMode })
    setSubBusy(null)
    if (r.error) setSubError(r.error)
    else loadSubclones()
  }

  const onDeleteSubclone = async (dbName: string) => {
    if (!clone || subBusy) return
    setSubBusy(dbName)
    setSubError(null)
    const r = await client.deleteSubclone(clone.id, dbName, { demo: demoMode })
    setSubBusy(null)
    if (r.error) setSubError(r.error)
    else setSubclones((prev) => prev.filter((s) => s.name !== dbName))
  }

  const branchEntries = Object.entries(branches)
  const capabilities = status?.data?.capabilities ?? []
  const hasPg18Cap =
    capabilities.some((c) => (c.key === 'pg19' || c.key === 'subclones') && c.enabled) ||
    subclones.length > 0

  const subclonesContent = (
    <>
      <form className={styles.row} onSubmit={onCreateSubclones}>
        <label className={styles.label}>
          Named subclone (optional)
          <input
            className={styles.input}
            aria-label="Subclone name"
            placeholder="e.g. test_worker_1"
            value={subName}
            onChange={(e) => setSubName(e.target.value)}
            disabled={!clone || subBusy !== null}
          />
        </label>
        <label className={styles.label}>
          Batch count
          <input
            className={styles.input}
            style={{ width: 84 }}
            type="number"
            min={1}
            max={64}
            aria-label="Subclone count"
            value={subCount}
            onChange={(e) => setSubCount(e.target.value)}
            disabled={!clone || Boolean(subName.trim()) || subBusy !== null}
          />
        </label>
        <label className={styles.label}>
          Template DB (optional)
          <input
            className={styles.input}
            aria-label="Template database"
            placeholder={clone?.db.dbName || 'postgres'}
            value={subTemplate}
            onChange={(e) => setSubTemplate(e.target.value)}
            disabled={!clone || subBusy !== null}
          />
        </label>
        <button
          type="submit"
          className={btn('primary')}
          style={{ alignSelf: 'flex-end' }}
          disabled={!clone || subBusy !== null}
        >
          {subBusy === 'create' ? 'Creating…' : 'Create subclones'}
        </button>
      </form>

      <ErrorNotice error={subError} />

      {subclones.length === 0 && !subError ? (
        <div className={styles.notice}>No subclones inside {clone?.id ?? 'the selected clone'} yet.</div>
      ) : (
        <div className={styles.tableWrap}>
          <table className={styles.table} aria-label="subclones list">
            <thead>
              <tr>
                <th>Database</th>
                <th>Template</th>
                <th>DSN</th>
                <th>Status</th>
                <th>Created</th>
                <th className={styles.right}>Actions</th>
              </tr>
            </thead>
            <tbody>
              {subclones.map((sc) => (
                <tr key={sc.name}>
                  <td>
                    <strong>{sc.name}</strong>
                  </td>
                  <td className={cn(styles.num, styles.muted)}>{sc.templateDb}</td>
                  <td>
                    <code className={styles.monoWrap} title={sc.dsn}>
                      {sc.dsn}
                    </code>
                  </td>
                  <td>
                    <Pill tone={sc.status === 'ready' ? 'ok' : 'neutral'}>{sc.status || 'ready'}</Pill>
                  </td>
                  <td className={cn(styles.num, styles.muted)}>{relativeTime(sc.createdAt)}</td>
                  <td className={styles.right}>
                    <div className={styles.row} style={{ justifyContent: 'flex-end' }}>
                      <span className={styles.copyGroup}>
                        <CopyButton text={sc.dsn} label="Copy DSN" />
                      </span>
                      <button
                        type="button"
                        className={btn(undefined, 'small')}
                        disabled={subBusy !== null}
                        onClick={() => onResetSubclone(sc.name)}
                        aria-label={`Reset subclone ${sc.name}`}
                      >
                        Reset
                      </button>
                      <button
                        type="button"
                        className={btn('danger', 'small')}
                        disabled={subBusy !== null}
                        onClick={() => onDeleteSubclone(sc.name)}
                        aria-label={`Delete subclone ${sc.name}`}
                      >
                        Delete
                      </button>
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  )

  return (
    <div className={styles.stack}>
      <div className={styles.split}>
        <Card
          title="Branches"
          description="Copy-on-write database branches tracked by this engine."
          actions={branchSource && <SourceBadge source={branchSource} />}
        >
          <ErrorNotice error={branchError} />
          {branchEntries.length === 0 && !branchError ? (
            <div className={styles.notice}>No branches reported by the engine.</div>
          ) : (
            <div className={styles.tableWrap}>
              <table className={cn(styles.table, styles.tableFixed)} aria-label="branches">
                <colgroup>
                  <col style={{ width: '24%' }} />
                  <col style={{ width: '60%' }} />
                  <col style={{ width: '16%' }} />
                </colgroup>
                <thead>
                  <tr>
                    <th>Branch</th>
                    <th>Head snapshot</th>
                    <th className={styles.right}>Clones</th>
                  </tr>
                </thead>
                <tbody>
                  {branchEntries.map(([name, headSnap]) => {
                    const branchClones = clones.filter((c) => c.branch === name)
                    return (
                      <tr key={name}>
                        <td>
                          <strong className={styles.monoWrap}>{name}</strong>
                        </td>
                        <td>
                          <code className={styles.monoWrap} title={headSnap || undefined}>
                            {headSnap || '—'}
                          </code>
                        </td>
                        <td className={cn(styles.right, styles.num)}>{branchClones.length}</td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </div>
          )}
        </Card>

        <Card
          title="Thin clones"
          description="Copy DSN, toggle protection, inspect provenance, or reset."
        >
          <ErrorNotice error={cloneError} />
          {clones.length === 0 ? (
            <div className={styles.notice}>No active clones. Create one via npx pgai or the Clones tab.</div>
          ) : (
            <div className={styles.tableWrap}>
              <table className={styles.table} aria-label="clones overview">
                <thead>
                  <tr>
                    <th>Clone</th>
                    <th>Status</th>
                    <th className={styles.right}>Actions</th>
                  </tr>
                </thead>
                <tbody>
                  {clones.map((c) => {
                    const dsn = stableDsn(c)
                    const prov = provenanceMap[c.id]?.provenance
                    const isProtected = Boolean(c.protected)
                    return (
                      <tr key={c.id}>
                        <td>
                          <div className={styles.row}>
                            <button
                              type="button"
                              className={btn(c.id === clone?.id ? 'primary' : undefined, 'small')}
                              onClick={() => setCloneId(c.id)}
                              aria-label={`Select clone ${c.id}`}
                            >
                              {c.id}
                            </button>
                            {c.branch && <Pill tone="neutral" plain>{c.branch}</Pill>}
                            {isProtected && <Pill tone="info">protected</Pill>}
                          </div>
                          <div className={cn(styles.muted, styles.monoWrap)} style={{ marginTop: 4 }} title={dsn}>
                            {dsn}
                            {c.metadata?.cloneDiffSize ? ` · diff ${formatBytes(c.metadata.cloneDiffSize)}` : ''}
                          </div>
                        </td>
                        <td>
                          <div className={styles.row}>
                            <Pill tone={c.status.code === 'OK' ? 'ok' : 'warn'}>{c.status.code}</Pill>
                            {prov && (
                              <Pill
                                tone={prov.masked ? 'ok' : 'warn'}
                                title={prov.maskingPolicySha ? `policy_sha: ${prov.maskingPolicySha}` : 'Unmasked or unstamped'}
                              >
                                {prov.masked ? 'masked' : 'unmasked'}
                                {prov.maskingPolicySha ? ` · ${prov.maskingPolicySha.slice(0, 8)}` : ''}
                              </Pill>
                            )}
                          </div>
                        </td>
                        <td className={styles.right}>
                          <div className={styles.row} style={{ justifyContent: 'flex-end' }}>
                            <span className={styles.copyGroup}>
                              <CopyButton text={dsn} label="Copy DSN" />
                            </span>
                            <button
                              type="button"
                              className={btn(undefined, 'small')}
                              disabled={cloneBusyId === c.id}
                              onClick={() => onResetClone(c.id)}
                            >
                              Reset
                            </button>
                            <button
                              type="button"
                              className={btn(undefined, 'small')}
                              disabled={cloneBusyId === c.id}
                              onClick={() => onToggleProtection(c.id, isProtected)}
                            >
                              {isProtected ? 'Unprotect' : 'Protect'}
                            </button>
                          </div>
                        </td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </div>
          )}
        </Card>
      </div>

      <Checkpoints />

      {hasPg18Cap ? (
        <Card
          title="PG18 logical subclones"
          description="Copy-on-write subclone databases inside a Postgres 18+ clone."
          actions={
            <div className={styles.row}>
              <CloneSelect inline label="Parent clone" />
              {subSource && <SourceBadge source={subSource} />}
            </div>
          }
        >
          {subclonesContent}
        </Card>
      ) : (
        <details className={styles.disclosure}>
          <summary>
            <span>PG18 logical subclones</span>
            <span className={styles.muted}>Optional · Postgres 18+</span>
          </summary>
          <div className={styles.disclosureBody}>
            <div className={styles.row}>
              <CloneSelect inline label="Parent clone" />
              {subSource && <SourceBadge source={subSource} />}
            </div>
            {subclonesContent}
          </div>
        </details>
      )}
    </div>
  )
}
