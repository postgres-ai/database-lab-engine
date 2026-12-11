import React from 'react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route } from 'react-router-dom'
import { ThemeProvider } from '@material-ui/core/styles'

import { theme } from '@postgres.ai/shared/styles/theme'
import type { Instance as InstanceEntity } from '@postgres.ai/shared/types/api/entities/instance'

import { Instance } from './index'
import { MainStore } from './stores/Main'
import { Clone } from '../Clone'
import { CreateClone } from '../CreateClone'
import { SnapshotPage } from '../Snapshots/Snapshot'
import { CreateSnapshotPage } from '../CreateSnapshot'
import { BranchesPage } from '../Branches/Branch'
import { CreateBranchPage } from '../CreateBranch'

const makeMockInstance = (version: string): InstanceEntity =>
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
      pools: [],
      dataSize: 15 * 1024 ** 3,
    },
  } as unknown as InstanceEntity)

const normalizeTabLabels = (): string[] =>
  screen
    .getAllByRole('tab')
    .map((el) => (el.textContent ?? '').replace(/^[^\w]+/, '').trim())

const EXPECTED_V5_ADMIN = [
  'Overview',
  'Branches',
  'Snapshots',
  'Clones',
  'SQL & Plans',
  'CDC & Masking',
  'Sync & Governance',
]

const EXPECTED_V5_NON_ADMIN = [
  'Overview',
  'Branches',
  'Snapshots',
  'Clones',
  'SQL & Plans',
]

const EXPECTED_V4 = ['Overview', 'Branches', 'Snapshots', 'Clones']

const renderWithRouter = (ui: React.ReactElement) =>
  render(
    <ThemeProvider theme={theme}>
      <MemoryRouter initialEntries={['/acme/instances/inst-1/overview']}>
        <Route path="/:org/instances/:instanceId/:tab">{ui}</Route>
      </MemoryRouter>
    </ThemeProvider>,
  )

type Scenario = {
  label: string
  hasV5: boolean
  isAdmin: boolean
  version: string
  expected: string[]
}

const SCENARIOS: Scenario[] = [
  {
    label: 'v5 embedded admin',
    hasV5: true,
    isAdmin: true,
    version: '5.0.0',
    expected: EXPECTED_V5_ADMIN,
  },
  {
    label: 'v5 embedded non-admin',
    hasV5: true,
    isAdmin: false,
    version: '5.0.0',
    expected: EXPECTED_V5_NON_ADMIN,
  },
  {
    label: '< 5.0 embedded (4.x invariance)',
    hasV5: false,
    isAdmin: true,
    version: '4.2.0',
    expected: EXPECTED_V4,
  },
]

describe('Instance sub-page tabs alignment & < 5.0 invariance', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  for (const s of SCENARIOS) {
    describe(s.label, () => {
      it('Instance renders expected tab list', async () => {
        const inst = makeMockInstance(s.version)
        renderWithRouter(
          <Instance
            instanceId="inst-1"
            title="Instance"
            api={{
              getInstance: vi.fn(async () => ({ response: inst, error: null })),
              getSnapshots: vi.fn(async () => ({ response: [], error: null })),
              getBranches: vi.fn(async () => ({ response: [], error: null })),
            }}
            routes={{
              createClone: () => '/create-clone',
              createBranch: () => '/create-branch',
              createSnapshot: () => '/create-snapshot',
              clone: (id) => `/clone/${id}`,
              branch: (id) => `/branch/${id}`,
              branches: () => '/branches',
              snapshot: (id) => `/snapshot/${id}`,
            }}
            elements={{ breadcrumbs: <div /> }}
            isPlatform
            hasV5={s.hasV5}
            isAdmin={s.isAdmin}
          />,
        )

        await waitFor(() => {
          expect(screen.getByRole('tab', { name: /Overview/i })).toBeInTheDocument()
        })
        expect(normalizeTabLabels()).toEqual(s.expected)
      })

      it('Clone renders expected tab list', async () => {
        const inst = makeMockInstance(s.version)
        const clone = inst.state!.cloning.clones[0]
        renderWithRouter(
          <Clone
            instanceId="inst-1"
            cloneId="clone-1"
            api={{
              getInstance: vi.fn(async () => ({ response: inst, error: null })),
              getClone: vi.fn(async () => ({ response: clone, error: null })),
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
            hasV5={s.hasV5}
            isAdmin={s.isAdmin}
          />,
        )

        await waitFor(() => {
          expect(screen.getByRole('tab', { name: /Overview/i })).toBeInTheDocument()
        })
        expect(normalizeTabLabels()).toEqual(s.expected)
      })

      it('CreateClone renders expected tab list', async () => {
        const inst = makeMockInstance(s.version)
        renderWithRouter(
          <CreateClone
            instanceId="inst-1"
            api={{
              getInstance: vi.fn(async () => ({ response: inst, error: null })),
              getBranches: vi.fn(async () => ({ response: [], error: null })),
              getSnapshots: vi.fn(async () => ({ response: [], error: null })),
              createClone: vi.fn(async () => ({ response: null, error: null })),
              getClone: vi.fn(async () => ({ response: null, error: null })),
            }}
            routes={{ clone: (id) => `/clone/${id}` }}
            elements={{ breadcrumbs: <div /> }}
            isPlatform
            hasV5={s.hasV5}
            isAdmin={s.isAdmin}
          />,
        )

        await waitFor(() => {
          expect(screen.getByRole('tab', { name: /Overview/i })).toBeInTheDocument()
        })
        expect(normalizeTabLabels()).toEqual(s.expected)
      })

      it('SnapshotPage renders expected tab list', async () => {
        const inst = makeMockInstance(s.version)
        const snap = inst.state!.cloning.clones[0].snapshot!
        renderWithRouter(
          <SnapshotPage
            instanceId="inst-1"
            snapshotId="snap-1"
            api={{
              getSnapshots: vi.fn(async () => ({ response: [snap], error: null })),
              getBranchSnapshot: vi.fn(async () => ({
                response: { branch: ['main'], message: 'Initial snapshot' },
                error: null,
              })),
              destroySnapshot: vi.fn(async () => ({ response: true, error: null })),
            }}
            routes={{
              snapshot: () => '/snapshot',
              snapshots: () => '/snapshots',
              branch: (b) => `/branch/${b}`,
              clone: (c) => `/clone/${c}`,
              createClone: () => '/create-clone',
            }}
            elements={{ breadcrumbs: <div /> }}
            isPlatform
            hasV5={s.hasV5}
            isAdmin={s.isAdmin}
          />,
        )

        await waitFor(() => {
          expect(screen.getByRole('tab', { name: /Overview/i })).toBeInTheDocument()
        })
        expect(normalizeTabLabels()).toEqual(s.expected)
      })

      it('CreateSnapshotPage renders expected tab list', async () => {
        const inst = makeMockInstance(s.version)
        renderWithRouter(
          <CreateSnapshotPage
            instanceId="inst-1"
            api={{
              getInstance: vi.fn(async () => ({ response: inst, error: null })),
              createSnapshot: vi.fn(async () => ({ response: null, error: null })),
            }}
            routes={{ snapshot: (id) => `/snapshot/${id}` }}
            elements={{ breadcrumbs: <div /> }}
            isPlatform
            hasV5={s.hasV5}
            isAdmin={s.isAdmin}
          />,
        )

        await waitFor(() => {
          expect(screen.getByRole('tab', { name: /Overview/i })).toBeInTheDocument()
        })
        expect(normalizeTabLabels()).toEqual(s.expected)
      })

      it('BranchesPage renders expected tab list', async () => {
        renderWithRouter(
          <BranchesPage
            instanceId="inst-1"
            branchId="main"
            api={{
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
              deleteBranch: vi.fn(async () => ({ response: null, error: null })),
              getSnapshotList: vi.fn(async () => ({ response: [], error: null })),
            }}
            routes={{
              branch: () => '/branch',
              branches: () => '/branches',
              snapshot: (id) => `/snapshot/${id}`,
              createClone: () => '/create-clone',
            }}
            elements={{ breadcrumbs: <div /> }}
            isPlatform
            hasV5={s.hasV5}
            isAdmin={s.isAdmin}
          />,
        )

        await waitFor(() => {
          expect(screen.getByRole('tab', { name: /Overview/i })).toBeInTheDocument()
        })
        expect(normalizeTabLabels()).toEqual(s.expected)
      })

      it('CreateBranchPage renders expected tab list', async () => {
        renderWithRouter(
          <CreateBranchPage
            instanceId="inst-1"
            api={{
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
              createBranch: vi.fn(async () => ({ response: null, error: null })),
              getSnapshots: vi.fn(async () => ({ response: [], error: null })),
            }}
            routes={{ branch: (name) => `/branch/${name}` }}
            elements={{ breadcrumbs: <div /> }}
            isPlatform
            hasV5={s.hasV5}
            isAdmin={s.isAdmin}
          />,
        )

        await waitFor(() => {
          expect(screen.getByRole('tab', { name: /Overview/i })).toBeInTheDocument()
        })
        expect(normalizeTabLabels()).toEqual(s.expected)
      })
    })
  }

  it('MainStore guards undefined api without throwing on load or reload', async () => {
    const store = new MainStore(undefined as unknown as ConstructorParameters<typeof MainStore>[0])
    expect(() => store.load('inst-1', true, { refresh: true })).not.toThrow()
    expect(() => store.reload('inst-1')).not.toThrow()
    // Let any microtasks settle without unhandled rejections.
    await new Promise((resolve) => setTimeout(resolve, 10))
    expect(store.instance).toBeNull()
  })
})
