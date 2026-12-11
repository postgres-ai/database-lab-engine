import React, { useEffect, useState } from 'react'
import cn from 'classnames'
import { NavLink, Redirect, Route, Switch, useHistory } from 'react-router-dom'

import type { V5ApiTransport } from '@postgres.ai/shared/v5/transport'
import { stableDsn } from '@postgres.ai/shared/v5/lib/checkpoints'

import { btn, Card, CopyButton, ErrorNotice, Pill, Segmented, SourceBadge, StatCard } from './components'
import { CloneSelect } from './components/CloneSelect'
import { StudioProvider, useStudio } from './context'
import { AgentConnect } from './panels/AgentConnect'
import { BranchesClones } from './panels/BranchesClones'
import { CdcMasking } from './panels/CdcMasking'
import { PlanVisualizer } from './panels/Plan'
import { PullPush } from './panels/PullPush'
import { Governance } from './panels/Supabase'
import { Verdicts } from './panels/Verdicts'
import styles from './styles.module.scss'

export type PrimaryPanelId = 'connect' | 'branches' | 'sql' | 'cdc' | 'sync'

export type LegacyPanelId = 'checkpoints' | 'plan' | 'verdicts' | 'pull' | 'supabase'

export type PanelId = PrimaryPanelId | LegacyPanelId

type SqlView = 'joe' | 'verify'
type SyncView = 'pull' | 'governance'

const SQL_VIEWS: { value: SqlView; label: string }[] = [
  { value: 'joe', label: 'Joe (SQL & Plans)' },
  { value: 'verify', label: 'Verify & Diff' },
]

const SYNC_VIEWS: { value: SyncView; label: string }[] = [
  { value: 'pull', label: 'ZFS Pull / Push' },
  { value: 'governance', label: 'Governance' },
]

const SqlAndVerify = ({ initialView = 'joe' }: { initialView?: SqlView }) => {
  const [view, setView] = useState<SqlView>(initialView)
  useEffect(() => setView(initialView), [initialView])

  return (
    <div className={styles.stack}>
      <div className={styles.sectionBar}>
        <Segmented label="SQL and verification view" value={view} options={SQL_VIEWS} onChange={setView} />
      </div>
      {view === 'joe' ? <PlanVisualizer /> : <Verdicts />}
    </div>
  )
}

const SyncAndGovernance = ({ initialView = 'pull' }: { initialView?: SyncView }) => {
  const [view, setView] = useState<SyncView>(initialView)
  useEffect(() => setView(initialView), [initialView])

  return (
    <div className={styles.stack}>
      <div className={styles.sectionBar}>
        <Segmented label="Sync and governance view" value={view} options={SYNC_VIEWS} onChange={setView} />
      </div>
      {view === 'pull' ? <PullPush /> : <Governance />}
    </div>
  )
}

type PanelDef = { id: PrimaryPanelId; title: string; summary: string; tags: string; render: () => JSX.Element }

export const PANELS: PanelDef[] = [
  {
    id: 'connect',
    title: 'Connect',
    summary: 'MCP setup, npx pgai CLI, and git worktree bindings',
    tags: 'MCP · CLI',
    render: () => <AgentConnect />,
  },
  {
    id: 'branches',
    title: 'Branches & Clones',
    summary: 'Branches, thin clones, checkpoints, and PG18 subclones',
    tags: 'Clones',
    render: () => <BranchesClones />,
  },
  {
    id: 'sql',
    title: 'SQL & Verify',
    summary: 'Joe SQL plans, execution, migration verification, and diff',
    tags: 'SQL · Verify',
    render: () => <SqlAndVerify />,
  },
  {
    id: 'cdc',
    title: 'CDC & Masking',
    summary: 'Logical CDC lag, PII quarantine queue, and masking YAML',
    tags: 'CDC · PII',
    render: () => <CdcMasking />,
  },
  {
    id: 'sync',
    title: 'Sync & Governance',
    summary: 'Bidirectional ZFS pull/push, quotas, policy, and provenance',
    tags: 'Sync · Gov',
    render: () => <SyncAndGovernance />,
  },
]

const resolveInitialTarget = (
  panel: 'overview' | PanelId,
): { tab: 'overview' | PrimaryPanelId; sqlView: SqlView; syncView: SyncView } => {
  switch (panel) {
    case 'connect':
      return { tab: 'connect', sqlView: 'joe', syncView: 'pull' }
    case 'branches':
    case 'checkpoints':
      return { tab: 'branches', sqlView: 'joe', syncView: 'pull' }
    case 'sql':
    case 'plan':
      return { tab: 'sql', sqlView: 'joe', syncView: 'pull' }
    case 'verdicts':
      return { tab: 'sql', sqlView: 'verify', syncView: 'pull' }
    case 'cdc':
      return { tab: 'cdc', sqlView: 'joe', syncView: 'pull' }
    case 'sync':
    case 'pull':
      return { tab: 'sync', sqlView: 'joe', syncView: 'pull' }
    case 'supabase':
      return { tab: 'sync', sqlView: 'joe', syncView: 'governance' }
    default:
      return { tab: 'overview', sqlView: 'joe', syncView: 'pull' }
  }
}

export type Theme = 'light' | 'dark'

export const THEME_KEY = 'studioTheme'

const readTheme = () => {
  try {
    return window.localStorage.getItem(THEME_KEY)
  } catch {
    return null
  }
}

const saveTheme = (theme: Theme) => {
  try {
    window.localStorage.setItem(THEME_KEY, theme)
  } catch {
    return
  }
}

const initialTheme = (): Theme => {
  const saved = readTheme()
  if (saved === 'light' || saved === 'dark') return saved
  return typeof window !== 'undefined' && window.matchMedia?.('(prefers-color-scheme: dark)').matches ? 'dark' : 'light'
}

const isTyping = (target: EventTarget | null) =>
  target instanceof HTMLElement && (target.isContentEditable || ['INPUT', 'TEXTAREA', 'SELECT'].includes(target.tagName))

// shortcutTarget maps a key press to a route: 0 is overview, 1..5 are the primary panels.
export const shortcutTarget = (key: string, basePath = '/studio'): string | null => {
  if (key === '0') return basePath
  const panel = PANELS[Number(key) - 1]
  return panel && /^[1-9]$/.test(key) ? `${basePath}/${panel.id}` : null
}

const useStandaloneShortcuts = (enabled: boolean, basePath: string, toggleTheme: () => void) => {
  const history = useHistory()
  useEffect(() => {
    if (!enabled) return
    const onKey = (e: KeyboardEvent) => {
      if (e.metaKey || e.ctrlKey || e.altKey || isTyping(e.target)) return
      if (e.key === 't') return toggleTheme()
      const target = shortcutTarget(e.key, basePath)
      if (target) history.push(target)
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [enabled, basePath, history, toggleTheme])
}

const Overview = () => {
  const { status, clones, apiUrl, embedded, project } = useStudio()
  const pools = status?.data?.pools ?? []
  const capabilities = (status?.data?.capabilities ?? []).filter((c) => c.key !== 'supabase' || c.enabled)
  const enabledCaps = capabilities.filter((c) => c.enabled)

  const quickCli = embedded
    ? `npx pgai dblab status --project ${project?.trim() || '<your-project>'}`
    : `npx pgai dblab status --engine-url ${apiUrl}`

  return (
    <div className={styles.stack}>
      <ErrorNotice error={status?.error ?? null} />

      <div className={styles.statsGrid}>
        <StatCard
          label="Engine"
          value={status?.data?.version ?? '—'}
          sub={status?.source === 'demo' ? 'Simulated status' : 'DBLab 5'}
        />
        <StatCard
          label="Storage pools"
          value={pools.length || '—'}
          sub={pools.length > 0 ? pools.join(', ') : 'No pools reported'}
        />
        <StatCard
          label="Active clones"
          value={clones.length}
          sub={clones[0] ? `Selected: ${clones[0].id}` : 'No active clones'}
        />
      </div>

      <Card
        title="Active clones"
        description="Thin copy-on-write Postgres clones ready for queries and migrations."
        actions={status && <SourceBadge source={status.source} />}
      >
        {clones.length === 0 ? (
          <div className={styles.notice}>No active clones yet. Create one in Branches & Clones or via npx pgai.</div>
        ) : (
          <div className={styles.tableWrap}>
            <table className={styles.table} aria-label="overview clones">
              <thead>
                <tr>
                  <th>Clone</th>
                  <th>Branch</th>
                  <th>DSN</th>
                  <th>Status</th>
                  <th className={styles.right}>Action</th>
                </tr>
              </thead>
              <tbody>
                {clones.map((c) => {
                  const dsn = stableDsn(c)
                  return (
                    <tr key={c.id}>
                      <td>
                        <strong>{c.id}</strong>
                      </td>
                      <td>
                        <Pill tone="neutral" plain>
                          {c.branch ?? '—'}
                        </Pill>
                      </td>
                      <td>
                        <code className={styles.monoWrap} title={dsn}>
                          {dsn}
                        </code>
                      </td>
                      <td>
                        <Pill tone={c.status.code === 'OK' ? 'ok' : 'warn'}>{c.status.code}</Pill>
                      </td>
                      <td className={styles.right}>
                        <span className={styles.copyGroup}>
                          <CopyButton text={dsn} label="Copy DSN" />
                        </span>
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        )}
      </Card>

      <Card title="Quick CLI connect" description="Manage clones, branches, checkpoints, and verification from your terminal.">
        <div className={styles.row}>
          <code className={styles.monoWrap} style={{ flex: 1 }}>
            {quickCli}
          </code>
          <span className={styles.copyGroup}>
            <CopyButton text={quickCli} label="Copy" />
          </span>
        </div>
        {enabledCaps.length > 0 && (
          <div className={styles.row}>
            {enabledCaps.map((c) => (
              <Pill key={c.key} tone="ok" title={c.detail}>
                {c.label}
              </Pill>
            ))}
          </div>
        )}
      </Card>
    </div>
  )
}

export type StudioProps = {
  transport?: V5ApiTransport
  apiUrl?: string
  embedded?: boolean
  project?: string
  theme?: Theme
  basePath?: string
  initialPanel?: 'overview' | PanelId
  initialDemoMode?: boolean
}

const StudioShell = ({
  embedded = false,
  controlledTheme,
  basePath = '/studio',
  initialPanel = 'overview',
}: {
  embedded?: boolean
  controlledTheme?: Theme
  basePath?: string
  initialPanel?: 'overview' | PanelId
}) => {
  const { status, clones, demoMode, reload } = useStudio()
  const [localTheme, setLocalTheme] = useState<Theme>(initialTheme)
  const initialTarget = resolveInitialTarget(initialPanel)
  const [activePanel, setActivePanel] = useState<'overview' | PrimaryPanelId>(initialTarget.tab)
  const [sqlView, setSqlView] = useState<SqlView>(initialTarget.sqlView)
  const [syncView, setSyncView] = useState<SyncView>(initialTarget.syncView)

  const theme = controlledTheme ?? localTheme

  const toggleTheme = () =>
    setLocalTheme((t) => {
      const next = t === 'dark' ? 'light' : 'dark'
      saveTheme(next)
      return next
    })

  useStandaloneShortcuts(!embedded, basePath, toggleTheme)

  const renderEmbeddedPanel = () => {
    switch (activePanel) {
      case 'connect':
        return <AgentConnect />
      case 'branches':
        return <BranchesClones />
      case 'sql':
        return <SqlAndVerify initialView={sqlView} />
      case 'cdc':
        return <CdcMasking />
      case 'sync':
        return <SyncAndGovernance initialView={syncView} />
      default:
        return <Overview />
    }
  }

  return (
    <div className={cn(styles.root, embedded && styles.embedded)} data-theme={theme} data-testid="studio">
      {!embedded && (
        <div className={styles.topBar}>
          <div className={styles.brand}>
            <span className={styles.brandMark} aria-hidden>
              v5
            </span>
            <div className={styles.brandText}>
              <h1>DBLab 5</h1>
            </div>
          </div>
          {status?.data?.version && (
            <Pill tone="neutral" plain>
              {status.data.version}
            </Pill>
          )}
          {demoMode && <Pill tone="warn">demo</Pill>}
          <span className={styles.spacer} />
          {clones.length > 0 && <CloneSelect inline label="Active clone" />}
          <button type="button" className={btn(undefined, 'small')} onClick={reload} aria-label="Reload status">
            Refresh
          </button>
          {!controlledTheme && (
            <button type="button" className={btn(undefined, 'small')} onClick={toggleTheme} aria-label="Toggle theme">
              {theme === 'dark' ? 'Light' : 'Dark'}
            </button>
          )}
        </div>
      )}

      <div className={styles.tabsBar}>
        <nav className={styles.tabs} aria-label="DBLab 5 sections">
          {embedded ? (
            <>
              <button
                type="button"
                className={cn(styles.tab, activePanel === 'overview' && styles.tabActive)}
                onClick={() => setActivePanel('overview')}
              >
                Overview
              </button>
              {PANELS.map((p) => (
                <button
                  key={p.id}
                  type="button"
                  className={cn(styles.tab, activePanel === p.id && styles.tabActive)}
                  onClick={() => {
                    setActivePanel(p.id)
                    if (p.id === 'sql') setSqlView('joe')
                    if (p.id === 'sync') setSyncView('pull')
                  }}
                >
                  {p.title}
                </button>
              ))}
            </>
          ) : (
            <>
              <NavLink exact to={basePath} className={styles.tab} activeClassName={styles.tabActive}>
                Overview
              </NavLink>
              {PANELS.map((p) => (
                <NavLink
                  key={p.id}
                  to={`${basePath}/${p.id}`}
                  className={styles.tab}
                  activeClassName={styles.tabActive}
                >
                  {p.title}
                </NavLink>
              ))}
            </>
          )}
        </nav>
        {embedded && (
          <div className={styles.tabsActions}>
            {clones.length > 1 && <CloneSelect inline label="Clone" />}
            <button type="button" className={btn(undefined, 'small')} onClick={reload} aria-label="Reload status">
              Refresh
            </button>
          </div>
        )}
      </div>

      <main className={styles.main}>
        {embedded ? (
          renderEmbeddedPanel()
        ) : (
          <Switch>
            <Route exact path={basePath}>
              <Overview />
            </Route>
            <Route path={`${basePath}/connect`}>
              <AgentConnect />
            </Route>
            <Route path={`${basePath}/branches`}>
              <BranchesClones />
            </Route>
            <Route path={`${basePath}/checkpoints`}>
              <BranchesClones />
            </Route>
            <Route path={`${basePath}/sql`}>
              <SqlAndVerify />
            </Route>
            <Route path={`${basePath}/plan`}>
              <SqlAndVerify initialView="joe" />
            </Route>
            <Route path={`${basePath}/verdicts`}>
              <SqlAndVerify initialView="verify" />
            </Route>
            <Route path={`${basePath}/cdc`}>
              <CdcMasking />
            </Route>
            <Route path={`${basePath}/sync`}>
              <SyncAndGovernance />
            </Route>
            <Route path={`${basePath}/pull`}>
              <SyncAndGovernance initialView="pull" />
            </Route>
            <Route path={`${basePath}/supabase`}>
              <SyncAndGovernance initialView="governance" />
            </Route>
            <Redirect to={basePath} />
          </Switch>
        )}
      </main>
    </div>
  )
}

export const Studio = ({
  transport,
  apiUrl,
  embedded = false,
  project,
  theme,
  basePath = '/studio',
  initialPanel = 'overview',
  initialDemoMode = false,
}: StudioProps = {}) => (
  <StudioProvider
    transport={transport}
    apiUrl={apiUrl}
    embedded={embedded}
    project={project}
    initialDemoMode={initialDemoMode}
  >
    <StudioShell embedded={embedded} controlledTheme={theme} basePath={basePath} initialPanel={initialPanel} />
  </StudioProvider>
)

export { StudioProvider, useStudio } from './context'
export { AgentConnect } from './panels/AgentConnect'
export { BranchesClones } from './panels/BranchesClones'
export { CdcMasking } from './panels/CdcMasking'
export { Checkpoints, CheckpointTimeline, RewindSummary } from './panels/Checkpoints'
export { PlanVisualizer, parseClaims } from './panels/Plan'
export { Breakdown, Flamegraph, PlanTotals, PlanTree } from './panels/Plan/PlanViews'
export { PullPush } from './panels/PullPush'
export { Governance, JwtMinter, MailInbox, ProfileSwitcher, SinkBadges, Supabase } from './panels/Supabase'
export { DiffResults, Findings, LockMeterRow, VerdictBanner, Verdicts } from './panels/Verdicts'
