import { describe, it, expect, vi, beforeEach } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'

const { request } = vi.hoisted(() => ({ request: vi.fn() }))

vi.mock('helpers/request', () => ({ request }))

import { deriveVerdict, lockMeter, resolveVerdict, staticVerify, VerifyResult } from 'App/Studio/lib/verdict'
import { Findings, LockMeterRow, VerdictBanner } from 'App/Studio/panels/Verdicts'
import { Studio } from 'App/Studio'

const json = (status: number, body: unknown, statusText = '') => new Response(JSON.stringify(body), { status, statusText })
const networkErr = () => new Response(null, { status: 500, statusText: 'Unknown error' })

const base: VerifyResult = { durationMs: 120, lockBudgetMs: 1000, locks: [], rewrites: [], hazards: [], indexWarnings: [], postgrestDiff: [] }

const lock = (durationMs: number, mode = 'AccessExclusiveLock') => ({ relation: 'orders', mode, durationMs })

beforeEach(() => {
  request.mockReset()
})

describe('deriveVerdict', () => {
  it.each([
    ['clean migration', {}, 'PASS'],
    ['short exclusive lock', { locks: [lock(30)] }, 'WARN'],
    ['non-exclusive lock only', { locks: [lock(5000, 'ShareLock')] }, 'PASS'],
    ['lock past budget', { locks: [lock(1500)] }, 'FAIL'],
    ['table rewrite', { rewrites: [{ relation: 'orders', oldRelfilenode: 1, newRelfilenode: 2 }] }, 'WARN'],
    ['non-concurrent index', { indexWarnings: [{ statement: 'create index i on t (c)', index: 'i' }] }, 'WARN'],
    ['data loss', { hazards: [{ kind: 'drop_column', object: 't.c', detail: '' }] }, 'FAIL'],
    ['breaking api change', { postgrestDiff: [{ kind: 'removed', object: '/t', detail: '', breaking: true }] }, 'FAIL'],
    ['additive api change', { postgrestDiff: [{ kind: 'added', object: 't.c', detail: '', breaking: false }] }, 'PASS'],
  ] as const)('%s → %s', (_, patch, verdict) => {
    expect(deriveVerdict({ ...base, ...patch } as VerifyResult)).toBe(verdict)
  })
})

describe('resolveVerdict', () => {
  it('maps verdicts to exit codes when the engine omits one', () => {
    expect(resolveVerdict({ ...base })).toEqual({ verdict: 'PASS', exitCode: 0, tone: 'ok' })
    expect(resolveVerdict({ ...base, locks: [lock(10)] })).toEqual({ verdict: 'WARN', exitCode: 1, tone: 'warn' })
    expect(resolveVerdict({ ...base, locks: [lock(2000)] })).toEqual({ verdict: 'FAIL', exitCode: 2, tone: 'bad' })
  })

  it('trusts the verdict and exit code reported by the engine', () => {
    expect(resolveVerdict({ ...base, verdict: 'FAIL', exitCode: 3 })).toEqual({ verdict: 'FAIL', exitCode: 3, tone: 'bad' })
  })
})

describe('lockMeter', () => {
  it.each([
    [100, 1000, 0.1, 'ok', false],
    [500, 1000, 0.5, 'warn', false],
    [2500, 1000, 1, 'bad', true],
    [10, 0, 0, 'ok', false],
  ])('%i ms of %i ms budget', (ms, budget, ratio, tone, over) => {
    expect(lockMeter(ms, budget)).toEqual({ ratio, tone, overBudget: over })
  })
})

describe('staticVerify', () => {
  it('flags non-concurrent indexes but not concurrent ones', () => {
    const r = staticVerify('create index orders_idx on orders (a); create index concurrently ok_idx on orders (b);')
    expect(r.indexWarnings.map((w) => w.index)).toEqual(['orders_idx'])
  })

  it('treats dropped columns as data loss and a breaking API change', () => {
    const r = staticVerify('alter table users drop column legacy_flags')
    expect(r.hazards).toEqual([{ kind: 'drop_column', object: 'users.legacy_flags', detail: 'column data is discarded' }])
    expect(r.postgrestDiff[0]).toMatchObject({ kind: 'removed', breaking: true })
    expect(deriveVerdict(r)).toBe('FAIL')
  })

  it('treats a column type change as a rewrite under a long exclusive lock', () => {
    const r = staticVerify('alter table orders alter column total type numeric(12,2)')
    expect(r.rewrites[0].relation).toBe('orders')
    expect(deriveVerdict(r)).toBe('FAIL')
  })

  it('passes an empty migration', () => {
    expect(deriveVerdict(staticVerify('  ;  '))).toBe('PASS')
  })
})

describe('verdict rendering', () => {
  it.each([
    [{}, 'PASS', '0'],
    [{ locks: [lock(40)] }, 'WARN', '1'],
    [{ hazards: [{ kind: 'drop_table', object: 'events', detail: '' }] }, 'FAIL', '2'],
  ])('renders the banner with verdict and exit code', (patch, verdict, exit) => {
    render(<VerdictBanner result={{ ...base, ...patch } as VerifyResult} />)
    expect(screen.getByTestId('verdict-banner')).toHaveTextContent(verdict)
    expect(screen.getByTestId('exit-code')).toHaveTextContent(`exit ${exit}`)
  })

  it('renders the lock meter against the budget', () => {
    render(<LockMeterRow result={{ ...base, locks: [lock(750)] }} />)
    expect(screen.getByRole('meter')).toHaveAttribute('aria-valuenow', '75')
    expect(screen.getByTestId('lock-duration')).toHaveTextContent('750.0 ms / 1.00 s budget')
  })

  it('renders rewrite alerts, hazards, index warnings and api diff cards', () => {
    const result: VerifyResult = {
      ...base,
      rewrites: [{ relation: 'orders', oldRelfilenode: 16384, newRelfilenode: 16402 }],
      hazards: [{ kind: 'drop_column', object: 'users.flags', detail: 'column data is discarded' }],
      indexWarnings: [{ statement: 'create index i on t (c)', index: 'orders_status_idx' }],
      postgrestDiff: [{ kind: 'removed', object: 'users.flags', detail: 'field removed from API', breaking: true }],
    }
    render(<Findings result={result} />)
    expect(screen.getByTestId('rewrite-alert')).toHaveTextContent('relfilenode 16384 → 16402')
    expect(screen.getByTestId('index-warning')).toHaveTextContent('orders_status_idx')
    expect(screen.getByText('drop_column')).toBeInTheDocument()
    expect(screen.getByText('breaking')).toBeInTheDocument()
  })
})

describe('Verdicts panel error handling', () => {
  const clone = { id: 'c1', status: { code: 'OK' }, db: { username: 'u', host: 'h', port: '6000', dbName: 'app' } }

  it.each([
    ['404', () => Promise.resolve(json(404, {})), '404'],
    ['500', () => Promise.resolve(json(500, { message: 'verifier crashed' })), 'verifier crashed'],
    ['504', () => Promise.resolve(new Response(null, { status: 504, statusText: 'Gateway Timeout' })), '504'],
    ['network failure', () => Promise.resolve(networkErr()), 'Network error'],
  ])('never fabricates a PASS verdict on %s', async (_, verifyReply, expectedText) => {
    request.mockImplementation(async (path: string) => {
      if (path === '/status') return json(200, { engine: { version: 'v5.0.0' }, cloning: { clones: [clone] } })
      if (path === '/api/v5/capabilities') return json(200, { zfs: true })
      if (path === '/clone/c1/verify-migration') return verifyReply()
      return json(404, {})
    })

    render(
      <MemoryRouter initialEntries={['/studio/verdicts']}>
        <Studio />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByRole('button', { name: 'Run verify' })).toBeEnabled())
    // Safe SQL that staticVerify would turn into a fake PASS if demo fallback were wrongly triggered.
    fireEvent.change(screen.getByLabelText('Migration SQL'), { target: { value: 'select 1;' } })
    fireEvent.click(screen.getByRole('button', { name: 'Run verify' }))

    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent(expectedText))
    expect(screen.queryByTestId('verdict-banner')).toBeNull()
  })
})
