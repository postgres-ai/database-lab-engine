import React from 'react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route } from 'react-router-dom'
import { ThemeProvider } from '@material-ui/core/styles'

import { theme } from '@postgres.ai/shared/styles/theme'
import type { V5Transport, V5HttpMethod } from '@postgres.ai/shared/v5/transport'
import { isV5EngineVersion } from '@postgres.ai/shared/v5/version'
import type { Instance as InstanceEntity } from '@postgres.ai/shared/types/api/entities/instance'

import { Instance } from './index'
import { TABS_INDEX } from './Tabs'
import type { Api } from './stores/Main'
import { Clone } from '../Clone'

const json = (status: number, body: unknown) =>
  new Response(status === 204 ? null : JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })

const makeMockInstance = (version = '5.0.0'): InstanceEntity =>
  ({
    id: 'inst-1',
    projectAlias: 'acme-prod',
    projectName: 'acme-prod',
    url: 'https://dblab.acme.internal:2345',
    state: {
      status: { code: 'OK', message: 'Instance is ready' },
      engine: {
        version,
        edition: 'standard',
        instanceID: 'inst-1',
        billingActive: true,
        startedAt: new Date(),
        telemetry: false,
        disableConfigModification: false,
      },
      cloning: {
        expectedCloningTime: 1.2,
        numClones: 1,
        clones: [
          {
            id: 'clone-1',
            branch: 'main',
            protected: false,
            protectedTillDate: null,
            deleteAt: '',
            deleteAtDate: null,
            createdAt: new Date().toISOString(),
            createdAtDate: new Date(),
            status: { code: 'OK', message: 'Clone is ready' },
            db: {
              connStr: 'postgresql://agent@localhost:6000/app',
              host: 'localhost',
              port: '6000',
              username: 'agent',
              password: '',
              dbName: 'app',
            },
            snapshot: {
              id: 'snap-1',
              createdAt: new Date().toISOString(),
              createdAtDate: new Date(),
              dataStateAt: new Date().toISOString(),
              dataStateAtDate: new Date(),
              pool: 'dblab_pool',
              numClones: 1,
              physicalSize: 1024 * 1024 * 100,
              logicalSize: 1024 * 1024 * 500,
              branch: 'main',
              message: 'Initial snapshot',
              dataset: 'dblab_pool/main',
              protected: false,
            },
            metadata: {
              cloneDiffSize: 1024 * 1024,
              logicalSize: 1024 * 1024 * 500,
              cloningTime: 0.8,
              maxIdleMinutes: 120,
            },
          },
        ],
      },
      retrieving: {
        mode: 'logical',
        status: 'finished',
        alerts: { refreshFailed: undefined },
        lastRefresh: new Date(),
        nextRefresh: null,
        refresh: null,
      },
      pools: [
        {
          name: 'dblab_pool',
          mode: 'zfs',
          dataStateAtDate: new Date(),
          status: 'active',
          cloneList: ['clone-1'],
          fileSystem: {
            mode: 'zfs',
            size: 100 * 1024 ** 3,
            free: 80 * 1024 ** 3,
            used: 20 * 1024 ** 3,
            usedBySnapshots: 10 * 1024 ** 3,
            usedByClones: 1 * 1024 ** 3,
            dataSize: 15 * 1024 ** 3,
            compressRatio: 1.5,
          },
        },
      ],
      dataSize: 15 * 1024 ** 3,
    },
  } as unknown as InstanceEntity)

const makeMockApi = (version = '5.0.0'): Api => {
  const inst = makeMockInstance(version)
  return {
    getInstance: vi.fn(async () => ({ response: inst, error: null })),
    getSnapshots: vi.fn(async () => ({
      response: [inst.state!.cloning.clones[0].snapshot!],
      error: null,
    })),
    getBranches: vi.fn(async () => ({
      response: [
        {
          name: 'main',
          snapshotID: 'snap-1',
          dataset: 'dblab_pool/main',
          baseDataset: 'dblab_pool',
          parent: '',
          dataStateAt: new Date().toISOString(),
          numSnapshots: 1,
          protected: false,
        },
      ],
      error: null,
    })),
    getEngine: vi.fn(async () => ({
      response: { version, edition: 'standard' },
      error: null,
    })),
  }
}

const makeMockV5Transport = (opts: { supabaseCap?: boolean; subclonesCap?: boolean } = {}): V5Transport => ({
  request: vi.fn(async (method: V5HttpMethod, path: string) => {
    if (path === '/status') {
      return json(200, {
        engine: { version: 'v5.0.0' },
        pools: [{ name: 'dblab_pool' }],
        cloning: {
          clones: [
            {
              id: 'clone-1',
              branch: 'main',
              protected: false,
              status: { code: 'OK' },
              db: { username: 'agent', host: 'localhost', port: '6000', dbName: 'app' },
            },
          ],
        },
      })
    }
    if (path === '/api/v5/capabilities') {
      return json(200, {
        zfs: true,
        pg19: Boolean(opts.subclonesCap),
        subclones: Boolean(opts.subclonesCap),
        joe: true,
        supabase: Boolean(opts.supabaseCap),
        cdc: true,
        masking: true,
        pull: true,
        governance: true,
      })
    }
    if (path === '/clone/clone-1/checkpoints') {
      return json(200, [
        { id: 'cp-1', label: 'before-migration', createdAt: new Date().toISOString() },
      ])
    }
    if (path === '/clone/clone-1/subclones') {
      return json(200, [])
    }
    if (path === '/joe/sessions') {
      return json(200, [])
    }
    if (path === '/cdc/status') {
      return json(200, {
        running: true,
        state: 'streaming',
        slot_name: 'dblab_cdc_slot',
        lag_bytes: 2048,
        max_slot_wal_keep_bytes: 1024 * 1024 * 100,
        lag_percent: 0.1,
        events_applied: 420,
        ddl_events_seen: 1,
        applied_lsn: '0/1A2B3C',
        slot_lost: false,
        held_promotion: false,
        hold_reasons: [],
      })
    }
    if (path === '/pull/remotes') {
      return json(200, [
        { name: 'prod-masked', url: 'https://cloud.internal:2345', token_env: 'REMOTE_TOKEN' },
      ])
    }
    if (path.startsWith('/pull/manifest')) {
      return json(200, { branch: 'main', snapshot_name: 'dblab_pool/main@snap-1', masked: true })
    }
    if (path === '/governance/policy') {
      return json(200, {
        maxClonesPerUser: 5,
        maxClonesPerAgent: 3,
        maxStorageBytesPerUser: 10_000_000_000,
        defaultIdleTTLMinutes: 120,
        requireMaskedForAgents: true,
        requireMaskedForPull: true,
        require_network_isolation_for_pii: true,
        allowedMaskingShas: [],
      })
    }
    if (path.startsWith('/governance/provenance')) {
      return json(200, {
        kind: 'clone',
        stamped: true,
        provenance: { masked: true, pgVersion: '17', parentBranch: 'main', lagSeconds: 2 },
      })
    }
    return json(200, {})
  }),
})

const defaultRoutes = {
  createClone: () => '/create-clone',
  createBranch: () => '/create-branch',
  createSnapshot: () => '/create-snapshot',
  clone: (id: string) => `/clone/${id}`,
  branch: (id: string) => `/branch/${id}`,
  branches: () => '/branches',
  snapshot: (id: string) => `/snapshot/${id}`,
}

const renderInstance = ({
  isPlatform = true,
  isAdmin,
  v5,
  renderCurrentTab,
  version = '5.0.0',
}: {
  isPlatform?: boolean
  isAdmin?: boolean
  v5?: { transport: V5Transport; apiUrl?: string; project?: string; theme?: 'light' | 'dark' }
  renderCurrentTab?: number
  version?: string
}) => {
  const api = makeMockApi(version)
  const initialEntry = isPlatform ? '/acme/instances/inst-1/overview' : '/instance'
  const routePath = isPlatform ? '/:org/instances/:instanceId/:tab' : '/instance'

  return render(
    <ThemeProvider theme={theme}>
      <MemoryRouter initialEntries={[initialEntry]}>
        <Route path={routePath}>
          <Instance
            instanceId="inst-1"
            title="Instance"
            api={api}
            routes={defaultRoutes}
            elements={{ breadcrumbs: <div /> }}
            isPlatform={isPlatform}
            isAdmin={isAdmin}
            v5={v5}
            renderCurrentTab={renderCurrentTab}
          />
        </Route>
      </MemoryRouter>
    </ThemeProvider>,
  )
}

describe('DBLab 5 unified Instance navigation (platform-all#1458)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('detects engine versions >= 5.0 accurately', () => {
    expect(isV5EngineVersion('5.0.0')).toBe(true)
    expect(isV5EngineVersion('v5.0.0-alpha.2')).toBe(true)
    expect(isV5EngineVersion('5.1.3+abc')).toBe(true)
    expect(isV5EngineVersion('6.0.0')).toBe(true)
    expect(isV5EngineVersion('4.0.0')).toBe(false)
    expect(isV5EngineVersion('v4.9.9')).toBe(false)
    expect(isV5EngineVersion('3.4.1')).toBe(false)
    expect(isV5EngineVersion('')).toBe(false)
    expect(isV5EngineVersion(undefined)).toBe(false)
  })

  it('renders zero v5 tabs or panels when engine < 5.0 (v5 undefined)', async () => {
    renderInstance({ isPlatform: true, isAdmin: true, v5: undefined, version: '4.0.1' })

    await waitFor(() => {
      expect(screen.getByRole('tab', { name: /Overview/i })).toBeInTheDocument()
    })

    expect(screen.getByRole('tab', { name: /Branches/i })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: /Snapshots/i })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: /Clones/i })).toBeInTheDocument()

    expect(screen.queryByRole('tab', { name: /SQL & Plans/i })).toBeNull()
    expect(screen.queryByRole('tab', { name: /CDC & Masking/i })).toBeNull()
    expect(screen.queryByRole('tab', { name: /Sync & Governance/i })).toBeNull()
    expect(screen.queryByRole('tab', { name: /Tools/i })).toBeNull()
    expect(screen.queryByTestId('v5-overview-connect')).toBeNull()
    expect(screen.queryByTestId('v5-snapshots-note')).toBeNull()
    expect(screen.queryByTestId('v5-clone-savepoints')).toBeNull()
  })

  it('embedded non-admin sees SQL & Plans, Overview Connect + Explain, Snapshots note, clean Clones list, ZERO admin tabs, and ZERO nested tab bars', async () => {
    const transport = makeMockV5Transport({ supabaseCap: false, subclonesCap: false })
    renderInstance({
      isPlatform: true,
      isAdmin: false,
      v5: { transport, project: 'acme-prod', apiUrl: 'https://console.postgres.ai/api' },
    })

    await waitFor(() => {
      expect(screen.getByRole('tab', { name: /SQL & Plans/i })).toBeInTheDocument()
    })

    // Top-level tabs present for non-admin
    expect(screen.getByRole('tab', { name: /Overview/i })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: /Branches/i })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: /Snapshots/i })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: /Clones/i })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: /SQL & Plans/i })).toBeInTheDocument()

    // Admin-only tabs completely absent from DOM
    expect(screen.queryByRole('tab', { name: /CDC & Masking/i })).toBeNull()
    expect(screen.queryByRole('tab', { name: /Sync & Governance/i })).toBeNull()

    // Old / forbidden labels absent
    expect(screen.queryByRole('tab', { name: /Tools/i })).toBeNull()
    expect(screen.queryByText(/Agent Studio/i)).toBeNull()
    expect(screen.queryByText(/Supabase & Gov/i)).toBeNull()
    expect(screen.queryByText(/Try Demo Mode/i)).toBeNull()

    // Strictly ONE top-level tablist (zero nested tab bars)
    expect(document.querySelectorAll('[role="tablist"]').length).toBe(1)

    // Contextual Connect with npx pgai card on Overview with collapsible Explain / Setup guide
    expect(screen.getByTestId('v5-overview-connect')).toBeInTheDocument()
    expect(screen.getByTestId('v5-quick-cli').textContent).toContain('--project acme-prod')
    expect(screen.queryByTestId('v5-connect-setup-guide')).toBeNull()

    fireEvent.click(screen.getByTestId('v5-connect-explain-toggle'))
    expect(screen.getByTestId('v5-connect-setup-guide')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Claude Code' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Cursor' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Codex' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Antigravity' })).toBeInTheDocument()
    expect(document.querySelectorAll('[role="tablist"]').length).toBe(1)

    // Snapshots tab shows crisp 1-line terminology note
    fireEvent.click(screen.getByRole('tab', { name: /Snapshots/i }))
    await waitFor(() => {
      expect(screen.getByTestId('v5-snapshots-note')).toBeInTheDocument()
    })
    expect(screen.getByTestId('v5-snapshots-note').textContent).toContain(
      'Snapshots capture pool-level data states',
    )
    expect(document.querySelectorAll('[role="tablist"]').length).toBe(1)

    // Clones list tab stays clean (Savepoints & Subclones live inside the individual Clone detail page)
    fireEvent.click(screen.getByRole('tab', { name: /Clones/i }))
    await waitFor(() => {
      expect(screen.getByRole('tab', { name: /Clones/i })).toHaveAttribute('aria-selected', 'true')
    })
    expect(screen.queryByTestId('v5-clone-savepoints')).toBeNull()
    expect(screen.queryByTestId('v5-pg18-subclones')).toBeNull()
    expect(document.querySelectorAll('[role="tablist"]').length).toBe(1)

    // SQL & Plans tab renders Embedded Joe with ZERO nested tab bars
    fireEvent.click(screen.getByRole('tab', { name: /SQL & Plans/i }))
    await waitFor(() => {
      expect(screen.getByTestId('v5-sql-plans-panel')).toBeInTheDocument()
    })
    expect(screen.getByText(/Buffers-first plan/i)).toBeInTheDocument()
    expect(document.querySelectorAll('[role="tablist"]').length).toBe(1)
  })

  it('route-guards admin tabs for embedded non-admin users', async () => {
    const transport = makeMockV5Transport()
    renderInstance({
      isPlatform: true,
      isAdmin: false,
      v5: { transport, project: 'acme-prod' },
      renderCurrentTab: TABS_INDEX.CDC_MASKING,
    })

    await waitFor(() => {
      expect(screen.getByTestId('v5-overview-connect')).toBeInTheDocument()
    })
    expect(screen.queryByTestId('v5-cdc-masking-panel')).toBeNull()
    expect(screen.queryByTestId('v5-sync-governance-panel')).toBeNull()
  })

  it('embedded admin sees CDC & Masking and Sync & Governance as top-level tabs with ZERO nested tab bars and ZERO Supabase mentions when disabled', async () => {
    const transport = makeMockV5Transport({ supabaseCap: false, subclonesCap: true })
    renderInstance({
      isPlatform: true,
      isAdmin: true,
      v5: { transport, project: 'acme-prod' },
    })

    await waitFor(() => {
      expect(screen.getByRole('tab', { name: /CDC & Masking/i })).toBeInTheDocument()
    })
    expect(screen.getByRole('tab', { name: /Sync & Governance/i })).toBeInTheDocument()
    expect(document.querySelectorAll('[role="tablist"]').length).toBe(1)

    // Switch to CDC & Masking
    fireEvent.click(screen.getByRole('tab', { name: /CDC & Masking/i }))
    await waitFor(() => {
      expect(screen.getByTestId('v5-cdc-masking-panel')).toBeInTheDocument()
    })
    expect(screen.getByText(/Logical replication & slot health/i)).toBeInTheDocument()
    expect(document.querySelectorAll('[role="tablist"]').length).toBe(1)

    // Switch to Sync & Governance (stacked sections, zero nested tabs, zero Supabase mentions)
    fireEvent.click(screen.getByRole('tab', { name: /Sync & Governance/i }))
    await waitFor(() => {
      expect(screen.getByTestId('v5-sync-governance-panel')).toBeInTheDocument()
    })
    expect(screen.getByText(/Configured remotes/i)).toBeInTheDocument()
    expect(screen.getByText(/Quotas & PII guardrails/i)).toBeInTheDocument()
    expect(screen.queryByText(/Supabase/i)).toBeNull()
    expect(document.querySelectorAll('[role="tablist"]').length).toBe(1)
  })

  it('Clone detail page renders Savepoints & PG18 Subclones pre-selected to that clone on v5, and zero v5 panels on < 5.0', async () => {
    const instV5 = makeMockInstance('5.0.0')
    const cloneV5 = instV5.state!.cloning.clones[0]
    const transport = makeMockV5Transport({ supabaseCap: false, subclonesCap: true })

    const { unmount } = render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/acme/instances/inst-1/clones/clone-1']}>
          <Route path="/:org/instances/:instanceId/clones/:cloneId">
            <Clone
              instanceId="inst-1"
              cloneId="clone-1"
              api={{
                getInstance: vi.fn(async () => ({ response: instV5, error: null })),
                getClone: vi.fn(async () => ({ response: cloneV5, error: null })),
                getSnapshots: vi.fn(async () => ({ response: [], error: null })),
                resetClone: vi.fn(async () => ({ response: true as const, error: null })),
                destroyClone: vi.fn(async () => ({ response: true as const, error: null })),
                updateClone: vi.fn(async () => ({ response: true as const, error: null })),
              }}
              routes={{
                instance: () => '/instance',
                snapshot: (id) => `/snapshot/${id}`,
                createSnapshot: () => '/create-snapshot',
              }}
              elements={{ breadcrumbs: <div /> }}
              isPlatform
              isAdmin={false}
              hasV5
              v5={{ transport, project: 'acme-prod' }}
            />
          </Route>
        </MemoryRouter>
      </ThemeProvider>,
    )

    await waitFor(() => {
      expect(screen.getByTestId('v5-clone-savepoints')).toBeInTheDocument()
    })
    expect(screen.getByText(/Save the clone state in place/i)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /Create savepoint/i })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /Rewind to before-migration/i })).toBeInTheDocument()
    expect(screen.queryByLabelText('Active clone')).toBeNull()
    await waitFor(() => {
      expect(screen.getByTestId('v5-pg18-subclones')).toBeInTheDocument()
    })

    unmount()

    const instV4 = makeMockInstance('4.2.0')
    const cloneV4 = instV4.state!.cloning.clones[0]
    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/acme/instances/inst-1/clones/clone-1']}>
          <Route path="/:org/instances/:instanceId/clones/:cloneId">
            <Clone
              instanceId="inst-1"
              cloneId="clone-1"
              api={{
                getInstance: vi.fn(async () => ({ response: instV4, error: null })),
                getClone: vi.fn(async () => ({ response: cloneV4, error: null })),
                getSnapshots: vi.fn(async () => ({ response: [], error: null })),
                resetClone: vi.fn(async () => ({ response: true as const, error: null })),
                destroyClone: vi.fn(async () => ({ response: true as const, error: null })),
                updateClone: vi.fn(async () => ({ response: true as const, error: null })),
              }}
              routes={{
                instance: () => '/instance',
                snapshot: (id) => `/snapshot/${id}`,
                createSnapshot: () => '/create-snapshot',
              }}
              elements={{ breadcrumbs: <div /> }}
              isPlatform
              isAdmin
              hasV5={false}
            />
          </Route>
        </MemoryRouter>
      </ThemeProvider>,
    )

    await waitFor(() => {
      expect(screen.getByRole('tab', { name: /Overview/i })).toBeInTheDocument()
    })
    expect(screen.queryByTestId('v5-clone-savepoints')).toBeNull()
    expect(screen.queryByTestId('v5-pg18-subclones')).toBeNull()
  })

  it('standalone CE defaults isAdmin=true and renders --engine-url in Connect card', async () => {
    const transport = makeMockV5Transport()
    renderInstance({
      isPlatform: false,
      v5: { transport, apiUrl: 'http://localhost:2345/api' },
    })

    await waitFor(() => {
      expect(screen.getByRole('tab', { name: /SQL & Plans/i })).toBeInTheDocument()
    })
    expect(screen.getByRole('tab', { name: /CDC & Masking/i })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: /Sync & Governance/i })).toBeInTheDocument()
    expect(screen.getByTestId('v5-quick-cli').textContent).toContain('--engine-url http://localhost:2345/api')
    expect(document.querySelectorAll('[role="tablist"]').length).toBe(1)
  })
})
