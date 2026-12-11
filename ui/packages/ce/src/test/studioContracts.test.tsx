import { describe, it, expect, vi, beforeEach } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'

const { request } = vi.hoisted(() => ({ request: vi.fn() }))

vi.mock('helpers/request', () => ({ request }))

import {
  analyzeMigration,
  createCheckpoint,
  deleteCheckpoint,
  deleteSupabaseStack,
  explainQuery,
  getCapabilities,
  getDiff,
  getStudioStatus,
  getSupabaseState,
  listCheckpoints,
  listMail,
  rewindCheckpoint,
  updateSupabaseStack,
  verifyMigration,
} from 'api/v5/client'
import { Studio } from 'App/Studio'
import { Findings, LockMeterRow, VerdictBanner } from 'App/Studio/panels/Verdicts'
import { MailInbox } from 'App/Studio/panels/Supabase'
import { VerifyResult } from 'App/Studio/lib/verdict'

const json = (status: number, body: unknown, statusText = '') =>
  new Response(JSON.stringify(body), { status, statusText })

// Verbatim Go engine JSON fixtures matching engine/internal/srv/v5, engine/internal/joe, and engine/pkg/models.
const GO_CAPABILITIES_ENVELOPE = {
  ok: true,
  requestId: 'req-v5-001',
  exitCode: 0,
  data: {
    apiVersion: 'v5',
    basePath: '/api/v5',
    openapi: '/api/openapi-v5.yaml',
    engine: { version: 'v5.0.0', edition: 'community' },
    runtime: {
      postgres: {
        dockerImage: 'postgresai/extended-postgres:19',
        major: 19,
        supportedMajors: [14, 15, 16, 17, 18, 19],
        cloneUpgradeTarget: 19,
      },
      pools: [{ name: 'dblab_pool', mode: 'zfs', status: 'active' }],
    },
    features: [
      { id: 'joe', status: 'available', endpoints: [{ method: 'POST', path: '/joe/explain', available: true }] },
      { id: 'supabase', status: 'partial', endpoints: [{ method: 'GET', path: '/supabase/branch/{id}/stack', available: true }] },
      { id: 'checkpoints', status: 'available', endpoints: [{ method: 'POST', path: '/clone/{id}/checkpoint', available: true }] },
      { id: 'migration-verdicts', status: 'available', endpoints: [{ method: 'POST', path: '/clone/{id}/verify-migration', available: true }] },
      { id: 'diff', status: 'available', endpoints: [{ method: 'POST', path: '/diff', available: true }] },
      { id: 'subclones', status: 'unavailable', endpoints: [{ method: 'GET', path: '/clone/{id}/subclones', available: false }] },
      { id: 'pull', status: 'available', endpoints: [{ method: 'GET', path: '/pull/remotes', available: true }] },
    ],
  },
}

const CLONE_PRIMARY = {
  id: 'clone-alpha-01',
  branch: 'feature/orders',
  status: { code: 'OK', message: 'Clone is ready to accept Postgres connections.' },
  db: { username: 'dblab', host: 'localhost', port: '6000', dbName: 'app' },
}

const CLONE_TARGET = {
  id: 'clone-beta-02',
  branch: 'main',
  status: { code: 'OK', message: 'Clone is ready to accept Postgres connections.' },
  db: { username: 'dblab', host: 'localhost', port: '6001', dbName: 'app' },
}

const GO_STATUS = {
  engine: { version: 'v5.0.0' },
  cloning: { clones: [CLONE_PRIMARY, CLONE_TARGET] },
}

const GO_PLAN_JSON_COLD = [
  {
    Plan: {
      'Node Type': 'Seq Scan',
      'Relation Name': 'orders',
      'Actual Total Time': 48.2,
      'Actual Loops': 1,
      'Actual Rows': 1200,
      'Plan Rows': 1000,
      'Shared Hit Blocks': 10,
      'Shared Read Blocks': 190,
    },
    'Planning Time': 0.35,
    'Execution Time': 48.6,
  },
]

const GO_PLAN_JSON_WARM = [
  {
    Plan: {
      'Node Type': 'Seq Scan',
      'Relation Name': 'orders',
      'Actual Total Time': 4.1,
      'Actual Loops': 1,
      'Actual Rows': 1200,
      'Plan Rows': 1000,
      'Shared Hit Blocks': 200,
      'Shared Read Blocks': 0,
    },
    'Planning Time': 0.2,
    'Execution Time': 4.3,
  },
]

const GO_EXPLAIN_RESPONSE = {
  clone_id: 'clone-alpha-01',
  fingerprint: 'fp_orders_1',
  query: 'select * from orders limit 10;',
  plan_json: GO_PLAN_JSON_WARM,
  plan_text: 'Seq Scan on orders (actual time=0.01..4.10 rows=1200 loops=1)',
  summary: {
    execution_time_ms: 4.3,
    planning_time_ms: 0.2,
    total_time_ms: 4.5,
    shared_hit_blocks: 200,
    shared_read_blocks: 0,
    shared_dirtied_blocks: 0,
    shared_written_blocks: 0,
    temp_read_blocks: 0,
    temp_written_blocks: 0,
    total_buffer_blocks: 200,
  },
  passes: [
    {
      pass: 1,
      label: 'cold',
      plan_json: GO_PLAN_JSON_COLD,
      plan_text: 'Seq Scan on orders (cold)',
      summary: {
        execution_time_ms: 48.6,
        planning_time_ms: 0.35,
        shared_hit_blocks: 10,
        shared_read_blocks: 190,
      },
      executed_at: '2026-11-26T10:00:00Z',
    },
    {
      pass: 2,
      label: 'warm',
      plan_json: GO_PLAN_JSON_WARM,
      plan_text: 'Seq Scan on orders (warm)',
      summary: {
        execution_time_ms: 4.3,
        planning_time_ms: 0.2,
        shared_hit_blocks: 200,
        shared_read_blocks: 0,
      },
      executed_at: '2026-11-26T10:00:01Z',
    },
  ],
  executed_at: '2026-11-26T10:00:01Z',
}

const GO_MIGRATION_VERDICT = {
  verdict: 'fail',
  exit_code: 4,
  execution_time_ms: 820,
  succeeded: true,
  locks: [
    {
      relation: 'public.orders',
      lock_mode: 'AccessExclusiveLock',
      duration_ms: 640,
      max_duration_ms: 500,
    },
  ],
  rewrites: [
    {
      schema: 'public',
      table: 'orders',
      old_relfilenode: 16384,
      new_relfilenode: 16499,
      size_bytes: 1048576,
    },
  ],
  hazards: [
    {
      code: 'NON_CONCURRENT_INDEX',
      severity: 'error',
      statement_index: 0,
      message: 'CREATE INDEX without CONCURRENTLY blocks writes on public.orders',
      relation: 'public.orders',
      suggestion: 'Use CREATE INDEX CONCURRENTLY',
    },
  ],
  invalid_constraints: [
    {
      schema: 'public',
      table: 'orders',
      constraint_name: 'orders_total_positive',
    },
  ],
  summary: 'Migration failed policy checks: AccessExclusiveLock exceeded 500ms budget.',
}

const GO_DIFF_RESPONSE = {
  sourceCloneId: 'clone-alpha-01',
  targetCloneId: 'clone-beta-02',
  generatedAt: '2026-11-26T10:05:00Z',
  hasSchemaChanges: true,
  hasBreakingPostgREST: true,
  schemaDiff: {
    schemas: [],
    tables: [
      {
        schema: 'public',
        name: 'orders',
        change: 'modified',
        columns: [{ name: 'note', change: 'added' }],
      },
    ],
    views: [],
    functions: [],
    enums: [],
  },
  migrationSQL: 'ALTER TABLE public.orders ADD COLUMN note text;',
  postgrestWarnings: [
    {
      severity: 'breaking',
      code: 'column_dropped',
      object: 'public.users.legacy_flags',
      message: 'Column legacy_flags dropped from exposed table',
    },
  ],
  dataDeltas: [
    {
      schema: 'public',
      table: 'orders',
      sourceRows: 1000,
      targetRows: 1250,
      rowDelta: 250,
      sourceBytes: 65536,
      targetBytes: 81920,
      byteDelta: 16384,
      exact: true,
    },
  ],
  summary: {
    schemasChanged: 0,
    tablesAdded: 0,
    tablesDropped: 0,
    tablesModified: 1,
    viewsChanged: 0,
    functionsChanged: 0,
    enumsChanged: 0,
    postgrestBreaking: 1,
    postgrestWarnings: 1,
    tablesWithDataDiff: 1,
    totalRowDelta: 250,
    totalByteDelta: 16384,
  },
}

const GO_CHECKPOINTS = [
  {
    name: 'before-ddl',
    snapshotId: 'dblab_pool/clone_alpha@before-ddl',
    cloneId: 'clone-alpha-01',
    dataset: 'dblab_pool/clone_alpha',
    createdAt: '2026-11-26T09:50:00Z',
    message: 'pre migration snapshot',
    auto: false,
    durationMs: 42,
  },
]

const GO_REWIND_RESPONSE = {
  cloneId: 'clone-alpha-01',
  checkpoint: GO_CHECKPOINTS[0],
  rewindDurationMs: 185,
  dsn: 'postgresql://dblab@localhost:6000/app',
  host: 'localhost',
  port: '6000',
  status: { code: 'OK', message: 'Clone is ready to accept Postgres connections.' },
}

const GO_SUPABASE_STACK_STATUS = {
  branchId: 'clone-alpha-01',
  profile: 'api',
  state: 'running',
  perBranchMemoryMB: 256,
  sharedMemoryMB: 512,
  services: [
    {
      name: 'postgrest',
      containerName: 'dblab-sb-clone-alpha-01-postgrest',
      image: 'postgrest/postgrest:v12',
      state: 'running',
      memoryLimitMB: 128,
      port: 3000,
      url: 'http://localhost:8000/clone-alpha-01/rest/v1',
    },
  ],
  urls: {
    api: 'http://localhost:8000/clone-alpha-01',
    rest: 'http://localhost:8000/clone-alpha-01/rest/v1',
    auth: 'http://localhost:8000/clone-alpha-01/auth/v1',
    mailpitUi: 'http://localhost:8025',
    studio: 'http://localhost:3000',
    app: 'http://localhost:4000',
  },
  safeSinksEnabled: true,
  sinksApplied: true,
  networkIsolated: true,
  internalNetwork: 'dblab-pii-clone-alpha-01',
  updatedAt: '2026-11-26T10:00:00Z',
}

const GO_MAILPIT_MESSAGES = [
  {
    id: 'mp-1',
    messageId: '<mp-1@local>',
    from: { name: 'Supabase Auth', address: 'noreply@mail.local' },
    to: [
      { name: 'Alice', address: 'alice@example.com' },
      { address: 'qa@example.com' },
    ],
    subject: 'Verify your account',
    snippet: 'Use OTP 739104',
    text: 'Enter 739104 or click http://localhost:8000/auth/v1/verify?token=tok_xyz&type=signup',
    created: '2026-11-26T09:58:00Z',
    otpCodes: ['739104'],
    magicLinks: ['http://localhost:8000/auth/v1/verify?token=tok_xyz&type=signup'],
  },
]

const memoryStorage = () => {
  const data = new Map<string, string>()
  return {
    getItem: (k: string) => data.get(k) ?? null,
    setItem: (k: string, v: string) => void data.set(k, v),
    removeItem: (k: string) => void data.delete(k),
    clear: () => data.clear(),
  }
}

beforeEach(() => {
  request.mockReset()
  vi.stubGlobal('localStorage', memoryStorage())
})

describe('real Go engine v5 contracts (client.ts)', () => {
  it('parses v5 capabilities envelope runtime + features cleanly', async () => {
    request.mockImplementation(async (path: string) => {
      if (path === '/status') return json(200, GO_STATUS)
      if (path === '/api/v5/capabilities') return json(200, GO_CAPABILITIES_ENVELOPE)
      return json(404, {})
    })

    const caps = await getCapabilities()
    expect(caps.source).toBe('live')
    expect(caps.data).toEqual({
      zfs: true,
      pg19: true,
      joe: true,
      supabase: true,
      checkpoints: true,
      'migration-verdicts': true,
      diff: true,
      subclones: false,
      pull: true,
    })

    const status = await getStudioStatus()
    expect(status.source).toBe('live')
    const byKey = Object.fromEntries(status.data!.capabilities.map((c) => [c.key, c.enabled]))
    expect(byKey).toEqual({
      pg19: true,
      zfs: true,
      joe: true,
      supabase: true,
      checkpoints: true,
      'migration-verdicts': true,
      diff: true,
      subclones: false,
      pull: true,
    })
  })

  it('sends integer passes and snake_case fields for POST /joe/explain and normalizes passes[].plan_json', async () => {
    request.mockResolvedValue(json(200, GO_EXPLAIN_RESPONSE))

    const r = await explainQuery({
      cloneId: 'clone-alpha-01',
      sql: 'select * from orders limit 10;',
      passes: 'both',
      rlsClaims: { role: 'authenticated', sub: 'u-1' },
    })

    expect(request).toHaveBeenCalledWith('/joe/explain', {
      method: 'POST',
      body: JSON.stringify({
        clone_id: 'clone-alpha-01',
        query: 'select * from orders limit 10;',
        passes: 2,
        impersonate_jwt_claims: { role: 'authenticated', sub: 'u-1' },
      }),
    })
    expect(r.source).toBe('live')
    expect(r.data?.passes).toHaveLength(2)
    expect(r.data?.passes[0].name).toBe('cold')
    expect(r.data?.passes[0].plan[0].Plan['Node Type']).toBe('Seq Scan')
    expect(r.data?.passes[1].name).toBe('warm')
    expect(r.data?.passes[1].summary?.sharedHitBlocks).toBe(200)
  })

  it('normalizes real Go models.MigrationVerdict without crashing on omitted indexWarnings or postgrestDiff', async () => {
    request.mockImplementation(async () => json(200, GO_MIGRATION_VERDICT))

    const r = await verifyMigration('clone-alpha-01', 'create index idx on orders(id);')
    expect(request).toHaveBeenCalledWith('/clone/clone-alpha-01/verify-migration', {
      method: 'POST',
      body: JSON.stringify({ sql: 'create index idx on orders(id);', max_access_exclusive_ms: 500, reset_after: true }),
    })
    expect(r.source).toBe('live')
    expect(r.data?.verdict).toBe('FAIL')
    expect(r.data?.exitCode).toBe(4)
    expect(r.data?.durationMs).toBe(820)
    expect(r.data?.locks[0]).toMatchObject({ relation: 'public.orders', mode: 'AccessExclusiveLock', durationMs: 640 })
    expect(r.data?.rewrites[0]).toMatchObject({ relation: 'public.orders', oldRelfilenode: 16384, newRelfilenode: 16499 })
    expect(r.data?.hazards[0]).toMatchObject({ kind: 'NON_CONCURRENT_INDEX', object: 'public.orders' })
    expect(r.data?.invalidConstraints).toEqual([
      { schema: 'public', table: 'orders', constraintName: 'orders_total_positive' },
    ])
    expect(r.data?.indexWarnings).toEqual([])
    expect(r.data?.postgrestDiff).toEqual([])

    const analyzed = await analyzeMigration('create index idx on orders(id);')
    expect(request).toHaveBeenLastCalledWith('/verify-migration/analyze', {
      method: 'POST',
      body: JSON.stringify({ sql: 'create index idx on orders(id);', max_access_exclusive_ms: 500 }),
    })
    expect(analyzed.data?.verdict).toBe('FAIL')
  })

  it('sends POST /diff (not GET) and normalizes models.DiffResponse', async () => {
    request.mockResolvedValue(json(200, GO_DIFF_RESPONSE))

    const r = await getDiff({
      sourceCloneId: 'clone-alpha-01',
      targetCloneId: 'clone-beta-02',
      includeData: true,
    })

    expect(request).toHaveBeenCalledWith('/diff', {
      method: 'POST',
      body: JSON.stringify({
        sourceCloneId: 'clone-alpha-01',
        targetCloneId: 'clone-beta-02',
        includeData: true,
        includePostgREST: true,
      }),
    })
    expect(r.source).toBe('live')
    expect(r.data?.migrationSQL).toBe('ALTER TABLE public.orders ADD COLUMN note text;')
    expect(r.data?.postgrestWarnings).toHaveLength(1)
    expect(r.data?.dataDeltas).toHaveLength(1)
    expect(r.data?.schemaDiff.tables).toHaveLength(1)
  })

  it('uses { name } for checkpoints, rewindDurationMs for rewind, and supports DELETE 204', async () => {
    request.mockImplementation(async (path: string, init?: RequestInit) => {
      if (path === '/clone/clone-alpha-01/checkpoints') return json(200, GO_CHECKPOINTS)
      if (path === '/clone/clone-alpha-01/checkpoint' && init?.method === 'POST') return json(201, GO_CHECKPOINTS[0])
      if (path === '/clone/clone-alpha-01/checkpoint/before-ddl/rewind') return json(200, GO_REWIND_RESPONSE)
      if (path === '/clone/clone-alpha-01/checkpoint/before-ddl' && init?.method === 'DELETE') {
        return new Response(null, { status: 204 })
      }
      return json(404, {})
    })

    const listed = await listCheckpoints('clone-alpha-01')
    expect(listed.source).toBe('live')
    expect(listed.data?.[0]).toMatchObject({ id: 'before-ddl', label: 'before-ddl', name: 'before-ddl' })

    const created = await createCheckpoint('clone-alpha-01', 'before-ddl')
    expect(request).toHaveBeenCalledWith('/clone/clone-alpha-01/checkpoint', {
      method: 'POST',
      body: JSON.stringify({ name: 'before-ddl' }),
    })
    expect(created.data?.id).toBe('before-ddl')

    const rewound = await rewindCheckpoint(CLONE_PRIMARY, 'before-ddl')
    expect(rewound.data).toEqual({
      checkpointId: 'before-ddl',
      dsn: 'postgresql://dblab@localhost:6000/app',
      durationMs: 185,
    })

    const deleted = await deleteCheckpoint('clone-alpha-01', 'before-ddl')
    expect(deleted.error).toBeNull()
    expect(deleted.data).toEqual({ deleted: true, name: 'before-ddl' })
  })

  it('normalizes SupabaseStackStatus, supports piiIsolated + DELETE, and formats MailpitAddress[]', async () => {
    request.mockImplementation(async (path: string, init?: RequestInit) => {
      if (path === '/supabase/branch/clone-alpha-01/stack' && init?.method === 'DELETE') {
        return json(200, { branchId: 'clone-alpha-01', state: 'stopped' })
      }
      if (path === '/supabase/branch/clone-alpha-01/stack') return json(200, GO_SUPABASE_STACK_STATUS)
      if (path === '/supabase/branch/clone-alpha-01/inbox') return json(200, GO_MAILPIT_MESSAGES)
      return json(404, {})
    })

    const stack = await getSupabaseState('clone-alpha-01')
    expect(stack.source).toBe('live')
    expect(stack.data?.budgetMiB).toBe(256)
    expect(stack.data?.state).toBe('running')
    expect(stack.data?.networkIsolated).toBe(true)
    expect(stack.data?.internalNetwork).toBe('dblab-pii-clone-alpha-01')
    expect(stack.data?.urls?.rest).toBe('http://localhost:8000/clone-alpha-01/rest/v1')

    await updateSupabaseStack('clone-alpha-01', 'api', { piiIsolated: true })
    expect(request).toHaveBeenLastCalledWith('/supabase/branch/clone-alpha-01/stack', {
      method: 'POST',
      body: JSON.stringify({ profile: 'api', piiIsolated: true, networkIsolation: 'pii_isolated' }),
    })

    const stopped = await deleteSupabaseStack('clone-alpha-01')
    expect(stopped.data).toEqual({ branchId: 'clone-alpha-01', state: 'stopped' })

    const mail = await listMail('clone-alpha-01')
    expect(mail.source).toBe('live')
    expect(mail.data?.[0].to).toBe('Alice <alice@example.com>, qa@example.com')
    expect(mail.data?.[0].from).toBe('Supabase Auth <noreply@mail.local>')
    expect(mail.data?.[0].otpCodes).toEqual(['739104'])
  })
})

describe('Studio panels render verbatim real Go engine responses without crashes or demo fallback', () => {
  const mountRealEngineMock = () => {
    request.mockImplementation(async (path: string, init?: RequestInit) => {
      if (path === '/status') return json(200, GO_STATUS)
      if (path === '/api/v5/capabilities') return json(200, GO_CAPABILITIES_ENVELOPE)
      if (path === '/joe/explain' && init?.method === 'POST') return json(200, GO_EXPLAIN_RESPONSE)
      if (path === '/clone/clone-alpha-01/verify-migration' && init?.method === 'POST') return json(200, GO_MIGRATION_VERDICT)
      if (path === '/verify-migration/analyze' && init?.method === 'POST') return json(200, GO_MIGRATION_VERDICT)
      if (path === '/diff' && init?.method === 'POST') return json(200, GO_DIFF_RESPONSE)
      if (path === '/clone/clone-alpha-01/checkpoints') return json(200, GO_CHECKPOINTS)
      if (path === '/clone/clone-alpha-01/checkpoint' && init?.method === 'POST') return json(201, GO_CHECKPOINTS[0])
      if (path === '/clone/clone-alpha-01/checkpoint/before-ddl/rewind' && init?.method === 'POST') {
        return json(200, GO_REWIND_RESPONSE)
      }
      if (path === '/supabase/branch/clone-alpha-01/stack') return json(200, GO_SUPABASE_STACK_STATUS)
      if (path === '/supabase/branch/clone-alpha-01/inbox') return json(200, GO_MAILPIT_MESSAGES)
      return json(404, {})
    })
  }

  it('renders Plan Visualizer live against real Go /joe/explain response', async () => {
    mountRealEngineMock()
    render(
      <MemoryRouter initialEntries={['/studio/plan']}>
        <Studio />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByRole('button', { name: 'Explain' })).toBeEnabled())
    fireEvent.click(screen.getByRole('button', { name: 'Explain' }))

    await waitFor(() => expect(screen.getByRole('table', { name: 'plan tree' })).toBeInTheDocument())
    expect(screen.getByText('live')).toBeInTheDocument()
    expect(screen.queryByText('demo data')).toBeNull()
    expect(screen.getByRole('table', { name: 'plan tree' })).toHaveTextContent('Seq Scan on orders')
  })

  it('renders Verdicts and Schema & Data Diff live against real Go engine responses with zero crashes', async () => {
    mountRealEngineMock()
    render(
      <MemoryRouter initialEntries={['/studio/verdicts']}>
        <Studio />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByRole('button', { name: 'Run verify' })).toBeEnabled())
    fireEvent.click(screen.getByRole('button', { name: 'Run verify' }))

    await waitFor(() => expect(screen.getByTestId('verdict-banner')).toHaveTextContent('FAIL'))
    expect(screen.getByTestId('exit-code')).toHaveTextContent('exit 4')
    expect(screen.getByTestId('rewrite-alert')).toHaveTextContent('public.orders')
    expect(screen.getByTestId('invalid-constraints')).toHaveTextContent('public.orders.orders_total_positive')
    expect(screen.queryByText('demo data')).toBeNull()

    fireEvent.click(screen.getByRole('button', { name: 'Run diff' }))
    await waitFor(() => expect(screen.getByTestId('diff-results')).toBeInTheDocument())
    expect(screen.getByTestId('diff-results')).toHaveTextContent('ALTER TABLE public.orders ADD COLUMN note text;')
    expect(screen.getByTestId('diff-results')).toHaveTextContent('+250')
    expect(screen.queryByText('demo data')).toBeNull()
  })

  it('renders Verdicts sub-components safely even if optional arrays are omitted', () => {
    const partial = { verdict: 'warn', exitCode: 0, durationMs: 12, lockBudgetMs: 500 } as unknown as VerifyResult
    render(
      <>
        <VerdictBanner result={partial} />
        <LockMeterRow result={partial} />
        <Findings result={partial} />
      </>,
    )
    expect(screen.getByTestId('verdict-banner')).toHaveTextContent('WARN')
  })

  it('renders Checkpoints live against real Go /clone/{id}/checkpoints and rewind', async () => {
    mountRealEngineMock()
    render(
      <MemoryRouter initialEntries={['/studio/checkpoints']}>
        <Studio />
      </MemoryRouter>,
    )

    const cpCard = screen.getByRole('region', { name: 'Checkpoints' })
    await waitFor(() => expect(within(cpCard).getByText('before-ddl')).toBeInTheDocument())
    expect(within(cpCard).getByText('live')).toBeInTheDocument()
    expect(within(cpCard).queryByText('demo data')).toBeNull()

    fireEvent.click(within(cpCard).getByRole('button', { name: 'Rewind to before-ddl' }))
    await waitFor(() => expect(screen.getByTestId('rewind-latency')).toHaveTextContent('sub-second · 185 ms'))
    expect(screen.getByTestId('rewind-dsn')).toHaveTextContent('DSN preserved')
  })

  it('renders Supabase panel using clone.id (not branch), PII isolation, endpoints, and MailpitAddress[] without crashing', async () => {
    mountRealEngineMock()
    render(
      <MemoryRouter initialEntries={['/studio/supabase']}>
        <Studio />
      </MemoryRouter>,
    )

    const mailCard = await screen.findByRole('region', { name: 'Mailpit inbox' })
    await waitFor(() => expect(within(mailCard).getByText('live')).toBeInTheDocument())
    expect(within(mailCard).getByText(/Alice <alice@example.com>, qa@example.com/)).toBeInTheDocument()
    expect(within(mailCard).getByTestId('otp')).toHaveTextContent('739104')

    expect(screen.getByTestId('pii-isolated-badge')).toHaveTextContent('dblab-pii-clone-alpha-01')
    expect(screen.getByRole('table', { name: 'Companion stack endpoints' })).toHaveTextContent(
      'http://localhost:8000/clone-alpha-01/rest/v1',
    )
    expect(screen.queryByText('demo data')).toBeNull()

    // Verify MailInbox also tolerates raw Go MailpitMessage objects passed directly.
    render(<MailInbox messages={GO_MAILPIT_MESSAGES as unknown as Parameters<typeof MailInbox>[0]['messages']} />)
    expect(screen.getAllByText(/Alice <alice@example.com>, qa@example.com/).length).toBeGreaterThanOrEqual(2)
  })
})
