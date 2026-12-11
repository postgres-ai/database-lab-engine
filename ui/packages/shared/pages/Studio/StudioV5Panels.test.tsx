import React from 'react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { parse } from 'yaml'

import type { V5ApiTransport, V5HttpMethod } from '@postgres.ai/shared/v5/transport'
import { createV5Client } from '@postgres.ai/shared/v5/client'
import { parseHoldReasons } from '@postgres.ai/shared/v5/lib/cdc'
import { Studio } from './index'

const json = (status: number, body: unknown) =>
  new Response(status === 204 ? null : JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })

const clone = {
  id: 'clone-1',
  branch: 'main',
  protected: false,
  status: { code: 'OK' },
  db: { username: 'agent', host: 'localhost', port: '6000', dbName: 'app' },
}

const makeMockTransport = () => {
  const calls: { method: V5HttpMethod; path: string; body?: unknown }[] = []
  let heldReasons = ['unreviewed column public.users.tax_id added by DDL']
  let remotes = [{ name: 'prod-masked', url: 'https://cloud.internal:2345', token_env: 'REMOTE_TOKEN' }]
  let sessions = [
    {
      id: 'sess-1',
      user: 'dev@postgres.ai',
      name: 'tuning-1',
      clone_id: 'clone-1',
      branch: 'main',
      created_at: new Date().toISOString(),
      last_active_at: new Date().toISOString(),
      history_count: 2,
      clone_created: false,
    },
  ]
  let subclones = [
    {
      name: 'db_1',
      cloneId: 'clone-1',
      templateDb: 'app',
      createdAt: new Date().toISOString(),
      dsn: 'postgresql://agent@localhost:6000/db_1',
      status: 'ready',
    },
  ]
  let policy = {
    maxClonesPerUser: 5,
    maxClonesPerAgent: 3,
    maxStorageBytesPerUser: 10_000_000_000,
    defaultIdleTTLMinutes: 120,
    requireMaskedForAgents: true,
    requireMaskedForPull: true,
    require_network_isolation_for_pii: true,
    allowedMaskingShas: ['9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08'],
  }

  const transport: V5ApiTransport = {
    request: vi.fn(async (method: V5HttpMethod, path: string, body?: unknown) => {
      const parsedBody = typeof body === 'string' ? JSON.parse(body) : body
      calls.push({ method, path, body: parsedBody })

      if (path === '/status') {
        return json(200, { engine: { version: 'v5.0.0' }, pools: [{ name: 'pool' }], cloning: { clones: [clone] } })
      }
      if (path === '/api/v5/capabilities') {
        return json(200, {
          zfs: true,
          pg19: true,
          joe: true,
          supabase: true,
          subclones: true,
          cdc: true,
          masking: true,
          pull: true,
          governance: true,
        })
      }
      if (path === '/branches') {
        return json(200, [{ name: 'main', snapshotID: 'pool/main@snap1' }, { name: 'feature/x', snapshotID: 'pool/feature-x@snap2' }])
      }
      if (path === '/clone/clone-1/subclones' && method === 'GET') {
        return json(200, subclones)
      }
      if (path === '/clone/clone-1/subclones' && method === 'POST') {
        const created = {
          name: parsedBody?.name || 'db_2',
          cloneId: 'clone-1',
          templateDb: 'app',
          createdAt: new Date().toISOString(),
          dsn: `postgresql://agent@localhost:6000/${parsedBody?.name || 'db_2'}`,
          status: 'ready',
        }
        subclones = [...subclones, created]
        return json(201, { subclones: [created] })
      }
      if (path.startsWith('/clone/clone-1/subclones/') && path.endsWith('/reset') && method === 'POST') {
        return json(200, subclones[0])
      }
      if (path.startsWith('/clone/clone-1/subclones/') && method === 'DELETE') {
        const name = path.split('/').pop()
        subclones = subclones.filter((s) => s.name !== name)
        return json(204, null)
      }
      if (path === '/joe/sessions' && method === 'GET') return json(200, sessions)
      if (path === '/joe/sessions' && method === 'POST') {
        const created = {
          id: 'sess-2',
          user: 'dev@postgres.ai',
          name: parsedBody?.name || 'new-session',
          clone_id: 'clone-1',
          branch: parsedBody?.branch || 'main',
          created_at: new Date().toISOString(),
          last_active_at: new Date().toISOString(),
          history_count: 0,
          clone_created: false,
        }
        sessions = [created, ...sessions]
        return json(201, created)
      }
      if (path.startsWith('/joe/sessions/') && method === 'PATCH') {
        const updated = { ...sessions[0], branch: parsedBody?.branch ?? sessions[0].branch }
        sessions = [updated]
        return json(200, updated)
      }
      if (path === '/joe/plan') return json(200, { clone_id: 'clone-1', query: parsedBody.query, plan_text: 'Seq Scan on orders' })
      if (path === '/joe/exec') {
        return json(200, { clone_id: 'clone-1', query: parsedBody.query, status: 'OK', command_tag: 'CREATE INDEX', duration_ms: 12.5, rows_affected: 0 })
      }
      if (path === '/joe/reset') return json(200, { clone_id: 'clone-1', status: 'reset', latest: true })
      if (path.startsWith('/joe/history')) {
        return json(200, {
          entries: [{ id: 'h1', clone_id: 'clone-1', command: 'explain', query: 'select 1', duration_ms: 2.1, executed_at: new Date().toISOString() }],
          total: 1,
        })
      }
      if (path === '/cdc/status') {
        return json(200, {
          running: true,
          slot_name: 'dblab_cdc_slot',
          state: 'streaming',
          slot_lost: false,
          lag_bytes: 2048,
          max_slot_wal_keep_bytes: 1_000_000,
          lag_percent: 0.2,
          paused: false,
          samples_recorded: 5,
          ddl_capture_mode: 'event_trigger',
          held_promotion: heldReasons.length > 0,
          hold_reasons: heldReasons,
          provenance: { masking_policy_sha: '9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08' },
        })
      }
      if (path === '/cdc/check') return json(200, { ok: true, checks: [{ name: 'wal_level', status: 'pass', detail: 'logical' }] })
      if (path === '/cdc/approve-column') {
        const hasRule = typeof parsedBody?.rule === 'string' && parsedBody.rule.trim().length > 0
        const hasAllowUnmasked = parsedBody?.allow_unmasked === true
        if (!hasRule && !hasAllowUnmasked) {
          return json(400, { message: 'either rule or allow_unmasked is required' })
        }
        if (parsedBody?.rule === 'deterministic_fk_hash') {
          return json(400, { message: 'unsupported approval rule "deterministic_fk_hash"' })
        }
        heldReasons = []
        return json(200, {
          running: true,
          slot_name: 'dblab_cdc_slot',
          state: 'streaming',
          slot_lost: false,
          lag_bytes: 2048,
          max_slot_wal_keep_bytes: 1_000_000,
          lag_percent: 0.2,
          paused: false,
          samples_recorded: 5,
          ddl_capture_mode: 'event_trigger',
          held_promotion: false,
          hold_reasons: [],
        })
      }
      if (path === '/masking/validate') return json(200, { valid: true, masking_policy_sha: 'abc123' })
      if (path === '/masking/discover') {
        return json(200, { findings: [{ table: 'public.users', column: 'email', category: 'email', recommended_transform: 'format_preserving_email', covered: true }] })
      }
      if (path === '/masking/subset-plan') return json(200, { mode: 'time_window', tables: [] })
      if (path === '/pull/remotes' && method === 'GET') return json(200, remotes)
      if (path === '/pull/remotes' && method === 'POST') {
        remotes = [...remotes, parsedBody]
        return json(201, parsedBody)
      }
      if (path.startsWith('/pull/remotes/') && method === 'DELETE') {
        const name = path.split('/').pop()
        remotes = remotes.filter((r) => r.name !== name)
        return json(204, null)
      }
      if (path.startsWith('/pull/manifest/')) {
        return json(200, {
          guid: '999888777666',
          snapshot_name: 'pool/main@snap1',
          branch: 'main',
          data_state_at: new Date().toISOString(),
          arch: 'arm64',
          pg_major: 18,
          pg_minor: 2,
          glibc_version: '2.39',
          collation_version: '2.39',
          masked_only: true,
          has_brt_subclones: false,
          available_snapshots: [{ guid: '999888777666', snapshot_name: 'pool/main@snap1' }],
        })
      }
      if (path === '/pull/push') {
        return json(200, { remote: parsedBody.remote, branch: parsedBody.branch, mode: 'incremental', bytes_transferred: 0, duration_ms: 25, dry_run: parsedBody.dry_run, compatible: true })
      }
      if (path === '/pull/abort-receive') return json(200, { aborted: true, target_dataset: 'dblab_pool/received' })
      if (path.startsWith('/supabase/branch/') && path.endsWith('/stack') && method === 'GET') {
        return json(200, { branchId: 'clone-1', profile: 'api', state: 'running', perBranchMemoryMB: 250, networkIsolated: false, sinksApplied: true })
      }
      if (path.startsWith('/supabase/branch/') && path.endsWith('/stack') && method === 'POST') {
        return json(200, { branchId: 'clone-1', profile: parsedBody.profile, state: 'running', perBranchMemoryMB: 250, networkIsolated: Boolean(parsedBody.piiIsolated), sinksApplied: true })
      }
      if (path.startsWith('/supabase/branch/') && path.endsWith('/inbox')) return json(200, [])
      if (path === '/governance/policy' && method === 'GET') return json(200, policy)
      if (path === '/governance/policy' && method === 'PUT') {
        policy = parsedBody
        return json(200, policy)
      }
      if (path.startsWith('/governance/provenance/')) {
        return json(200, {
          kind: 'clone',
          id: 'clone-1',
          stamped: true,
          provenance: {
            masked: true,
            maskingPolicySha: '9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08',
            pgVersion: '18.2',
            lagSeconds: 42,
            parentBranch: 'main',
          },
        })
      }
      return json(404, { message: `Unhandled ${method} ${path}` })
    }),
  }

  return { transport, calls }
}

beforeEach(() => {
  vi.clearAllMocks()
})

describe('Shared DBLab 5 Agent Studio (embedded + new v5 panels)', () => {
  it('mounts embedded Studio with controlled dark theme and supports Agent Connect Antigravity + worktrees', async () => {
    const { transport } = makeMockTransport()
    render(
      <MemoryRouter>
        <Studio transport={transport} embedded theme="dark" initialPanel="connect" apiUrl="https://dblab.test/api" />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByTestId('studio')).toHaveAttribute('data-theme', 'dark'))
    fireEvent.click(screen.getByRole('button', { name: 'Antigravity' }))
    expect(screen.getByText(/mcp_config\.json/)).toBeInTheDocument()
    expect(screen.getAllByText(/--surface/).length).toBeGreaterThan(0)
    expect(screen.getByText(/git worktree add/)).toBeInTheDocument()
  })

  it('manages branches, clones, provenance badges, and PG18 subclones', async () => {
    const { transport, calls } = makeMockTransport()
    render(
      <MemoryRouter>
        <Studio transport={transport} embedded initialPanel="branches" />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByText('db_1')).toBeInTheDocument())
    expect(screen.getByText(/masked · 9f86d081/)).toBeInTheDocument()

    fireEvent.change(screen.getByLabelText('Subclone name'), { target: { value: 'worker_a' } })
    fireEvent.click(screen.getByRole('button', { name: 'Create subclones' }))

    await waitFor(() => expect(screen.getByText('worker_a')).toBeInTheDocument())
    expect(calls.some((c) => c.method === 'POST' && c.path === '/clone/clone-1/subclones')).toBe(true)

    fireEvent.click(screen.getByRole('button', { name: 'Delete subclone worker_a' }))
    await waitFor(() => expect(screen.queryByText('worker_a')).toBeNull())
  })

  it('supports Joe sessions, branch switch, plan-only, exec, and history', async () => {
    const { transport, calls } = makeMockTransport()
    render(
      <MemoryRouter>
        <Studio transport={transport} embedded initialPanel="plan" />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByText('tuning-1')).toBeInTheDocument())
    fireEvent.click(screen.getByTestId('joe-session-sess-1'))

    fireEvent.change(screen.getByLabelText('Switch session branch'), { target: { value: 'feature/x' } })
    fireEvent.click(screen.getByRole('button', { name: 'Follow branch' }))
    await waitFor(() => expect(calls.some((c) => c.method === 'PATCH' && c.path === '/joe/sessions/sess-1')).toBe(true))

    fireEvent.click(screen.getByRole('button', { name: 'Plan only' }))
    fireEvent.click(screen.getByRole('button', { name: 'Plan' }))
    await waitFor(() => expect(screen.getByText(/Seq Scan on orders/)).toBeInTheDocument())

    fireEvent.click(screen.getByRole('button', { name: 'Exec DDL/DML' }))
    fireEvent.click(screen.getByRole('button', { name: 'Execute SQL' }))
    await waitFor(() => expect(screen.getByText('CREATE INDEX')).toBeInTheDocument())

    fireEvent.click(screen.getByRole('button', { name: 'History' }))
    await waitFor(() => expect(screen.getByText('select 1')).toBeInTheDocument())
  })

  it('renders CDC lag, approves PII quarantine column, and validates masking YAML + PII discovery', async () => {
    const { transport, calls } = makeMockTransport()
    render(
      <MemoryRouter>
        <Studio transport={transport} embedded initialPanel="cdc" />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByTestId('cdc-held-badge')).toBeInTheDocument())
    expect(screen.queryByTestId('cdc-loading-skeleton')).toBeNull()
    const autoRefreshBtn = screen.getByRole('button', { name: /Auto-refresh: 5s/i })
    expect(autoRefreshBtn).toHaveAttribute('aria-pressed', 'true')
    expect(autoRefreshBtn.className).not.toMatch(/primary/)
    fireEvent.click(autoRefreshBtn)
    expect(screen.getByRole('button', { name: /Auto-refresh: off/i })).toHaveAttribute('aria-pressed', 'false')
    expect(screen.getByTestId('quarantine-item-public.users.tax_id')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: 'Approve with rule & resume' }))
    await waitFor(() => expect(screen.getByTestId('quarantine-empty')).toBeInTheDocument())
    expect(
      calls.some(
        (c) =>
          c.method === 'POST' &&
          c.path === '/cdc/approve-column' &&
          (c.body as { table?: string; column?: string; rule?: string; resume?: boolean })?.table === 'public.users' &&
          (c.body as { column?: string })?.column === 'tax_id' &&
          (c.body as { rule?: string })?.rule === 'redact' &&
          (c.body as { resume?: boolean })?.resume === true,
      ),
    ).toBe(true)

    fireEvent.click(screen.getByRole('button', { name: 'Preflight check' }))
    await waitFor(() => expect(screen.getByTestId('cdc-preflight')).toBeInTheDocument())
    const preflight = calls.find((call) => call.path === '/cdc/check')?.body as {
      pool: string
      masking_config_yaml: string
    }
    expect(preflight.pool).toBe('pool')
    expect(parse(preflight.masking_config_yaml).rules).toContainEqual({
      table: 'public.users', column: 'tax_id', transform: 'redact',
    })

    fireEvent.click(screen.getByRole('button', { name: 'Validate YAML' }))
    await waitFor(() => expect(screen.getByTestId('masking-validate-result')).toBeInTheDocument())

    fireEvent.click(screen.getByRole('button', { name: 'Discover PII columns' }))
    await waitFor(() => expect(screen.getByTestId('masking-discover-result')).toBeInTheDocument())

    fireEvent.change(screen.getByLabelText('Manual approve table'), { target: { value: 'public.users' } })
    fireEvent.change(screen.getByLabelText('Manual approve column'), { target: { value: 'phone' } })
    fireEvent.click(screen.getByRole('button', { name: 'Approve with masking rule & resume' }))
    await waitFor(() => {
      const approval = calls.filter((call) => call.path === '/cdc/approve-column').pop()
      expect(approval?.body).toMatchObject({ table: 'public.users', column: 'phone', rule: 'redact', resume: true })
      expect(approval?.body).not.toHaveProperty('allow_unmasked')
    })
  })

  it('manages ZFS pull remotes, inspects manifest, previews dry-run push, and aborts receive', async () => {
    const { transport, calls } = makeMockTransport()
    render(
      <MemoryRouter>
        <Studio transport={transport} embedded initialPanel="pull" />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByTestId('pull-manifest')).toBeInTheDocument())
    expect(screen.getAllByText('prod-masked').length).toBeGreaterThan(0)

    fireEvent.click(screen.getByRole('button', { name: 'Dry-run push plan' }))
    await waitFor(() => expect(screen.getByTestId('pull-push-result')).toBeInTheDocument())
    expect(calls.some((c) => c.method === 'POST' && c.path === '/pull/push' && (c.body as { dry_run?: boolean })?.dry_run === true)).toBe(true)

    fireEvent.click(screen.getByRole('button', { name: 'Abort stuck receive' }))
    await waitFor(() => expect(screen.getByTestId('pull-abort-result')).toBeInTheDocument())
  })

  it('supports Supabase appContainerImage, Governance PUT /governance/policy, and provenance badges', async () => {
    const { transport, calls } = makeMockTransport()
    render(
      <MemoryRouter>
        <Studio transport={transport} embedded initialPanel="supabase" />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByTestId('governance-policy-form')).toBeInTheDocument())
    expect(screen.getByTestId('provenance-masked-badge')).toHaveTextContent('masked')
    expect(screen.getByTestId('provenance-policy-sha')).toHaveTextContent('9f86d081')

    fireEvent.change(screen.getByLabelText('App container image'), { target: { value: 'ghcr.io/org/app:v5' } })
    fireEvent.click(screen.getByRole('button', { name: 'Apply stack' }))
    await waitFor(() =>
      expect(
        calls.some(
          (c) =>
            c.method === 'POST' &&
            c.path === '/supabase/branch/clone-1/stack' &&
            (c.body as { appContainerImage?: string })?.appContainerImage === 'ghcr.io/org/app:v5',
        ),
      ).toBe(true),
    )

    fireEvent.change(screen.getByLabelText('Max clones per agent'), { target: { value: '7' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save policy' }))
    await waitFor(() => expect(screen.getByText('Governance policy saved.')).toBeInTheDocument())
    expect(calls.some((c) => c.method === 'PUT' && c.path === '/governance/policy')).toBe(true)
  })

  it('handles empty 200 bodies cleanly in resetClone', async () => {
    const transport: V5ApiTransport = {
      request: vi.fn(async () => new Response('', { status: 200 })),
    }
    const client = createV5Client(transport)
    const res = await client.resetClone('clone-1', true)
    expect(res.error).toBeNull()
    expect(res.source).toBe('live')
  })

  it('does not misparse unknown table hold reasons as public.public.<tableName>', () => {
    const parsed = parseHoldReasons([
      'unknown table public.orders detected under fail_closed policy; snapshot promotion held until GitOps PR approval',
      'new unmapped column public.users.ssn detected under fail_closed policy; snapshot promotion held until GitOps PR approval',
      'quarantined: accounts.tax_id',
    ])
    expect(parsed).toEqual([
      {
        table: '',
        column: '',
        reason: 'unknown table public.orders detected under fail_closed policy; snapshot promotion held until GitOps PR approval',
      },
      {
        table: 'public.users',
        column: 'ssn',
        reason: 'new unmapped column public.users.ssn detected under fail_closed policy; snapshot promotion held until GitOps PR approval',
      },
      {
        table: 'public.accounts',
        column: 'tax_id',
        reason: 'quarantined: accounts.tax_id',
      },
    ])
  })

  it('does not render Supabase controls when supabase capability is disabled and hides outer header in embedded mode', async () => {
    const noSupabaseTransport: V5ApiTransport = {
      request: vi.fn(async (_method: V5HttpMethod, path: string) => {
        if (path === '/status') return json(200, { engine: { version: 'v5.0.0' }, pools: [{ name: 'pool' }], cloning: { clones: [clone] } })
        if (path === '/api/v5/capabilities') return json(200, { zfs: true, joe: true, governance: true, supabase: false })
        if (path === '/governance/policy') {
          return json(200, {
            maxClonesPerUser: 5,
            maxClonesPerAgent: 10,
            defaultIdleTTLMinutes: 60,
            requireMaskedForAgents: true,
            requireMaskedForPull: true,
            require_network_isolation_for_pii: true,
            allowedMaskingShas: [],
          })
        }
        return json(404, {})
      }),
    }

    render(
      <MemoryRouter>
        <Studio transport={noSupabaseTransport} embedded initialPanel="supabase" />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByTestId('governance-policy-form')).toBeInTheDocument())
    expect(screen.queryByText(/Agent Studio/i)).toBeNull()
    expect(screen.queryByText(/Command Center/i)).toBeNull()
    expect(screen.queryByText(/Try Demo Mode/i)).toBeNull()
    expect(screen.queryByText(/Supabase/i)).toBeNull()
    expect(screen.queryByRole('region', { name: 'Real-data branch profile' })).toBeNull()
  })

  it('renders Cloud snippets when embedded with a project and CE snippets otherwise', async () => {
    const transport: V5ApiTransport = {
      request: vi.fn(async (_method: V5HttpMethod, path: string) => {
        if (path === '/status') return json(200, { engine: { version: 'v5.0.0' }, cloning: { clones: [] } })
        if (path === '/api/v5/capabilities') return json(200, { zfs: true })
        return json(404, {})
      }),
    }

    const { unmount } = render(
      <MemoryRouter>
        <Studio transport={transport} embedded project="acme-prod" initialPanel="connect" />
      </MemoryRouter>,
    )

    // Claude is the default MCP client; the quick commands and worktree tables carry --project.
    await waitFor(() => expect(screen.getAllByText(/PGAI_API_KEY/).length).toBeGreaterThan(0))
    expect(screen.getAllByText(/--project "acme-prod"/).length).toBeGreaterThan(0)
    expect(screen.queryAllByText(/DBLAB_ENGINE_URL/).length).toBe(0)
    expect(screen.queryAllByText(/DBLAB_TOKEN/).length).toBe(0)
    unmount()

    render(
      <MemoryRouter initialEntries={['/studio/connect']}>
        <Studio transport={transport} initialPanel="connect" />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getAllByText(/DBLAB_ENGINE_URL/).length).toBeGreaterThan(0))
    expect(screen.queryAllByText(/PGAI_API_KEY/).length).toBe(0)
    expect(screen.queryAllByText(/auth login/).length).toBe(0)
  })

  it('does not render governance policy form when live endpoint returns 401', async () => {
    const failingTransport: V5ApiTransport = {
      request: vi.fn(async (_method: V5HttpMethod, path: string) => {
        if (path === '/status') return json(200, { engine: { version: 'v5.0.0' }, pools: [{ name: 'pool' }], cloning: { clones: [clone] } })
        if (path === '/api/v5/capabilities') return json(200, { zfs: true, supabase: true, governance: true })
        return json(401, { message: 'admin token required' })
      }),
    }

    render(
      <MemoryRouter>
        <Studio transport={failingTransport} embedded initialPanel="supabase" />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getAllByRole('alert').length).toBeGreaterThan(0))
    expect(screen.queryByTestId('governance-policy-form')).toBeNull()
  })

  it('shows skeleton shimmer preloaders in CdcMasking while /cdc/status is loading', async () => {
    let resolveCdc!: (res: Response) => void
    const pendingCdc = new Promise<Response>((resolve) => {
      resolveCdc = resolve
    })
    const pendingTransport: V5ApiTransport = {
      request: vi.fn(async (_method: V5HttpMethod, path: string) => {
        if (path === '/status') return json(200, { engine: { version: 'v5.0.0' }, pools: [{ name: 'pool' }], cloning: { clones: [clone] } })
        if (path === '/api/v5/capabilities') return json(200, { zfs: true, cdc: true, masking: true })
        if (path === '/cdc/status') return pendingCdc
        return json(404, {})
      }),
    }

    render(
      <MemoryRouter>
        <Studio transport={pendingTransport} embedded initialPanel="cdc" />
      </MemoryRouter>,
    )

    expect(screen.getByTestId('cdc-loading-skeleton')).toBeInTheDocument()

    resolveCdc(
      json(200, {
        running: true,
        slot_name: 'dblab_cdc_slot',
        state: 'streaming',
        slot_lost: false,
        lag_bytes: 0,
        max_slot_wal_keep_bytes: 1_000_000,
        lag_percent: 0,
      }),
    )

    await waitFor(() => expect(screen.getByTestId('cdc-state')).toBeInTheDocument())
    expect(screen.queryByTestId('cdc-loading-skeleton')).toBeNull()
  })
})
