import React, { useCallback, useEffect, useRef, useState } from 'react'
import cn from 'classnames'

import type {
  AbortReceiveResult,
  PullRemote,
  PullSyncResult,
  PushResult,
  SnapshotManifest,
  Source,
} from '@postgres.ai/shared/v5/types'
import { relativeTime } from '@postgres.ai/shared/v5/lib/checkpoints'
import { formatBytes, formatMs } from '@postgres.ai/shared/v5/lib/plan'

import { btn, Card, CodeBlock, ErrorNotice, Pill, SourceBadge } from '../components'
import { useStudio } from '../context'
import styles from '../styles.module.scss'

export const PullPush = () => {
  const { demoMode } = useStudio()
  return <PullPushPanel key={demoMode ? 'demo' : 'live'} />
}

const PullPushPanel = () => {
  const { client, demoMode, setDemoMode } = useStudio()

  const [remotes, setRemotes] = useState<PullRemote[]>([])
  const [remotesSource, setRemotesSource] = useState<Source | null>(null)
  const [remotesError, setRemotesError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)

  // Add remote form
  const [newName, setNewName] = useState('')
  const [newUrl, setNewUrl] = useState('')
  const [newTokenEnv, setNewTokenEnv] = useState('')

  // Manifest inspector
  const [branch, setBranch] = useState('main')
  const [manifest, setManifest] = useState<SnapshotManifest | null>(null)
  const [manifestSource, setManifestSource] = useState<Source | null>(null)
  const [manifestError, setManifestError] = useState<string | null>(null)
  const [selectedSnapshot, setSelectedSnapshot] = useState('')
  const manifestGeneration = useRef(0)

  // Sync / Push form
  const [selectedRemote, setSelectedRemote] = useState('')
  const [targetDataset, setTargetDataset] = useState('')
  const [requireMasked, setRequireMasked] = useState(true)
  const [resume, setResume] = useState(true)
  const [force, setForce] = useState(false)
  const [syncResult, setSyncResult] = useState<PullSyncResult | null>(null)
  const [pushResult, setPushResult] = useState<PushResult | null>(null)
  const [abortResult, setAbortResult] = useState<AbortReceiveResult | null>(null)
  const [opError, setOpError] = useState<string | null>(null)

  const tryDemo = !demoMode ? () => setDemoMode(true) : undefined

  const loadRemotes = useCallback(() => {
    client.listPullRemotes({ demo: demoMode }).then((r) => {
      setRemotesSource(r.source)
      setRemotesError(r.error)
      const list = r.data ?? []
      setRemotes(list)
      setSelectedRemote((prev) => (prev && list.some((rem) => rem.name === prev) ? prev : list[0]?.name ?? ''))
    })
  }, [client, demoMode])

  const loadManifest = useCallback(
    (targetBranch: string) => {
      const generation = ++manifestGeneration.current
      setManifest(null)
      setManifestSource(null)
      setManifestError(null)
      setSelectedSnapshot('')
      if (!targetBranch.trim()) return
      client.getPullManifest(targetBranch.trim(), { demo: demoMode }).then((r) => {
        if (generation !== manifestGeneration.current) return
        setManifestSource(r.source)
        setManifestError(r.error)
        setManifest(r.data)
        if (r.data?.snapshot_name) {
          setSelectedSnapshot(r.data.snapshot_name)
        }
      })
    },
    [client, demoMode],
  )

  useEffect(loadRemotes, [loadRemotes])
  useEffect(() => {
    loadManifest(branch)
  }, [loadManifest, branch])

  const onAddRemote = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!newName.trim() || !newUrl.trim() || busy) return
    setBusy(true)
    setRemotesError(null)
    const r = await client.addPullRemote(
      {
        name: newName.trim(),
        url: newUrl.trim(),
        ...(newTokenEnv.trim() ? { token_env: newTokenEnv.trim() } : {}),
      },
      { demo: demoMode },
    )
    setBusy(false)
    if (r.error) {
      setRemotesError(r.error)
      return
    }
    setNewName('')
    setNewUrl('')
    setNewTokenEnv('')
    loadRemotes()
  }

  const onDeleteRemote = async (name: string) => {
    if (busy) return
    setBusy(true)
    setRemotesError(null)
    const r = await client.deletePullRemote(name, { demo: demoMode })
    setBusy(false)
    if (r.error) setRemotesError(r.error)
    else loadRemotes()
  }

  const onPull = async (dryRun: boolean) => {
    if (!selectedRemote || !branch.trim() || busy) return
    setBusy(true)
    setOpError(null)
    setPushResult(null)
    setAbortResult(null)
    const r = await client.syncPull(
      {
        remote: selectedRemote,
        branch: branch.trim(),
        ...(targetDataset.trim() ? { target_dataset: targetDataset.trim() } : {}),
        require_masked: requireMasked,
        resume,
        force,
        dry_run: dryRun,
      },
      { demo: demoMode },
    )
    setBusy(false)
    if (r.error) setOpError(r.error)
    else setSyncResult(r.data)
  }

  const onPush = async (dryRun: boolean) => {
    if (!selectedRemote || !branch.trim() || busy) return
    setBusy(true)
    setOpError(null)
    setSyncResult(null)
    setAbortResult(null)
    const r = await client.pushPull(
      {
        remote: selectedRemote,
        branch: branch.trim(),
        ...(selectedSnapshot.trim() ? { snapshot: selectedSnapshot.trim() } : {}),
        ...(targetDataset.trim() ? { target_dataset: targetDataset.trim() } : {}),
        require_masked: requireMasked,
        force,
        dry_run: dryRun,
      },
      { demo: demoMode },
    )
    setBusy(false)
    if (r.error) setOpError(r.error)
    else setPushResult(r.data)
  }

  const onAbortReceive = async () => {
    if (busy) return
    setBusy(true)
    setOpError(null)
    const r = await client.abortPullReceive(targetDataset.trim() || undefined, { demo: demoMode })
    setBusy(false)
    if (r.error) setOpError(r.error)
    else setAbortResult(r.data)
  }

  return (
    <div className={styles.stack}>
      <div className={styles.split}>
        <Card
          title="Configured remotes"
          description="Cloud or peer DBLab engines for bidirectional ZFS send/receive."
          actions={remotesSource && <SourceBadge source={remotesSource} />}
        >
          <ErrorNotice error={remotesError} />
          {remotes.length === 0 ? (
            <div className={styles.notice}>No ZFS remotes configured yet.</div>
          ) : (
            <div className={styles.tableWrap}>
              <table className={styles.table} aria-label="pull remotes">
                <thead>
                  <tr>
                    <th>Name</th>
                    <th>URL</th>
                    <th>Token env</th>
                    <th className={styles.right}>Action</th>
                  </tr>
                </thead>
                <tbody>
                  {remotes.map((rem) => (
                    <tr key={rem.name}>
                      <td>
                        <strong>{rem.name}</strong>
                      </td>
                      <td>
                        <code className={styles.monoWrap}>{rem.url}</code>
                      </td>
                      <td className={cn(styles.num, styles.muted)}>{rem.token_env || '—'}</td>
                      <td className={styles.right}>
                        <button
                          type="button"
                          className={btn('danger', 'small')}
                          disabled={busy}
                          onClick={() => onDeleteRemote(rem.name)}
                          aria-label={`Remove remote ${rem.name}`}
                        >
                          Remove
                        </button>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}

          <hr className={styles.divider} />

          <form className={styles.stack} onSubmit={onAddRemote}>
            <span className={styles.eyebrow}>Add remote</span>
            <div className={styles.row}>
              <input
                className={styles.input}
                aria-label="Remote name"
                placeholder="Name (e.g. prod-masked)"
                value={newName}
                onChange={(e) => setNewName(e.target.value)}
              />
              <input
                className={styles.input}
                style={{ flex: 1 }}
                aria-label="Remote URL"
                placeholder="https://dblab.example.com:2345"
                value={newUrl}
                onChange={(e) => setNewUrl(e.target.value)}
              />
              <input
                className={styles.input}
                aria-label="Remote token env"
                placeholder="Token env var (optional)"
                value={newTokenEnv}
                onChange={(e) => setNewTokenEnv(e.target.value)}
              />
              <button type="submit" className={btn('primary')} disabled={busy || !newName.trim() || !newUrl.trim()}>
                Add remote
              </button>
            </div>
          </form>
        </Card>

        <Card
          eyebrow="Snapshot Manifest"
          title="Branch manifest & snapshots"
          description="Inspect local PG/glibc/ZFS compatibility, masking provenance, and available snapshots."
          actions={
            <div className={styles.row}>
              {manifestSource && <SourceBadge source={manifestSource} />}
              <input
                className={styles.input}
                style={{ width: 140 }}
                aria-label="Manifest branch"
                value={branch}
                onChange={(e) => setBranch(e.target.value)}
                placeholder="main"
              />
              <button type="button" className={btn(undefined, 'small')} onClick={() => loadManifest(branch)}>
                Load
              </button>
            </div>
          }
        >
          <ErrorNotice error={manifestError} onTryDemo={tryDemo} />
          {manifest && (
            <div className={styles.stack} data-testid="pull-manifest">
              <div className={styles.row}>
                <Pill tone="neutral" plain>
                  PG {manifest.pg_major}.{manifest.pg_minor}
                </Pill>
                <Pill tone="neutral" plain>
                  {manifest.arch}
                </Pill>
                <Pill tone="neutral" plain>
                  glibc {manifest.glibc_version || '—'}
                </Pill>
                <Pill tone={manifest.masked_only ? 'ok' : 'warn'}>
                  {manifest.masked_only ? 'masked_only' : 'unmasked allowed'}
                </Pill>
                {manifest.masking_policy_sha && (
                  <Pill tone="info" plain title={manifest.masking_policy_sha}>
                    policy_sha {manifest.masking_policy_sha.slice(0, 10)}
                  </Pill>
                )}
              </div>

              {(manifest.available_snapshots ?? []).length > 0 ? (
                <div className={styles.tableWrap}>
                  <table className={styles.table} aria-label="manifest snapshots">
                    <thead>
                      <tr>
                        <th>Pick</th>
                        <th>Snapshot</th>
                        <th>GUID</th>
                        <th className={styles.right}>Data state</th>
                      </tr>
                    </thead>
                    <tbody>
                      {(manifest.available_snapshots ?? []).map((snap) => (
                        <tr key={snap.guid}>
                          <td>
                            <input
                              type="radio"
                              name="pull-snapshot"
                              checked={selectedSnapshot === snap.snapshot_name}
                              onChange={() => setSelectedSnapshot(snap.snapshot_name)}
                              aria-label={`Select snapshot ${snap.snapshot_name}`}
                            />
                          </td>
                          <td>
                            <code className={styles.monoWrap} title={snap.snapshot_name}>
                              {snap.snapshot_name}
                            </code>
                          </td>
                          <td className={cn(styles.num, styles.muted)}>{snap.guid.slice(0, 12)}…</td>
                          <td className={cn(styles.num, styles.muted, styles.right)}>
                            {snap.data_state_at ? relativeTime(snap.data_state_at) : '—'}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              ) : (
                <div className={styles.notice}>
                  Head snapshot: <code className={styles.monoWrap}>{manifest.snapshot_name}</code>
                </div>
              )}
            </div>
          )}
        </Card>
      </div>

      <Card
        eyebrow="Bidirectional ZFS Sync"
        title="Pull, push & receive recovery"
        description="Pull snapshots from a remote, preview or push a local branch/snapshot, or abort a stuck receive."
      >
        <div className={styles.row}>
          <label className={styles.label}>
            Remote
            <select
              className={styles.select}
              aria-label="Sync remote"
              value={selectedRemote}
              onChange={(e) => setSelectedRemote(e.target.value)}
            >
              {remotes.length === 0 && <option value="">No remotes</option>}
              {remotes.map((r) => (
                <option key={r.name} value={r.name}>
                  {r.name}
                </option>
              ))}
            </select>
          </label>
          <label className={styles.label}>
            Target dataset (optional)
            <input
              className={styles.input}
              aria-label="Target dataset"
              placeholder="dblab_pool/received"
              value={targetDataset}
              onChange={(e) => setTargetDataset(e.target.value)}
            />
          </label>
          <label className={styles.row}>
            <input type="checkbox" checked={requireMasked} onChange={(e) => setRequireMasked(e.target.checked)} />
            <span>Require masked</span>
          </label>
          <label className={styles.row}>
            <input type="checkbox" checked={resume} onChange={(e) => setResume(e.target.checked)} />
            <span>Resume partial</span>
          </label>
          <label className={styles.row}>
            <input type="checkbox" checked={force} onChange={(e) => setForce(e.target.checked)} />
            <span>Force</span>
          </label>
        </div>

        <div className={styles.row}>
          <button type="button" className={btn('primary')} disabled={busy || !selectedRemote} onClick={() => onPull(false)}>
            Pull branch
          </button>
          <button type="button" className={btn()} disabled={busy || !selectedRemote} onClick={() => onPull(true)}>
            Dry-run pull
          </button>
          <button type="button" className={btn()} disabled={busy || !selectedRemote} onClick={() => onPush(true)}>
            Dry-run push plan
          </button>
          <button type="button" className={btn('primary')} disabled={busy || !selectedRemote} onClick={() => onPush(false)}>
            Push snapshot
          </button>
          <span className={styles.spacer} />
          <button type="button" className={btn('danger')} disabled={busy} onClick={onAbortReceive}>
            Abort stuck receive
          </button>
        </div>

        <ErrorNotice error={opError} onTryDemo={tryDemo} />

        {syncResult && (
          <div className={styles.subPanel} data-testid="pull-sync-result">
            <div className={styles.row}>
              <Pill tone="ok">pull {syncResult.mode}</Pill>
              <Pill tone="neutral" plain>
                {formatBytes(syncResult.bytes_transferred)} · {formatMs(syncResult.duration_ms)}
              </Pill>
              <code className={styles.num}>{syncResult.local_snapshot}</code>
            </div>
            <CodeBlock title="POST /pull/sync" code={JSON.stringify(syncResult, null, 2)} />
          </div>
        )}

        {pushResult && (
          <div className={styles.subPanel} data-testid="pull-push-result">
            <div className={styles.row}>
              <Pill tone={pushResult.compatible ? 'ok' : 'bad'}>
                {pushResult.dry_run ? 'push dry-run' : 'push'} · {pushResult.mode}
              </Pill>
              <Pill tone="neutral" plain>
                {formatBytes(pushResult.bytes_transferred)} · {formatMs(pushResult.duration_ms)}
              </Pill>
            </div>
            <CodeBlock title="POST /pull/push" code={JSON.stringify(pushResult, null, 2)} />
          </div>
        )}

        {abortResult && (
          <div className={cn(styles.notice, styles.okNotice)} role="status" data-testid="pull-abort-result">
            Aborted receive on <code className={styles.num}>{abortResult.target_dataset}</code>.
          </div>
        )}
      </Card>
    </div>
  )
}
