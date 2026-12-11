import React, { useCallback, useEffect, useRef, useState } from 'react'
import cn from 'classnames'

import type { Source, SubcloneInfo } from '@postgres.ai/shared/v5/types'
import { relativeTime } from '@postgres.ai/shared/v5/lib/checkpoints'
import {
  McpClient,
  mcpSnippet,
  McpSurface,
  quickCommands,
  worktreeCommands,
} from '@postgres.ai/shared/v5/lib/mcp'

import { btn, Card, CodeBlock, CopyButton, ErrorNotice, Pill, Segmented, SourceBadge } from '../../Studio/components'
import { useStudio } from '../../Studio/context'
import { CdcMasking } from '../../Studio/panels/CdcMasking'
import { Checkpoints } from '../../Studio/panels/Checkpoints'
import { PlanVisualizer } from '../../Studio/panels/Plan'
import { PullPush } from '../../Studio/panels/PullPush'
import { Governance } from '../../Studio/panels/Supabase'
import styles from '../../Studio/styles.module.scss'

const CLIENTS: { value: McpClient; label: string }[] = [
  { value: 'claude', label: 'Claude Code' },
  { value: 'cursor', label: 'Cursor' },
  { value: 'codex', label: 'Codex' },
  { value: 'antigravity', label: 'Antigravity' },
]

const SURFACES: { value: McpSurface; label: string }[] = [
  { value: 'all', label: '--surface all' },
  { value: 'dblab', label: '--surface dblab' },
]

export const V5Surface = ({
  theme = 'light',
  className,
  children,
  testId,
}: {
  theme?: 'light' | 'dark'
  className?: string
  children: React.ReactNode
  testId?: string
}) => (
  <div
    className={cn(styles.root, styles.inlineSurface, className)}
    data-theme={theme}
    data-testid={testId}
  >
    {children}
  </div>
)

export const OverviewConnectCard = ({ theme = 'light' }: { theme?: 'light' | 'dark' }) => {
  const { apiUrl, embedded, project } = useStudio()
  const [expanded, setExpanded] = useState(false)
  const [client, setClient] = useState<McpClient>('claude')
  const [surface, setSurface] = useState<McpSurface>('all')
  const [wtBranch, setWtBranch] = useState('feat/my-task')
  const [wtCloneId, setWtCloneId] = useState('wt-feat-my-task')

  const quickCli = embedded
    ? `npx pgai dblab status --project ${project?.trim() || '<your-project>'}`
    : `npx pgai dblab status --engine-url ${apiUrl}`

  const snippet = mcpSnippet(client, { apiUrl, surface, embedded, project })

  return (
    <V5Surface theme={theme} className={styles.inlineSection} testId="v5-overview-connect">
      <Card
        title="Connect with npx pgai"
        description="Manage branches, clones, savepoints, and SQL plans from your terminal or coding agent."
        actions={
          <button
            type="button"
            className={btn(undefined, 'small')}
            aria-expanded={expanded}
            onClick={() => setExpanded((prev) => !prev)}
            data-testid="v5-connect-explain-toggle"
          >
            {expanded ? 'Hide setup guide' : 'Explain / Setup guide'}
          </button>
        }
      >
        <div className={styles.row}>
          <code className={styles.monoWrap} style={{ flex: 1 }} data-testid="v5-quick-cli">
            {quickCli}
          </code>
          <span className={styles.copyGroup}>
            <CopyButton text={quickCli} label="Copy" />
          </span>
        </div>

        {expanded && (
          <div className={styles.stack} data-testid="v5-connect-setup-guide">
            <hr className={styles.divider} />

            <div className={styles.split}>
              <div className={styles.stack}>
                <div className={styles.row}>
                  <strong>MCP client config</strong>
                  <span className={styles.spacer} />
                  <Segmented label="MCP surface" value={surface} options={SURFACES} onChange={setSurface} />
                </div>
                <div className={styles.row}>
                  <Segmented label="MCP client" value={client} options={CLIENTS} onChange={setClient} />
                </div>
                <CodeBlock title={`${snippet.title} · ${snippet.file}`} code={snippet.body} />
              </div>

              <div className={styles.stack}>
                <strong>CLI quickstart</strong>
                <div className={styles.tableWrap}>
                  <table className={styles.table}>
                    <tbody>
                      {quickCommands({ apiUrl, surface, embedded, project }).map((c) => (
                        <tr key={c.label}>
                          <td className={styles.muted}>{c.label}</td>
                          <td>
                            <code className={styles.monoWrap}>{c.command}</code>
                          </td>
                          <td className={styles.right}>
                            <span className={styles.copyGroup}>
                              <CopyButton text={c.command} />
                            </span>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>

                <strong>Git worktree binding</strong>
                <div className={styles.row}>
                  <label className={styles.label} style={{ flex: 1 }}>
                    Branch name
                    <input
                      className={styles.input}
                      aria-label="Worktree branch name"
                      value={wtBranch}
                      onChange={(e) => setWtBranch(e.target.value)}
                      placeholder="feat/my-task"
                    />
                  </label>
                  <label className={styles.label} style={{ flex: 1 }}>
                    Clone ID
                    <input
                      className={styles.input}
                      aria-label="Worktree clone ID"
                      value={wtCloneId}
                      onChange={(e) => setWtCloneId(e.target.value)}
                      placeholder="wt-feat-my-task"
                    />
                  </label>
                </div>
                <div className={styles.tableWrap}>
                  <table className={styles.table}>
                    <tbody>
                      {worktreeCommands(wtBranch || 'feat/my-task', wtCloneId || 'wt-feat-my-task', {
                        embedded,
                        project,
                      }).map((c) => (
                        <tr key={c.label}>
                          <td className={styles.muted}>{c.label}</td>
                          <td>
                            <code className={styles.monoWrap}>{c.command}</code>
                          </td>
                          <td className={styles.right}>
                            <span className={styles.copyGroup}>
                              <CopyButton text={c.command} />
                            </span>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              </div>
            </div>
          </div>
        )}
      </Card>
    </V5Surface>
  )
}

export const SnapshotsTerminologyNote = ({ theme = 'light' }: { theme?: 'light' | 'dark' }) => (
  <V5Surface theme={theme} testId="v5-snapshots-note">
    <div className={styles.inlineNote}>
      Snapshots capture pool-level data states for creating branches and clones. For sub-second in-place rewind under
      the same DSN, use Savepoints inside a clone&apos;s detail page.
    </div>
  </V5Surface>
)

const EMPTY_CAPABILITIES: NonNullable<ReturnType<typeof useStudio>['status']>['data'] extends infer D
  ? D extends { capabilities?: infer C }
    ? NonNullable<C>
    : never
  : never = []

const SubclonesCollapsible = ({ fixedCloneId }: { fixedCloneId?: string } = {}) => {
  const { client, status, clone: selectedClone, clones, demoMode } = useStudio()
  const clone = fixedCloneId
    ? clones.find((c) => c.id === fixedCloneId) ??
      (selectedClone?.id === fixedCloneId ? selectedClone : null)
    : selectedClone
  const [subclones, setSubclones] = useState<SubcloneInfo[]>([])
  const [subSource, setSubSource] = useState<Source | null>(null)
  const [subError, setSubError] = useState<string | null>(null)
  const [subBusy, setSubBusy] = useState<string | null>(null)
  const [subName, setSubName] = useState('')
  const [subCount, setSubCount] = useState('1')
  const [subTemplate, setSubTemplate] = useState('')
  const subGenRef = useRef(0)

  const capabilities = status?.data?.capabilities ?? EMPTY_CAPABILITIES
  const hasSubcloneCap =
    capabilities.some((c) => (c.key === 'pg19' || c.key === 'subclones') && c.enabled) ||
    subclones.length > 0

  const loadSubclones = useCallback(() => {
    const gen = subGenRef.current + 1
    subGenRef.current = gen
    if (!clone || !capabilities.some((c) => (c.key === 'pg19' || c.key === 'subclones') && c.enabled)) {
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
  }, [client, clone, demoMode, capabilities])

  useEffect(loadSubclones, [loadSubclones])

  if (!hasSubcloneCap) return null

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

  return (
    <details className={styles.disclosure} data-testid="v5-pg18-subclones">
      <summary>
        <span>PG18 Subclones</span>
        <Pill tone="neutral" plain>
          {subclones.length} {subclones.length === 1 ? 'database' : 'databases'}
        </Pill>
        <span className={styles.spacer} />
        <span className={styles.muted} style={{ fontSize: 12, fontWeight: 400 }}>
          Optional · Postgres 18+
        </span>
        {subSource && <SourceBadge source={subSource} />}
      </summary>
      <div className={styles.disclosureBody}>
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
          <ul className={styles.subcloneList} aria-label="subclones list">
            {subclones.map((sc) => (
              <li key={sc.name} className={styles.subcloneRow}>
                <div className={styles.subcloneMeta}>
                  <div className={styles.row}>
                    <strong>{sc.name}</strong>
                    <Pill tone={sc.status === 'ready' ? 'ok' : 'neutral'}>{sc.status || 'ready'}</Pill>
                    <span className={cn(styles.num, styles.muted)}>
                      {sc.templateDb} · {relativeTime(sc.createdAt)}
                    </span>
                  </div>
                  <code className={styles.monoWrap} title={sc.dsn}>
                    {sc.dsn}
                  </code>
                </div>
                <div className={styles.subcloneActions}>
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
              </li>
            ))}
          </ul>
        )}
      </div>
    </details>
  )
}

export const ClonesV5Section = ({
  theme = 'light',
  cloneId,
  className,
}: {
  theme?: 'light' | 'dark'
  cloneId?: string
  className?: string
}) => (
  <V5Surface theme={theme} className={cn(styles.inlineSection, className)} testId="v5-clone-savepoints">
    <div className={styles.stack}>
      <Checkpoints
        fixedCloneId={cloneId}
        hideCloneSelect={Boolean(cloneId)}
        hideConnectionCard={Boolean(cloneId)}
      />
      <SubclonesCollapsible fixedCloneId={cloneId} />
    </div>
  </V5Surface>
)

export const SqlPlansPanel = ({ theme = 'light' }: { theme?: 'light' | 'dark' }) => (
  <V5Surface theme={theme} testId="v5-sql-plans-panel">
    <PlanVisualizer />
  </V5Surface>
)

export const CdcMaskingPanel = ({ theme = 'light' }: { theme?: 'light' | 'dark' }) => (
  <V5Surface theme={theme} testId="v5-cdc-masking-panel">
    <CdcMasking />
  </V5Surface>
)

export const SyncGovernancePanel = ({ theme = 'light' }: { theme?: 'light' | 'dark' }) => (
  <V5Surface theme={theme} testId="v5-sync-governance-panel">
    <div className={styles.stack}>
      <PullPush />
      <Governance />
    </div>
  </V5Surface>
)
