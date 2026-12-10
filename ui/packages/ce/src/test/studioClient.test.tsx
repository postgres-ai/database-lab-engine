import { describe, it, expect, vi, beforeEach } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'

const { request } = vi.hoisted(() => ({ request: vi.fn() }))

vi.mock('helpers/request', () => ({ request }))

import {
  call,
  capabilitiesFromStatus,
  createCheckpoint,
  explainQuery,
  getCapabilities,
  getDiff,
  getStudioStatus,
  getSupabaseState,
  isNotDeployed,
  listCheckpoints,
  listMail,
  mintAuthJwt,
  mutate,
  rewindCheckpoint,
  updateSupabaseStack,
  verifyMigration,
} from 'api/v5/client'
import { shortcutTarget, Studio } from 'App/Studio'

const json = (status: number, body: unknown, statusText = '') => new Response(JSON.stringify(body), { status, statusText })
const networkErr = () => new Response(null, { status: 500, statusText: 'Unknown error' })
const clone = { id: 'c1', status: { code: 'OK' }, db: { username: 'u', host: 'h', port: '6000', dbName: 'app' } }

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

describe('v5 client', () => {
  it.each([
    [404, '', false],
    [405, '', true],
    [501, '', true],
    [500, 'Unknown error', false],
    [500, 'Internal Server Error', false],
    [502, 'Bad Gateway', false],
    [503, 'Service Unavailable', false],
    [504, 'Gateway Timeout', false],
    [400, '', false],
  ])('status %i %j is not deployed: %s', (status, statusText, expected) => {
    expect(isNotDeployed({ status, statusText })).toBe(expected)
  })

  it('returns live data when the engine answers', async () => {
    request.mockResolvedValue(json(200, { ok: 1 }))
    expect(await call('/x', () => ({ ok: 0 }))).toEqual({ data: { ok: 1 }, source: 'live', error: null })
  })

  it('falls back to demo data on read-only call only when endpoint is not implemented (501), never on 404', async () => {
    request.mockResolvedValue(json(501, {}))
    expect(await call('/x', () => ({ ok: 0 }))).toEqual({ data: { ok: 0 }, source: 'demo', error: null })

    request.mockResolvedValue(json(404, { message: 'not found' }))
    const notFound = await call('/x', () => ({ ok: 0 }))
    expect(notFound.data).toBeNull()
    expect(notFound.source).toBe('live')
    expect(notFound.error).toContain('not found')
  })

  it.each([
    ['500 error', () => Promise.resolve(json(500, { message: 'boom' }))],
    ['502 gateway', () => Promise.resolve(new Response(null, { status: 502, statusText: 'Bad Gateway' }))],
    ['503 unavailable', () => Promise.resolve(new Response(null, { status: 503, statusText: 'Service Unavailable' }))],
    ['504 timeout', () => Promise.resolve(new Response(null, { status: 504, statusText: 'Gateway Timeout' }))],
    ['network sentinel', () => Promise.resolve(networkErr())],
    ['rejected fetch', () => Promise.reject(new TypeError('Failed to fetch'))],
  ])('never falls back to demo data on read-only %s', async (_, impl) => {
    request.mockImplementation(impl)
    const r = await call('/x', () => ({ ok: 0 }))
    expect(r.data).toBeNull()
    expect(r.source).toBe('live')
    expect(r.error).toBeTruthy()
  })

  describe('mutating calls never fake success on errors', () => {
    const errorCases: [string, () => Promise<Response>][] = [
      ['404', () => Promise.resolve(json(404, {}))],
      ['500', () => Promise.resolve(json(500, { message: 'internal failure' }))],
      ['502', () => Promise.resolve(new Response(null, { status: 502, statusText: 'Bad Gateway' }))],
      ['503', () => Promise.resolve(new Response(null, { status: 503, statusText: 'Service Unavailable' }))],
      ['504', () => Promise.resolve(new Response(null, { status: 504, statusText: 'Gateway Timeout' }))],
      ['network error response', () => Promise.resolve(networkErr())],
      ['rejected network promise', () => Promise.reject(new TypeError('Failed to fetch'))],
    ]

    it.each(errorCases)('createCheckpoint never fakes success on %s', async (_, impl) => {
      request.mockImplementation(impl)
      const r = await createCheckpoint('c1', 'before-migration')
      expect(r.data).toBeNull()
      expect(r.source).toBe('live')
      expect(r.error).toBeTruthy()
    })

    it.each(errorCases)('rewindCheckpoint never fakes live rewind on %s', async (_, impl) => {
      request.mockImplementation(impl)
      const r = await rewindCheckpoint(clone, 'cp1')
      expect(r.data).toBeNull()
      expect(r.source).toBe('live')
      expect(r.error).toBeTruthy()
    })

    it.each(errorCases)('verifyMigration never fakes PASS on %s', async (_, impl) => {
      request.mockImplementation(impl)
      const r = await verifyMigration('c1', 'select 1')
      expect(r.data).toBeNull()
      expect(r.source).toBe('live')
      expect(r.error).toBeTruthy()
    })

    it.each(errorCases)('mintAuthJwt never fakes a token on %s', async (_, impl) => {
      request.mockImplementation(impl)
      const r = await mintAuthJwt('main', { role: 'anon', ttlSeconds: 3600 })
      expect(r.data).toBeNull()
      expect(r.source).toBe('live')
      expect(r.error).toBeTruthy()
    })

    it.each(errorCases)('updateSupabaseStack never fakes stack switch on %s', async (_, impl) => {
      request.mockImplementation(impl)
      const r = await updateSupabaseStack('main', 'db')
      expect(r.data).toBeNull()
      expect(r.source).toBe('live')
      expect(r.error).toBeTruthy()
    })

    it.each(errorCases)('explainQuery never fakes a plan on %s', async (_, impl) => {
      request.mockImplementation(impl)
      const r = await explainQuery({ cloneId: 'c1', sql: 'select 1', passes: 'cold' })
      expect(r.data).toBeNull()
      expect(r.source).toBe('live')
      expect(r.error).toBeTruthy()
    })

    it('uses demo fallback only when demo mode is explicitly requested', async () => {
      const r = await mutate('/x', () => ({ ok: 1 }), { method: 'POST' }, { demo: true })
      expect(r).toEqual({ data: { ok: 1 }, source: 'demo', error: null })
      expect(request).not.toHaveBeenCalled()
    })
  })

  it('aligns endpoint paths with backend v5 routes', async () => {
    request.mockImplementation(async () => json(200, {}))

    await createCheckpoint('c1', 'before')
    expect(request).toHaveBeenLastCalledWith(
      '/clone/c1/checkpoint',
      expect.objectContaining({ method: 'POST', body: JSON.stringify({ name: 'before' }) }),
    )

    await listCheckpoints('c1')
    expect(request).toHaveBeenLastCalledWith('/clone/c1/checkpoints', undefined)

    await rewindCheckpoint(clone, 'cp-1')
    expect(request).toHaveBeenLastCalledWith('/clone/c1/checkpoint/cp-1/rewind', expect.objectContaining({ method: 'POST' }))

    await verifyMigration('c1', 'select 1')
    expect(request).toHaveBeenLastCalledWith(
      '/clone/c1/verify-migration',
      expect.objectContaining({ method: 'POST', body: JSON.stringify({ sql: 'select 1', max_access_exclusive_ms: 500, reset_after: true }) }),
    )

    await getDiff({ from: 'main', to: 'feat' })
    expect(request).toHaveBeenLastCalledWith(
      '/diff',
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify({ sourceBranch: 'main', targetBranch: 'feat', includePostgREST: true }),
      }),
    )

    await explainQuery({ cloneId: 'c1', sql: 'select 1', passes: 'cold' })
    expect(request).toHaveBeenLastCalledWith(
      '/joe/explain',
      expect.objectContaining({ method: 'POST', body: JSON.stringify({ clone_id: 'c1', query: 'select 1', passes: 1 }) }),
    )

    await getSupabaseState('branch-1')
    expect(request).toHaveBeenLastCalledWith('/supabase/branch/branch-1/stack', undefined)

    await updateSupabaseStack('branch-1', 'db')
    expect(request).toHaveBeenLastCalledWith('/supabase/branch/branch-1/stack', expect.objectContaining({ method: 'POST' }))

    await mintAuthJwt('branch-1', { role: 'anon', ttlSeconds: 3600 })
    expect(request).toHaveBeenLastCalledWith('/supabase/branch/branch-1/auth-as', expect.objectContaining({ method: 'POST' }))

    await listMail('branch-1')
    expect(request).toHaveBeenLastCalledWith('/supabase/branch/branch-1/inbox', undefined)

    await getCapabilities()
    expect(request).toHaveBeenLastCalledWith('/api/v5/capabilities', undefined)
  })

  it('derives capabilities from /status', () => {
    const caps = capabilitiesFromStatus({ pools: [{ fileSystem: { mode: 'zfs' } }], cloneUpgrade: { targetVersion: 19 }, capabilities: { joe: true } })
    expect(Object.fromEntries(caps.map((c) => [c.key, c.enabled]))).toEqual({ pg19: true, zfs: true, joe: true, supabase: false })
  })

  it('maps /status clones and /api/v5/capabilities into the studio status', async () => {
    request.mockImplementation(async (path: string) => {
      if (path === '/status') return json(200, { engine: { version: 'v5.0.0' }, cloning: { clones: [clone] } })
      if (path === '/api/v5/capabilities') return json(200, { joe: true, supabase: true })
      return json(404, {})
    })
    const r = await getStudioStatus()
    expect(r.source).toBe('live')
    expect(r.data?.version).toBe('v5.0.0')
    expect(r.data?.clones).toEqual([clone])
    expect(Object.fromEntries(r.data!.capabilities.map((c) => [c.key, c.enabled]))).toMatchObject({ joe: true, supabase: true })
  })
})

describe('Studio shell', () => {
  it('maps number keys to panels', () => {
    expect(shortcutTarget('0')).toBe('/studio')
    expect(shortcutTarget('3')).toBe('/studio/plan')
    expect(shortcutTarget('6')).toBe('/studio/branches')
    expect(shortcutTarget('7')).toBe('/studio/cdc')
    expect(shortcutTarget('8')).toBe('/studio/pull')
    expect(shortcutTarget('9')).toBeNull()
    expect(shortcutTarget('x')).toBeNull()
  })

  it('renders the command center on demo data when endpoint is 501 and navigates with the keyboard', async () => {
    request.mockResolvedValue(json(501, {}))
    render(
      <MemoryRouter initialEntries={['/studio']}>
        <Studio />
      </MemoryRouter>,
    )
    await waitFor(() => expect(screen.getAllByText('demo data').length).toBeGreaterThan(0))
    expect(screen.getByRole('heading', { name: 'Command Center' })).toBeInTheDocument()

    fireEvent.keyDown(window, { key: '4' })
    await waitFor(() => expect(screen.getByRole('heading', { name: 'Verify a migration' })).toBeInTheDocument())

    fireEvent.keyDown(window, { key: 't' })
    const theme = screen.getByTestId('studio').getAttribute('data-theme')
    expect(window.localStorage.getItem('studioTheme')).toBe(theme)
  })

  it('surfaces real error on verify 404 and only runs static demo after clicking Try Demo Mode', async () => {
    request.mockImplementation(async (path: string) => {
      if (path === '/status') return json(200, { engine: { version: 'v5.0.0' }, cloning: { clones: [clone] } })
      if (path === '/api/v5/capabilities') return json(200, { zfs: true })
      return json(404, {})
    })
    render(
      <MemoryRouter initialEntries={['/studio/verdicts']}>
        <Studio />
      </MemoryRouter>,
    )
    await waitFor(() => expect(screen.getByRole('button', { name: 'Run verify' })).toBeEnabled())
    fireEvent.click(screen.getByRole('button', { name: 'Run verify' }))

    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('404'))
    expect(screen.queryByTestId('verdict-banner')).toBeNull()

    fireEvent.click(screen.getAllByRole('button', { name: 'Try Demo Mode' })[0])
    await waitFor(() => expect(screen.getByText('demo mode')).toBeInTheDocument())

    fireEvent.click(screen.getByRole('button', { name: 'Run verify' }))
    await waitFor(() => expect(screen.getByTestId('verdict-banner')).toHaveTextContent('FAIL'))
    expect(screen.getByText(/Static analysis only/)).toBeInTheDocument()
  })
})
