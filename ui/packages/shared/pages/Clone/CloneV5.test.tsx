import React from 'react'
import { describe, it, expect, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route } from 'react-router-dom'
import { ThemeProvider } from '@material-ui/core/styles'

import { theme } from '@postgres.ai/shared/styles/theme'
import type { V5Transport, V5HttpMethod } from '@postgres.ai/shared/v5/transport'
import type { Instance as InstanceEntity } from '@postgres.ai/shared/types/api/entities/instance'
import type { Clone as CloneEntity } from '@postgres.ai/shared/types/api/entities/clone'
import {
  v5AgentPrompt,
  v5CloneCreateCommand,
  v5CloneDestroyCommand,
  v5CloneProtectCommand,
  v5CloneResetCommand,
  v5CloneStatusCommand,
  v5SnapshotCreateCommand,
  v5SshTunnelCommands,
  v5SubcloneCreateCommand,
} from '@postgres.ai/shared/v5/lib/cli'

import { Clone } from './index'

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
    sshServerUrl: 'ubuntu@dblab.acme.internal',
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

const makeMockClone = (id = 'clone-1'): CloneEntity =>
  ({
    id,
    branch: 'main',
    protected: false,
    protectedTillDate: null,
    deleteAt: '',
    deleteAtDate: null,
    createdAt: '2026-12-11T10:00:00Z',
    createdAtDate: new Date('2026-12-11T10:00:00Z'),
    dbVersion: '18.1',
    status: { code: 'OK', message: 'Clone is ready to accept Postgres connections.' },
    db: {
      connStr: 'postgresql://agent@dblab.acme.internal:6001/app',
      host: 'dblab.acme.internal',
      port: '6001',
      username: 'agent',
      password: '',
      dbName: 'app',
    },
    snapshot: {
      id: 'dblab_pool/main@snap-1',
      createdAt: '2026-12-11T09:00:00Z',
      createdAtDate: new Date('2026-12-11T09:00:00Z'),
      dataStateAt: '2026-12-11T09:00:00Z',
      dataStateAtDate: new Date('2026-12-11T09:00:00Z'),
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
      cloneDiffSize: 2 * 1024 * 1024,
      logicalSize: 1024 * 1024 * 500,
      cloningTime: 0.85,
      maxIdleMinutes: 120,
    },
  } as unknown as CloneEntity)

describe('v5 CLI command builders', () => {
  it('formats embedded commands with multi-line continuations and always includes --org and --project', () => {
    const target = { embedded: true, org: 'acme', project: 'acme-prod' }

    const create = v5CloneCreateCommand(
      {
        branch: 'main',
        dataset: 'dblab_pool',
        cloneId: 'pr-42',
        snapshotId: 'snap-1',
        dbUser: 'dev',
        dbPassword: 'Secret!Password99',
        protectionDurationMinutes: '60',
        subcloneCount: 4,
      },
      false,
      target,
    )

    expect(create.display).toContain("PGAI_CLONE_DB_PASSWORD='••••••••' npx pgai dblab clone create \\")
    expect(create.display).toContain("  --org 'acme' \\\n  --project 'acme-prod'")
    expect(create.copy).toContain("PGAI_CLONE_DB_PASSWORD='Secret!Password99'")
    expect(create.copy).not.toContain('••••••••')

    const subclone = v5SubcloneCreateCommand('pr-42', 4, target)
    expect(subclone).toContain("npx pgai dblab subclone create 'pr-42' \\")
    expect(subclone).toContain('  --count 4 \\')
    expect(subclone).toContain("  --org 'acme' \\\n  --project 'acme-prod'")

    for (const cmd of [
      v5CloneStatusCommand('pr-42', target),
      v5CloneResetCommand('pr-42', target),
      v5CloneDestroyCommand('pr-42', target),
      v5CloneProtectCommand('pr-42', true, target),
      v5CloneProtectCommand('pr-42', false, target),
      v5SnapshotCreateCommand('pr-42', target),
    ]) {
      expect(cmd).toContain("  --org 'acme'")
      expect(cmd).toContain("  --project 'acme-prod'")
      expect(cmd).toContain(' \\\n  ')
    }
  })

  it('uses quoted "<ORG>" and "<PROJECT>" placeholders in embedded mode when context is missing', () => {
    const cmd = v5CloneResetCommand('pr-42', { embedded: true })
    expect(cmd).toContain('--org "<ORG>"')
    expect(cmd).toContain('--project "<PROJECT>"')
  })

  it('omits --org in standalone CE mode and uses --engine-url when provided', () => {
    const cmd = v5CloneResetCommand('pr-42', {
      embedded: false,
      apiUrl: 'http://localhost:2345/api',
    })
    expect(cmd).toContain("--engine-url 'http://localhost:2345/api'")
    expect(cmd).not.toContain('--org')
    expect(cmd).not.toContain('--project')
  })

  it('builds forward-only SSH tunnel command and Agent prompt', () => {
    const inst = makeMockInstance('5.0.0')
    const clone = makeMockClone('clone-1')
    const ssh = v5SshTunnelCommands(inst, clone)
    expect(ssh).not.toBeNull()
    expect(ssh!.tunnel).toBe('ssh -N -L 6001:127.0.0.1:6001 \\\n  dblab-tunnel@dblab.acme.internal')
    expect(ssh!.psql).toBe("psql 'postgresql://agent@127.0.0.1:6001/app'")

    const prompt = v5AgentPrompt({
      cloneId: 'clone-1',
      dsn: 'postgresql://agent@dblab.acme.internal:6001/app',
      target: { embedded: true, org: 'acme', project: 'acme-prod' },
    })
    expect(prompt).toContain('clone-1')
    expect(prompt).toContain("--org 'acme'")
    expect(prompt).toContain("--project 'acme-prod'")
    expect(prompt).toContain('savepoint create')
    expect(prompt).toContain('savepoint rewind')
  })
})

describe('Clone v5 modernized page and strict < 5.0 gating', () => {
  const makeTransport = (): V5Transport => ({
    request: vi.fn(async (_method: V5HttpMethod, path: string) => {
      if (path === '/status') {
        return json(200, {
          engine: { version: '5.0.0' },
          pools: [{ name: 'dblab_pool' }],
          cloning: {
            clones: [
              {
                id: 'clone-1',
                branch: 'main',
                protected: false,
                status: { code: 'OK' },
                db: { username: 'agent', host: 'dblab.acme.internal', port: '6001', dbName: 'app' },
              },
            ],
          },
        })
      }
      if (path === '/api/v5/capabilities') {
        return json(200, { zfs: true, pg19: true, subclones: true })
      }
      if (path === '/clone/clone-1/checkpoints') {
        return json(200, [
          { id: 'cp-1', label: 'before-migration', createdAt: '2026-12-11T10:00:00Z' },
        ])
      }
      if (path === '/clone/clone-1/subclones') {
        return json(200, [
          {
            name: 'worker_1',
            cloneId: 'clone-1',
            templateDb: 'app',
            createdAt: '2026-12-11T10:02:00Z',
            dsn: 'postgresql://agent@dblab.acme.internal:6001/worker_1',
            status: 'ready',
          },
        ])
      }
      return json(200, {})
    }),
  })

  it('renders modernized CloneV5 with Agent | psql | SSH tunnel tabs, wrapped CLI with --org/--project, Savepoints, and PG18 subclones on v5', async () => {
    const inst = makeMockInstance('5.0.0')
    const clone = makeMockClone('clone-1')
    const transport = makeTransport()

    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/acme/instances/inst-1/clones/clone-1']}>
          <Route path="/:org/instances/:instanceId/clones/:cloneId">
            <Clone
              instanceId="inst-1"
              cloneId="clone-1"
              isPlatform
              org="acme"
              project="acme-prod"
              hasV5
              v5={{ transport, org: 'acme', project: 'acme-prod', theme: 'dark' }}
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
            />
          </Route>
        </MemoryRouter>
      </ThemeProvider>,
    )

    await waitFor(() => expect(screen.getByTestId('v5-clone-page')).toBeInTheDocument())
    expect(screen.getByTestId('v5-clone-page')).toHaveAttribute('data-theme', 'dark')

    // Default connection tab is Agent
    expect(screen.getByTestId('v5-connect-agent')).toBeInTheDocument()
    expect(screen.getByTestId('v5-connect-agent').textContent).toContain("--org 'acme'")
    expect(screen.getByTestId('v5-connect-agent').textContent).toContain("--project 'acme-prod'")

    // Switch to psql tab (JDBC is in its own tab)
    fireEvent.click(screen.getByRole('button', { name: 'psql' }))
    expect(screen.getByTestId('v5-connect-psql')).toBeInTheDocument()
    expect(screen.getByTestId('v5-connect-psql').textContent).toContain(
      'postgresql://agent@dblab.acme.internal:6001/app',
    )
    expect(screen.getByTestId('v5-connect-psql').textContent).not.toContain('jdbc:postgresql://')

    // Switch to SSH tunnel tab
    fireEvent.click(screen.getByRole('button', { name: 'SSH tunnel' }))
    expect(screen.getByTestId('v5-connect-ssh')).toBeInTheDocument()
    expect(screen.getByTestId('v5-connect-ssh').textContent).toContain('ssh -N -L 6001:127.0.0.1:6001')
    expect(screen.getByTestId('v5-connect-ssh').textContent).toContain('dblab-tunnel@dblab.acme.internal')

    // Switch to JDBC tab
    fireEvent.click(screen.getByRole('button', { name: 'JDBC' }))
    expect(screen.getByTestId('v5-connect-jdbc')).toBeInTheDocument()
    expect(screen.getByTestId('v5-connect-jdbc').textContent).toContain(
      'jdbc:postgresql://dblab.acme.internal:6001/DBNAME?user=agent',
    )

    // CLI snippet includes --org and --project
    expect(screen.getByTestId('v5-clone-cli-snippet').textContent).toContain("--org 'acme'")
    expect(screen.getByTestId('v5-clone-cli-snippet').textContent).toContain("--project 'acme-prod'")

    // Savepoints & PG18 subclones present
    await waitFor(() => expect(screen.getByTestId('v5-clone-savepoints')).toBeInTheDocument())
    await waitFor(() => expect(screen.getByTestId('v5-pg18-subclones')).toBeInTheDocument())
    expect(screen.getByText('worker_1')).toBeInTheDocument()
  })

  it('keeps legacy Clone layout untouched when engine version < 5.0', async () => {
    const instV4 = makeMockInstance('4.2.0')
    const cloneV4 = makeMockClone('clone-1')

    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/acme/instances/inst-1/clones/clone-1']}>
          <Route path="/:org/instances/:instanceId/clones/:cloneId">
            <Clone
              instanceId="inst-1"
              cloneId="clone-1"
              isPlatform
              org="acme"
              project="acme-prod"
              hasV5={false}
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
            />
          </Route>
        </MemoryRouter>
      </ThemeProvider>,
    )

    await waitFor(() => expect(screen.getByText('Reset clone using CLI')).toBeInTheDocument())
    expect(screen.queryByTestId('v5-clone-page')).toBeNull()
    expect(screen.queryByTestId('v5-clone-savepoints')).toBeNull()
  })
})
