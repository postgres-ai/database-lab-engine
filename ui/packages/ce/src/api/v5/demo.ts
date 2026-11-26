// demo fixtures keep every studio panel usable on an engine that does not serve the v5 endpoints yet.

import { RawExplain, RawPlanNode } from 'App/Studio/lib/plan'
import { Checkpoint, CloneEndpoint, RewindResult, stableDsn } from 'App/Studio/lib/checkpoints'
import { staticVerify, VerifyResult } from 'App/Studio/lib/verdict'
import { buildClaims, ImpersonationRequest, MailMessage, ProfileId, unsignedJwt } from 'App/Studio/lib/supabase'

import type { Capability, DiffResponse, ExplainResponse, PassMode, StudioStatus, SupabaseState } from './client'

const MINUTE_MS = 60_000

const ago = (minutes: number) => new Date(Date.now() - minutes * MINUTE_MS).toISOString()

export const DEMO_CLONES: CloneEndpoint[] = [
  { id: 'agent-claude-7f3a', branch: 'main', status: { code: 'OK' }, db: { username: 'agent', host: 'localhost', port: '6000', dbName: 'app' } },
  { id: 'agent-cursor-91bc', branch: 'feature/rls', status: { code: 'OK' }, db: { username: 'agent', host: 'localhost', port: '6001', dbName: 'postgres' } },
]

export const capabilities = (): Capability[] => [
  { key: 'pg19', label: 'PG19', enabled: true, detail: 'Postgres 19 clones and upgrades' },
  { key: 'zfs', label: 'ZFS', enabled: true, detail: 'Copy-on-write snapshots and rewind' },
  { key: 'joe', label: 'Embedded Joe', enabled: true, detail: 'EXPLAIN with buffers on clones' },
  { key: 'supabase', label: 'Supabase', enabled: false, detail: 'Real-data Supabase branches' },
]

export const status = (): StudioStatus => ({
  version: 'v5.0.0-demo',
  clones: DEMO_CLONES,
  capabilities: capabilities(),
})

const store = new Map<string, Checkpoint[]>()

const seed = (cloneId: string): Checkpoint[] => [
  { id: `${cloneId}-cp1`, cloneId, label: 'clone created', createdAt: ago(42), sizeBytes: 0 },
  { id: `${cloneId}-cp2`, cloneId, label: 'seed fixtures', createdAt: ago(31), sizeBytes: 18_874_368 },
  { id: `${cloneId}-cp3`, cloneId, label: 'before-migration', createdAt: ago(6), sizeBytes: 25_165_824 },
]

export const checkpoints = (cloneId: string) => {
  if (!store.has(cloneId)) store.set(cloneId, seed(cloneId))
  return store.get(cloneId) ?? []
}

export const createCheckpoint = (cloneId: string, label: string): Checkpoint => {
  const list = checkpoints(cloneId)
  const checkpoint = { id: `${cloneId}-cp${list.length + 1}`, cloneId, label, createdAt: new Date().toISOString(), sizeBytes: 0 }
  store.set(cloneId, [...list, checkpoint])
  return checkpoint
}

export const rewind = (clone: CloneEndpoint, checkpointId: string): RewindResult => ({
  checkpointId,
  dsn: stableDsn(clone),
  durationMs: 180 + Math.round(Math.random() * 240),
})

type Pass = 'cold' | 'warm'

// cold passes miss the buffer pool, warm passes hit it: the same pages, different provenance.
const io = (pass: Pass, blocks: number) =>
  pass === 'cold'
    ? {
        'Shared Hit Blocks': Math.round(blocks * 0.08),
        'Shared Read Blocks': Math.round(blocks * 0.92),
        'Shared Dirtied Blocks': Math.round(blocks * 0.004),
      }
    : { 'Shared Hit Blocks': blocks, 'Shared Read Blocks': 0 }

const demoPlan = (pass: Pass): RawExplain => {
  const slow = pass === 'cold' ? 1 : 0.18
  const ordersScan: RawPlanNode = {
    'Node Type': 'Seq Scan',
    'Relation Name': 'orders',
    'Actual Total Time': 412.6 * slow,
    'Actual Loops': 1,
    'Actual Rows': 182_340,
    'Plan Rows': 9_120,
    Filter: "(status = 'pending'::text)",
    ...io(pass, 52_118),
  }
  const usersIndex: RawPlanNode = {
    'Node Type': 'Index Scan',
    'Relation Name': 'users',
    'Index Name': 'users_pkey',
    'Actual Total Time': 0.011 * slow,
    'Actual Loops': 4_210,
    'Actual Rows': 1,
    'Plan Rows': 1,
    'Index Cond': '(id = orders.user_id)',
    ...io(pass, 12_640),
  }
  const hash: RawPlanNode = {
    'Node Type': 'Hash',
    'Actual Total Time': 96.4 * slow,
    'Actual Loops': 1,
    'Actual Rows': 4_210,
    'Temp Written Blocks': 1_904,
    ...io(pass, 12_640),
    Plans: [usersIndex],
  }
  const join: RawPlanNode = {
    'Node Type': 'Hash Join',
    'Join Type': 'Inner',
    'Actual Total Time': 548.2 * slow,
    'Actual Loops': 1,
    'Actual Rows': 182_340,
    'Plan Rows': 9_400,
    'Hash Cond': '(orders.user_id = users.id)',
    'Temp Read Blocks': 1_904,
    'Temp Written Blocks': 1_904,
    ...io(pass, 64_758),
    Plans: [ordersScan, hash],
  }
  const sort: RawPlanNode = {
    'Node Type': 'Sort',
    'Actual Total Time': 601.9 * slow,
    'Actual Loops': 1,
    'Actual Rows': 50,
    'Plan Rows': 9_400,
    ...io(pass, 64_758),
    Plans: [join],
  }
  sort['Temp Read Blocks'] = (join['Temp Read Blocks'] ?? 0) + 912
  sort['Temp Written Blocks'] = (join['Temp Written Blocks'] ?? 0) + 912
  return {
    'Planning Time': 0.412,
    'Execution Time': 602.3 * slow,
    Plan: {
      'Node Type': 'Limit',
      'Actual Total Time': 602.0 * slow,
      'Actual Loops': 1,
      'Actual Rows': 50,
      'Plan Rows': 50,
      'Temp Read Blocks': sort['Temp Read Blocks'],
      'Temp Written Blocks': sort['Temp Written Blocks'],
      ...io(pass, 64_758),
      Plans: [sort],
    },
  }
}

export const explain = (passes: PassMode): ExplainResponse => {
  const names: Pass[] = passes === 'both' ? ['cold', 'warm'] : [passes]
  return { passes: names.map((name) => ({ name, plan: [demoPlan(name)] })) }
}

export const verify = (sql: string): VerifyResult => staticVerify(sql)

export const diff = (): DiffResponse => ({
  hasSchemaChanges: true,
  hasBreakingPostgREST: true,
  schemaDiff: {
    schemas: [],
    tables: [
      { schema: 'public', name: 'orders', change: 'modified', columns: [{ name: 'note', change: 'added' }] },
      { schema: 'public', name: 'users', change: 'modified', columns: [{ name: 'legacy_flags', change: 'dropped' }] },
    ],
    views: [],
    functions: [],
    enums: [],
  },
  migrationSQL: 'ALTER TABLE public.orders ADD COLUMN note text;\nALTER TABLE public.users DROP COLUMN legacy_flags;',
  postgrestWarnings: [
    {
      severity: 'breaking',
      code: 'column_dropped',
      object: 'public.users.legacy_flags',
      message: 'column removed from exposed table',
    },
  ],
  dataDeltas: [],
  changes: [
    { kind: 'added', object: 'orders.note', detail: 'new nullable text column', breaking: false },
    { kind: 'removed', object: 'users.legacy_flags', detail: 'column removed from schema', breaking: true },
  ],
  sql: 'ALTER TABLE public.orders ADD COLUMN note text;\nALTER TABLE public.users DROP COLUMN legacy_flags;',
})

export const supabaseState = (profile: ProfileId = 'api'): SupabaseState => ({
  budgetMiB: 1024,
  profile,
  sinks: [
    { name: 'pg_net', blocked: true, captured: 14, lastTarget: 'https://hooks.slack.com/services/…' },
    { name: 'database webhooks', blocked: true, captured: 3, lastTarget: 'https://api.stripe.com/v1/…' },
    { name: 'smtp', blocked: true, captured: 2, lastTarget: 'mailpit:1025' },
  ],
})

export const jwt = (req: ImpersonationRequest) => ({ token: unsignedJwt(buildClaims(req)) })

export const mail = (): MailMessage[] => [
  {
    id: 'm1',
    to: 'alice@example.com',
    subject: 'Your sign-in code',
    receivedAt: ago(2),
    text: 'Enter this code to sign in: 482913. It expires in 5 minutes.',
  },
  {
    id: 'm2',
    to: 'bob@example.com',
    subject: 'Confirm your sign up',
    receivedAt: ago(9),
    text: 'Follow this link to confirm: http://localhost:54321/auth/v1/verify?token=pkce_8f1c2e&type=signup',
  },
]
