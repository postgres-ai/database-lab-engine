import { useEffect, useState } from 'react'
import cn from 'classnames'
import { Link, NavLink, Redirect, Route, Switch, useHistory } from 'react-router-dom'

import { ROUTES } from 'config/routes'

import { StudioProvider, useStudio } from './context'
import { btn, Card, ErrorNotice, Pill, SourceBadge } from './components'
import { AgentConnect } from './panels/AgentConnect'
import { Checkpoints } from './panels/Checkpoints'
import { PlanVisualizer } from './panels/Plan'
import { Verdicts } from './panels/Verdicts'
import { Supabase } from './panels/Supabase'

import styles from './styles.module.scss'

export type PanelId = 'connect' | 'checkpoints' | 'plan' | 'verdicts' | 'supabase'

type PanelDef = { id: PanelId; title: string; summary: string; tags: string; render: () => JSX.Element }

export const PANELS: PanelDef[] = [
  { id: 'connect', title: 'Agent & MCP', summary: 'MCP config, npx commands, clone DSNs', tags: 'E3', render: () => <AgentConnect /> },
  { id: 'checkpoints', title: 'Checkpoints', summary: 'Checkpoint and rewind under a stable DSN', tags: 'G1', render: () => <Checkpoints /> },
  { id: 'plan', title: 'Joe plans', summary: 'Buffers-first plan tree and flamegraph', tags: 'E1 · E4 · E6', render: () => <PlanVisualizer /> },
  { id: 'verdicts', title: 'Migration verdicts', summary: 'PASS/WARN/FAIL with locks, rewrites, API diff', tags: 'G3 · G4', render: () => <Verdicts /> },
  { id: 'supabase', title: 'Supabase', summary: 'Profiles, auth impersonation, mail and sinks', tags: 'F1–F3', render: () => <Supabase /> },
]

export type Theme = 'light' | 'dark'

export const THEME_KEY = 'studioTheme'

// storage can be missing or throw (private mode, locked-down browsers); the theme then just isn't kept.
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
  return window.matchMedia?.('(prefers-color-scheme: dark)').matches ? 'dark' : 'light'
}

const isTyping = (target: EventTarget | null) =>
  target instanceof HTMLElement && (target.isContentEditable || ['INPUT', 'TEXTAREA', 'SELECT'].includes(target.tagName))

// shortcutTarget maps a key press to a studio route: 0 is the command center, 1..5 are panels.
export const shortcutTarget = (key: string): string | null => {
  if (key === '0') return ROUTES.STUDIO.path
  const panel = PANELS[Number(key) - 1]
  return panel && /^[1-9]$/.test(key) ? ROUTES.STUDIO.createPath(panel.id) : null
}

const useShortcuts = (toggleTheme: () => void) => {
  const history = useHistory()
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.metaKey || e.ctrlKey || e.altKey || isTyping(e.target)) return
      if (e.key === 't') return toggleTheme()
      const target = shortcutTarget(e.key)
      if (target) history.push(target)
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [history, toggleTheme])
}

const CommandCenter = () => {
  const { status, clones, demoMode, setDemoMode } = useStudio()
  return (
    <>
      <Card
        eyebrow="DBLab 5"
        title="Command Center"
        description="Everything an agent needs on one engine: thin clones, checkpoints, plans and verdicts."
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
          {status?.data?.capabilities.map((c) => (
            <Pill key={c.key} tone={c.enabled ? 'ok' : 'neutral'} title={c.detail}>
              {c.label}
            </Pill>
          ))}
        </div>
      </Card>
      <div className={styles.grid}>
        {PANELS.map((p, i) => (
          <Link key={p.id} to={ROUTES.STUDIO.createPath(p.id)} className={cn(styles.card, styles.cardLink)}>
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
        ))}
      </div>
    </>
  )
}

const StudioShell = () => {
  const { demoMode, setDemoMode } = useStudio()
  const [theme, setTheme] = useState<Theme>(initialTheme)
  const toggleTheme = () =>
    setTheme((t) => {
      const next = t === 'dark' ? 'light' : 'dark'
      saveTheme(next)
      return next
    })
  useShortcuts(toggleTheme)

  return (
    <div className={styles.root} data-theme={theme} data-testid="studio">
      <div className={styles.topBar}>
        <div className={styles.brand}>
          <h1>Agent Studio</h1>
          <span>DBLab 5 · agent-first workbench</span>
        </div>
        <span className={styles.spacer} />
        {demoMode && <Pill tone="warn">demo mode</Pill>}
        <button
          type="button"
          className={btn(undefined, 'small')}
          onClick={() => setDemoMode(!demoMode)}
        >
          {demoMode ? 'Exit Demo Mode' : 'Try Demo Mode'}
        </button>
        <button type="button" className={btn(undefined, 'small')} onClick={toggleTheme} aria-label="Toggle theme">
          {theme === 'dark' ? 'Light' : 'Dark'} <span className={styles.kbd}>T</span>
        </button>
      </div>
      <nav className={styles.tabs} aria-label="studio panels">
        <NavLink exact to={ROUTES.STUDIO.path} className={styles.tab} activeClassName={styles.tabActive}>
          Command Center <span className={styles.kbd}>0</span>
        </NavLink>
        {PANELS.map((p, i) => (
          <NavLink key={p.id} to={ROUTES.STUDIO.createPath(p.id)} className={styles.tab} activeClassName={styles.tabActive}>
            {p.title} <span className={styles.kbd}>{i + 1}</span>
          </NavLink>
        ))}
      </nav>
      <main className={styles.main}>
        <Switch>
          <Route exact path={ROUTES.STUDIO.path}>
            <CommandCenter />
          </Route>
          {PANELS.map((p) => (
            <Route key={p.id} path={ROUTES.STUDIO.createPath(p.id)}>
              {p.render()}
            </Route>
          ))}
          <Redirect to={ROUTES.STUDIO.path} />
        </Switch>
        <div className={styles.footerHint}>
          <span>
            <span className={styles.kbd}>0</span>–<span className={styles.kbd}>5</span> switch panels
          </span>
          <span>
            <span className={styles.kbd}>⌘</span> <span className={styles.kbd}>↵</span> run
          </span>
          <span>
            <span className={styles.kbd}>T</span> theme
          </span>
        </div>
      </main>
    </div>
  )
}

export const Studio = () => (
  <StudioProvider>
    <StudioShell />
  </StudioProvider>
)
