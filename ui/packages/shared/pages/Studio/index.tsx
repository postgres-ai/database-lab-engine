import React, { useEffect, useState } from 'react'
import cn from 'classnames'
import { Link, NavLink, Redirect, Route, Switch, useHistory } from 'react-router-dom'

import type { V5ApiTransport } from '@postgres.ai/shared/v5/transport'

import { btn, Card, ErrorNotice, Pill, SourceBadge, StatCard } from './components'
import { CloneSelect } from './components/CloneSelect'
import { StudioProvider, useStudio } from './context'
import { AgentConnect } from './panels/AgentConnect'
import { BranchesClones } from './panels/BranchesClones'
import { CdcMasking } from './panels/CdcMasking'
import { Checkpoints } from './panels/Checkpoints'
import { PlanVisualizer } from './panels/Plan'
import { PullPush } from './panels/PullPush'
import { Supabase } from './panels/Supabase'
import { Verdicts } from './panels/Verdicts'
import styles from './styles.module.scss'

export type PanelId =
  | 'connect'
  | 'checkpoints'
  | 'plan'
  | 'verdicts'
  | 'supabase'
  | 'branches'
  | 'cdc'
  | 'pull'

type PanelDef = { id: PanelId; title: string; summary: string; tags: string; render: () => JSX.Element }

export const PANELS: PanelDef[] = [
  {
    id: 'connect',
    title: 'Agent & MCP',
    summary: 'MCP configs (Claude, Cursor, Codex, Antigravity), CLI, DSNs & worktrees',
    tags: 'MCP · CLI',
    render: () => <AgentConnect />,
  },
  {
    id: 'checkpoints',
    title: 'Checkpoints',
    summary: 'Snapshot in place and sub-second rewind under a stable DSN',
    tags: 'Rewind',
    render: () => <Checkpoints />,
  },
  {
    id: 'plan',
    title: 'Embedded Joe',
    summary: 'Persistent sessions, buffers-first plans, exec, reset & history',
    tags: 'Joe · Plans',
    render: () => <PlanVisualizer />,
  },
  {
    id: 'verdicts',
    title: 'Verdicts & Diff',
    summary: 'Migration PASS/WARN/FAIL verdicts, static analyze, schema & data diff',
    tags: 'Verify · Diff',
    render: () => <Verdicts />,
  },
  {
    id: 'supabase',
    title: 'Supabase & Gov',
    summary: 'PII-isolated companion stacks, auth-as, Mailpit, quotas & provenance',
    tags: 'Supabase · Gov',
    render: () => <Supabase />,
  },
  {
    id: 'branches',
    title: 'Branches & Subclones',
    summary: 'Branch lineage, clones, protection toggles & PG18 logical subclones',
    tags: 'Clones · PG18',
    render: () => <BranchesClones />,
  },
  {
    id: 'cdc',
    title: 'CDC & Masking',
    summary: 'Logical CDC lag, PII quarantine approval queue, YAML validator & discovery',
    tags: 'CDC · PII',
    render: () => <CdcMasking />,
  },
  {
    id: 'pull',
    title: 'ZFS Pull / Push',
    summary: 'Remotes, snapshot manifests, bidirectional ZFS sync & receive abort',
    tags: 'ZFS Sync',
    render: () => <PullPush />,
  },
]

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

// shortcutTarget maps a key press to a studio route: 0 is the command center, 1..8 are panels.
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

const CommandCenter = ({
  embedded,
  basePath,
  onSelectPanel,
}: {
  embedded: boolean
  basePath: string
  onSelectPanel?: (id: PanelId) => void
}) => {
  const { status, clones, demoMode, setDemoMode } = useStudio()
  const capabilities = status?.data?.capabilities ?? []
  const enabledCount = capabilities.filter((c) => c.enabled).length

  return (
    <>
      <div className={styles.statsGrid}>
        <StatCard
          label="Engine version"
          value={status?.data?.version ?? '—'}
          sub={status?.source === 'demo' ? 'Demo mode active' : 'DBLab v5 API'}
        />
        <StatCard
          label="Active clones"
          value={clones.length}
          sub={clones[0] ? `Active: ${clones[0].id}` : 'No active clones'}
        />
        <StatCard
          label="Capabilities"
          value={`${enabledCount} / ${capabilities.length || 0}`}
          sub="Detected via /api/v5/capabilities"
        />
        <StatCard
          label="Workflows"
          value={PANELS.length}
          sub="MCP, Joe, Checkpoints, Verdicts, CDC, Pull"
        />
      </div>

      <Card
        eyebrow="DBLab 5"
        title="Command Center"
        description="Everything an agent needs on one engine: thin clones, PG18 subclones, checkpoints, Joe sessions, verdicts, CDC masking, and ZFS sync."
        actions={status && <SourceBadge source={status.source} />}
      >
        <ErrorNotice error={status?.error ?? null} onTryDemo={!demoMode ? () => setDemoMode(true) : undefined} />
        <div className={styles.row}>
          <Pill tone="neutral" plain>
            engine <span className={styles.num}>{status?.data?.version ?? '—'}</span>
          </Pill>
          <Pill tone="neutral" plain>
            clones <span className={styles.num}>{clones.length}</span>
          </Pill>
          {capabilities.map((c) => (
            <Pill key={c.key} tone={c.enabled ? 'ok' : 'neutral'} title={c.detail}>
              {c.label}
            </Pill>
          ))}
        </div>
      </Card>

      <div className={styles.grid}>
        {PANELS.map((p, i) =>
          embedded ? (
            <button
              key={p.id}
              type="button"
              className={cn(styles.card, styles.cardLink)}
              onClick={() => onSelectPanel?.(p.id)}
            >
              <div className={styles.cardHeader}>
                <div>
                  <div className={styles.eyebrow}>{p.tags}</div>
                  <h3>{p.title}</h3>
                  <p>{p.summary}</p>
                </div>
                <span className={styles.spacer} />
                <span className={styles.kbd}>{i + 1}</span>
              </div>
            </button>
          ) : (
            <Link key={p.id} to={`${basePath}/${p.id}`} className={cn(styles.card, styles.cardLink)}>
              <div className={styles.cardHeader}>
                <div>
                  <div className={styles.eyebrow}>{p.tags}</div>
                  <h3>{p.title}</h3>
                  <p>{p.summary}</p>
                </div>
                <span className={styles.spacer} />
                <span className={styles.kbd}>{i + 1}</span>
              </div>
            </Link>
          ),
        )}
      </div>
    </>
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
  const { status, demoMode, setDemoMode, reload } = useStudio()
  const [localTheme, setLocalTheme] = useState<Theme>(initialTheme)
  const [activePanel, setActivePanel] = useState<'overview' | PanelId>(initialPanel)

  const theme = controlledTheme ?? localTheme

  const toggleTheme = () =>
    setLocalTheme((t) => {
      const next = t === 'dark' ? 'light' : 'dark'
      saveTheme(next)
      return next
    })

  useStandaloneShortcuts(!embedded, basePath, toggleTheme)

  const activeEmbeddedPanel = PANELS.find((p) => p.id === activePanel)

  return (
    <div className={cn(styles.root, embedded && styles.embedded)} data-theme={theme} data-testid="studio">
      <div className={styles.topBar}>
        <div className={styles.brand}>
          <span className={styles.brandMark} aria-hidden>
            v5
          </span>
          <div className={styles.brandText}>
            <h1>Agent Studio</h1>
            <span>DBLab 5 · agent-first workbench</span>
          </div>
        </div>
        {status?.data?.version && (
          <Pill tone="neutral" plain>
            {status.data.version}
          </Pill>
        )}
        <span className={styles.spacer} />
        <CloneSelect inline label="Active clone" />
        {demoMode && <Pill tone="warn">demo mode</Pill>}
        <button type="button" className={btn(undefined, 'small')} onClick={reload} aria-label="Reload studio status">
          Refresh
        </button>
        <button type="button" className={btn(undefined, 'small')} onClick={() => setDemoMode(!demoMode)}>
          {demoMode ? 'Exit Demo Mode' : 'Try Demo Mode'}
        </button>
        {!controlledTheme && (
          <button type="button" className={btn(undefined, 'small')} onClick={toggleTheme} aria-label="Toggle theme">
            {theme === 'dark' ? 'Light' : 'Dark'} <span className={styles.kbd}>T</span>
          </button>
        )}
      </div>

      <nav className={styles.tabs} aria-label="studio panels">
        {embedded ? (
          <>
            <button
              type="button"
              className={cn(styles.tab, activePanel === 'overview' && styles.tabActive)}
              onClick={() => setActivePanel('overview')}
            >
              Command Center
            </button>
            {PANELS.map((p) => (
              <button
                key={p.id}
                type="button"
                className={cn(styles.tab, activePanel === p.id && styles.tabActive)}
                onClick={() => setActivePanel(p.id)}
              >
                {p.title}
              </button>
            ))}
          </>
        ) : (
          <>
            <NavLink exact to={basePath} className={styles.tab} activeClassName={styles.tabActive}>
              Command Center <span className={styles.kbd}>0</span>
            </NavLink>
            {PANELS.map((p, i) => (
              <NavLink
                key={p.id}
                to={`${basePath}/${p.id}`}
                className={styles.tab}
                activeClassName={styles.tabActive}
              >
                {p.title} <span className={styles.kbd}>{i + 1}</span>
              </NavLink>
            ))}
          </>
        )}
      </nav>

      <main className={styles.main}>
        {embedded ? (
          activeEmbeddedPanel ? (
            activeEmbeddedPanel.render()
          ) : (
            <CommandCenter embedded basePath={basePath} onSelectPanel={setActivePanel} />
          )
        ) : (
          <Switch>
            <Route exact path={basePath}>
              <CommandCenter embedded={false} basePath={basePath} />
            </Route>
            {PANELS.map((p) => (
              <Route key={p.id} path={`${basePath}/${p.id}`}>
                {p.render()}
              </Route>
            ))}
            <Redirect to={basePath} />
          </Switch>
        )}

        {!embedded && (
          <div className={styles.footerHint}>
            <span>
              <span className={styles.kbd}>0</span>–<span className={styles.kbd}>{PANELS.length}</span> switch panels
            </span>
            <span>
              <span className={styles.kbd}>⌘</span> <span className={styles.kbd}>↵</span> run
            </span>
            <span>
              <span className={styles.kbd}>T</span> theme
            </span>
          </div>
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
export { JwtMinter, MailInbox, ProfileSwitcher, SinkBadges, Supabase } from './panels/Supabase'
export { DiffResults, Findings, LockMeterRow, VerdictBanner, Verdicts } from './panels/Verdicts'
