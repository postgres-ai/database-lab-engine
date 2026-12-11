import React from 'react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route } from 'react-router-dom'
import { ThemeProvider } from '@material-ui/core/styles'

import { theme } from '@postgres.ai/shared/styles/theme'
import type { V5Transport, V5HttpMethod } from '@postgres.ai/shared/v5/transport'
import type { Instance as InstanceEntity } from '@postgres.ai/shared/types/api/entities/instance'
import type { Clone as CloneEntity } from '@postgres.ai/shared/types/api/entities/clone'

import { CreateClone } from './index'
import { getCliCloneStatus, getCliCreateCloneCommand } from './utils'
import type { FormValues } from './useForm'
import { Instance } from '../Instance'
import { TABS_INDEX } from '../Instance/Tabs'
import {
  consumeInstanceClonesDirty,
  hasInstanceClonesDirty,
} from '../Instance/clonesRefreshSignal'
import type { Api as InstanceApi } from '../Instance/stores/Main'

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
        numClones: 0,
        clones: [],
        protectionMaxDurationMinutes: 0,
      },
      retrieving: {
        mode: 'logical',
        status: 'finished',
        alerts: { refreshFailed: undefined },
        lastRefresh: new Date(),
        nextRefresh: null,
        refresh: null,
      },
      pools: [],
      dataSize: 15 * 1024 ** 3,
    },
  } as unknown as InstanceEntity)

const makeMockClone = (id = 'clone-new'): CloneEntity =>
  ({
    id,
    branch: 'main',
    protected: false,
    protectedTillDate: null,
    deleteAt: '',
    deleteAtDate: null,
    createdAt: new Date().toISOString(),
    createdAtDate: new Date(),
    status: { code: 'OK', message: 'Clone is ready' },
    db: {
      connStr: 'postgresql://agent@localhost:6001/app',
      host: 'localhost',
      port: '6001',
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
      physicalSize: 1024 * 1024,
      logicalSize: 1024 * 1024 * 500,
      branch: 'main',
      message: 'Initial snapshot',
      dataset: 'dblab_pool/main',
      protected: false,
    },
    metadata: {
      cloneDiffSize: 0,
      logicalSize: 1024 * 1024 * 500,
      cloningTime: 0.9,
      maxIdleMinutes: 120,
    },
  } as unknown as CloneEntity)

describe('CreateClone CLI command utils', () => {
  const baseValues: FormValues = {
    branch: 'main',
    dataset: 'dblab_pool',
    cloneId: 'pr-42',
    snapshotId: '',
    dbUser: 'devuser',
    dbPassword: 'Strong#Password123!',
    protectionDurationMinutes: 'none',
    subcloneCount: 0,
  }

  it('renders real org and project without blank lines when optional flags are omitted', () => {
    const cmd = getCliCreateCloneCommand(baseValues, false, {
      org: 'acme',
      project: 'acme-prod',
    })

    expect(cmd).toContain('PGAI_CLONE_DB_PASSWORD=******************* npx pgai dblab clone create')
    expect(cmd).toContain("--db-user 'devuser'")
    expect(cmd).toContain("--id 'pr-42'")
    expect(cmd).toContain("--project 'acme-prod'")
    expect(cmd).toContain("--org 'acme'")
    expect(cmd).not.toContain('<PROJECT>')
    expect(cmd).not.toContain('--snapshot')
    expect(cmd).not.toContain('--protected')
    expect(cmd).not.toContain('\n\n')
  })

  it('appends pgai dblab subclone create when subcloneCount > 0', () => {
    const cmd = getCliCreateCloneCommand(
      {
        ...baseValues,
        snapshotId: 'snap-123',
        protectionDurationMinutes: '60',
        subcloneCount: 4,
      },
      true,
      { org: 'acme', project: 'acme-prod' },
    )

    expect(cmd).toContain("PGAI_CLONE_DB_PASSWORD='Strong#Password123!' npx pgai dblab clone create")
    expect(cmd).toContain("--snapshot 'snap-123'")
    expect(cmd).toContain('--protected')
    expect(cmd).toContain(
      "\n\nnpx pgai dblab subclone create 'pr-42' --count 4 --project 'acme-prod' --org 'acme'",
    )
  })

  it('renders real org and project in getCliCloneStatus', () => {
    expect(
      getCliCloneStatus('pr-42', { org: 'acme', project: 'acme-prod' }),
    ).toBe("npx pgai dblab clone status 'pr-42' --project 'acme-prod' --org 'acme'")

    expect(getCliCloneStatus('')).toBe(
      'npx pgai dblab clone status "<CLONE_ID>" --project "<PROJECT>"',
    )
  })
})

describe('CreateClone v5 gating, subclones, tabs, and auto-refresh', () => {
  beforeEach(() => {
    consumeInstanceClonesDirty('inst-1')
  })

  const makeApi = (version = '5.0.0') => {
    const inst = makeMockInstance(version)
    const clone = makeMockClone('clone-new')
    return {
      getInstance: vi.fn(async () => ({ response: inst, error: null })),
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
      getSnapshots: vi.fn(async () => ({
        response: [clone.snapshot!],
        error: null,
      })),
      createClone: vi.fn(async () => ({ response: clone, error: null })),
      getClone: vi.fn(async () => ({ response: clone, error: null })),
      refreshInstance: vi.fn(async () => ({ response: true, error: null })),
    }
  }

  it('shows PG18 subclones field and v5 tabs for v5 engines, and hides them for < 5.0', async () => {
    const transport: V5Transport = {
      request: vi.fn(async () => json(200, { subclones: [] })),
    }
    const apiV5 = makeApi('5.0.0')

    const { unmount } = render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/acme/instances/inst-1/clones/add']}>
          <Route path="/:org/instances/:instanceId/clones/add">
            <CreateClone
              instanceId="inst-1"
              isPlatform
              org="acme"
              project="acme-prod"
              isAdmin
              v5={{ transport, project: 'acme-prod' }}
              routes={{ clone: (id) => `/acme/instances/inst-1/clones/${id}` }}
              api={apiV5}
              elements={{ breadcrumbs: <div>crumbs</div> }}
            />
          </Route>
        </MemoryRouter>
      </ThemeProvider>,
    )

    await waitFor(() =>
      expect(screen.getByLabelText('Pre-create PG18 subclones (count)')).toBeTruthy(),
    )
    expect(screen.getByText('SQL & Plans')).toBeTruthy()
    expect(screen.getByText('CDC & Masking')).toBeTruthy()
    expect(screen.getByText('Sync & Governance')).toBeTruthy()

    unmount()

    const apiV4 = makeApi('4.0.0')
    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/acme/instances/inst-1/clones/add']}>
          <Route path="/:org/instances/:instanceId/clones/add">
            <CreateClone
              instanceId="inst-1"
              isPlatform
              org="acme"
              project="acme-prod"
              routes={{ clone: (id) => `/acme/instances/inst-1/clones/${id}` }}
              api={apiV4}
              elements={{ breadcrumbs: <div>crumbs</div> }}
            />
          </Route>
        </MemoryRouter>
      </ThemeProvider>,
    )

    await waitFor(() => expect(screen.getByLabelText('Clone ID')).toBeTruthy())
    expect(screen.queryByLabelText('Pre-create PG18 subclones (count)')).toBeNull()
    expect(screen.queryByText('SQL & Plans')).toBeNull()
    expect(screen.queryByText('CDC & Masking')).toBeNull()
    expect(screen.queryByText('Sync & Governance')).toBeNull()
  })

  it('mints PG18 subclones after clone creation and marks instance clones dirty', async () => {
    const calls: Array<{ method: V5HttpMethod; path: string; body: unknown }> = []
    const transport: V5Transport = {
      request: vi.fn(async (method: V5HttpMethod, path: string, body?: unknown) => {
        calls.push({ method, path, body })
        return json(201, { subclones: [{ name: 'db_1' }, { name: 'db_2' }] })
      }),
    }
    const api = makeApi('5.0.0')
    const onCloneCreated = vi.fn()

    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/acme/instances/inst-1/clones/add']}>
          <Route path="/:org/instances/:instanceId/clones/add">
            <CreateClone
              instanceId="inst-1"
              isPlatform
              org="acme"
              project="acme-prod"
              v5={{ transport, project: 'acme-prod' }}
              routes={{ clone: (id) => `/acme/instances/inst-1/clones/${id}` }}
              api={api}
              elements={{ breadcrumbs: <div>crumbs</div> }}
              onCloneCreated={onCloneCreated}
            />
          </Route>
        </MemoryRouter>
      </ThemeProvider>,
    )

    await waitFor(() => expect(screen.getByLabelText('Clone ID')).toBeTruthy())

    fireEvent.change(screen.getByLabelText('Clone ID'), { target: { value: 'clone-new' } })
    fireEvent.change(screen.getByLabelText('Database username *'), { target: { value: 'dev' } })
    fireEvent.change(screen.getByLabelText('Database password *'), {
      target: { value: 'Very$tr0ngP@ssword!2026' },
    })
    fireEvent.change(screen.getByLabelText('Pre-create PG18 subclones (count)'), {
      target: { value: '2' },
    })

    fireEvent.click(screen.getByRole('button', { name: 'Create clone' }))

    await waitFor(() => expect(calls.length).toBe(1))
    expect(calls[0].method).toBe('POST')
    expect(calls[0].path).toBe('/clone/clone-new/subclones')
    expect(JSON.parse(String(calls[0].body))).toEqual({ count: 2 })
    expect(api.refreshInstance).toHaveBeenCalledWith({ instanceId: 'inst-1' })
    expect(onCloneCreated).toHaveBeenCalledWith('clone-new')
    expect(hasInstanceClonesDirty('inst-1')).toBe(true)
  })

  it('surfaces a non-fatal warning when subclone minting fails (e.g. PG < 18)', async () => {
    const transport: V5Transport = {
      request: vi.fn(async () =>
        json(400, { message: 'subclones require PostgreSQL 18 or newer' }),
      ),
    }
    const api = makeApi('5.0.0')

    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/acme/instances/inst-1/clones/add']}>
          <Route path="/:org/instances/:instanceId/clones/add">
            <CreateClone
              instanceId="inst-1"
              isPlatform
              org="acme"
              project="acme-prod"
              v5={{ transport, project: 'acme-prod' }}
              routes={{ clone: (id) => `/acme/instances/inst-1/clones/${id}` }}
              api={api}
              elements={{ breadcrumbs: <div>crumbs</div> }}
            />
          </Route>
        </MemoryRouter>
      </ThemeProvider>,
    )

    await waitFor(() => expect(screen.getByLabelText('Clone ID')).toBeTruthy())

    fireEvent.change(screen.getByLabelText('Clone ID'), { target: { value: 'clone-new' } })
    fireEvent.change(screen.getByLabelText('Database username *'), { target: { value: 'dev' } })
    fireEvent.change(screen.getByLabelText('Database password *'), {
      target: { value: 'Very$tr0ngP@ssword!2026' },
    })
    fireEvent.change(screen.getByLabelText('Pre-create PG18 subclones (count)'), {
      target: { value: '3' },
    })

    fireEvent.click(screen.getByRole('button', { name: 'Create clone' }))

    await waitFor(() => expect(screen.getByRole('alert')).toBeTruthy())
    expect(screen.getByRole('alert').textContent).toContain('subclones require PostgreSQL 18 or newer')
    expect(screen.getByRole('button', { name: 'Open clone' })).toBeTruthy()
  })

  it('auto-refreshes instance state when returning to Clones after clone creation', async () => {
    const transport: V5Transport = {
      request: vi.fn(async () => json(200, { subclones: [] })),
    }
    const createApi = makeApi('5.0.0')

    const { unmount } = render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/acme/instances/inst-1/clones/add']}>
          <Route path="/:org/instances/:instanceId/clones/add">
            <CreateClone
              instanceId="inst-1"
              isPlatform
              org="acme"
              project="acme-prod"
              v5={{ transport, project: 'acme-prod' }}
              routes={{ clone: (id) => `/acme/instances/inst-1/clones/${id}` }}
              api={createApi}
              elements={{ breadcrumbs: <div>crumbs</div> }}
            />
          </Route>
        </MemoryRouter>
      </ThemeProvider>,
    )

    await waitFor(() => expect(screen.getByLabelText('Clone ID')).toBeTruthy())
    fireEvent.change(screen.getByLabelText('Clone ID'), { target: { value: 'clone-new' } })
    fireEvent.change(screen.getByLabelText('Database username *'), { target: { value: 'dev' } })
    fireEvent.change(screen.getByLabelText('Database password *'), {
      target: { value: 'Very$tr0ngP@ssword!2026' },
    })
    fireEvent.click(screen.getByRole('button', { name: 'Create clone' }))

    await waitFor(() => expect(hasInstanceClonesDirty('inst-1')).toBe(true))
    unmount()

    const refreshedInst = makeMockInstance('5.0.0')
    refreshedInst.state!.cloning.clones = [makeMockClone('clone-new')]
    const instanceApi: InstanceApi = {
      getInstance: vi.fn(async () => ({ response: refreshedInst, error: null })),
      refreshInstance: vi.fn(async () => ({ response: true, error: null })),
      getSnapshots: vi.fn(async () => ({ response: [], error: null })),
      getBranches: vi.fn(async () => ({ response: [], error: null })),
      getEngine: vi.fn(async () => ({
        response: { version: '5.0.0', edition: 'standard' },
        error: null,
      })),
    }

    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/acme/instances/inst-1/clones']}>
          <Route path="/:org/instances/:instanceId/clones">
            <Instance
              instanceId="inst-1"
              title="DBLab instance #inst-1"
              isPlatform
              renderCurrentTab={TABS_INDEX.CLONES}
              routes={{
                createClone: () => '/acme/instances/inst-1/clones/add',
                createBranch: () => '/acme/instances/inst-1/branches/add',
                createSnapshot: () => '/acme/instances/inst-1/snapshots/add',
                clone: (id) => `/acme/instances/inst-1/clones/${id}`,
                branch: (id) => `/acme/instances/inst-1/branches/${id}`,
                branches: () => '/acme/instances/inst-1/branches',
                snapshot: (id) => `/acme/instances/inst-1/snapshots/${id}`,
              }}
              api={instanceApi}
              elements={{ breadcrumbs: <div>crumbs</div> }}
            />
          </Route>
        </MemoryRouter>
      </ThemeProvider>,
    )

    await waitFor(() =>
      expect(instanceApi.refreshInstance).toHaveBeenCalledWith({ instanceId: 'inst-1' }),
    )
    await waitFor(() =>
      expect(screen.getAllByText('clone-new').length).toBeGreaterThan(0),
    )
    expect(hasInstanceClonesDirty('inst-1')).toBe(false)
  })
})
