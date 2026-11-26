import { describe, it, expect, vi, beforeEach } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'

const { request } = vi.hoisted(() => ({ request: vi.fn() }))

vi.mock('helpers/request', () => ({ request }))

import { call, capabilitiesFromStatus, getStudioStatus, isNotDeployed, verifyMigration } from 'api/v5/client'
import { shortcutTarget, Studio } from 'App/Studio'

const json = (status: number, body: unknown, statusText = '') => new Response(JSON.stringify(body), { status, statusText })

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
    [404, '', true],
    [501, '', true],
    [500, 'Unknown error', true],
    [500, 'Internal Server Error', false],
    [400, '', false],
  ])('status %i %j is not deployed: %s', (status, statusText, expected) => {
    expect(isNotDeployed({ status, statusText })).toBe(expected)
  })

  it('returns live data when the engine answers', async () => {
    request.mockResolvedValue(json(200, { ok: 1 }))
    expect(await call('/x', () => ({ ok: 0 }))).toEqual({ data: { ok: 1 }, source: 'live', error: null })
  })

  it('falls back to demo data when the endpoint is missing', async () => {
    request.mockResolvedValue(json(404, {}))
    expect(await call('/x', () => ({ ok: 0 }))).toEqual({ data: { ok: 0 }, source: 'demo', error: null })
  })

  it('never invents a verdict when the engine reports an error', async () => {
    request.mockResolvedValue(json(400, { message: 'clone is not running' }))
    expect(await verifyMigration('c1', 'select 1')).toEqual({ data: null, source: 'live', error: 'clone is not running' })
  })

  it('derives capabilities from /status', () => {
    const caps = capabilitiesFromStatus({ pools: [{ fileSystem: { mode: 'zfs' } }], cloneUpgrade: { targetVersion: 19 }, capabilities: { joe: true } })
    expect(Object.fromEntries(caps.map((c) => [c.key, c.enabled]))).toEqual({ pg19: true, zfs: true, joe: true, supabase: false })
  })

  it('maps /status clones into the studio status', async () => {
    const clone = { id: 'c1', status: { code: 'OK' }, db: { username: 'u', host: 'h', port: '6000' } }
    request.mockResolvedValue(json(200, { engine: { version: 'v5.0.0' }, cloning: { clones: [clone] } }))
    const r = await getStudioStatus()
    expect(r.source).toBe('live')
    expect(r.data?.version).toBe('v5.0.0')
    expect(r.data?.clones).toEqual([clone])
  })
})

describe('Studio shell', () => {
  it('maps number keys to panels', () => {
    expect(shortcutTarget('0')).toBe('/studio')
    expect(shortcutTarget('3')).toBe('/studio/plan')
    expect(shortcutTarget('6')).toBeNull()
    expect(shortcutTarget('x')).toBeNull()
  })

  it('renders the command center on demo data and navigates with the keyboard', async () => {
    request.mockResolvedValue(json(404, {}))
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

  it('runs verify end to end on demo data', async () => {
    request.mockResolvedValue(json(404, {}))
    render(
      <MemoryRouter initialEntries={['/studio/verdicts']}>
        <Studio />
      </MemoryRouter>,
    )
    await waitFor(() => expect(screen.getByRole('button', { name: 'Run verify' })).toBeEnabled())
    fireEvent.click(screen.getByRole('button', { name: 'Run verify' }))
    await waitFor(() => expect(screen.getByTestId('verdict-banner')).toHaveTextContent('FAIL'))
    expect(screen.getByText(/Static analysis only/)).toBeInTheDocument()
  })
})
