import { describe, it, expect, vi, beforeEach } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'

const { request } = vi.hoisted(() => ({ request: vi.fn() }))

vi.mock('helpers/request', () => ({ request }))

import {
  budgetFit,
  buildClaims,
  clonesWithinBudget,
  decodeJwt,
  extractMagicLink,
  extractOtp,
  PROFILES,
  sinkSummary,
  unsignedJwt,
} from 'App/Studio/lib/supabase'
import { JwtMinter, MailInbox, ProfileSwitcher, SinkBadges } from 'App/Studio/panels/Supabase'
import { Studio } from 'App/Studio'
import { mail } from 'api/v5/demo'

const json = (status: number, body: unknown, statusText = '') => new Response(JSON.stringify(body), { status, statusText })
const networkErr = () => new Response(null, { status: 500, statusText: 'Unknown error' })

const profile = (id: string) => PROFILES.find((p) => p.id === id)!

beforeEach(() => {
  request.mockReset()
})

describe('profiles and RAM budget', () => {
  it('ships db, api and full tiers with growing RAM in MiB', () => {
    expect(PROFILES.map((p) => [p.id, p.ramMiB])).toEqual([['db', 150], ['api', 250], ['full', 1200]])
  })

  it.each([
    ['db', 1024, 'fits'],
    ['api', 300, 'tight'],
    ['full', 1024, 'over'],
  ])('%s in %i MiB → %s', (id, budget, fit) => expect(budgetFit(profile(id), budget)).toBe(fit))

  it('counts branches that fit the budget', () => {
    expect(clonesWithinBudget(profile('api'), 1024)).toBe(4)
  })

  it('switches profile and renders MiB RAM pills', () => {
    const onChange = vi.fn()
    render(<ProfileSwitcher value="api" budgetMiB={1024} onChange={onChange} />)
    expect(screen.getByRole('radio', { checked: true })).toHaveTextContent('api')
    expect(screen.getByTestId('ram-full')).toHaveTextContent('~1200 MiB · over')
    expect(screen.getByTestId('ram-api')).toHaveTextContent('~250 MiB · fits')
    expect(screen.getByTestId('ram-db')).toHaveTextContent('~150 MiB · fits')
    fireEvent.click(screen.getByRole('radio', { name: /^db/ }))
    expect(onChange).toHaveBeenCalledWith('db')
  })
})

describe('auth impersonation', () => {
  it('builds authenticated claims with sub and email', () => {
    const claims = buildClaims({ role: 'authenticated', userId: 'u1', email: 'a@b.c', ttlSeconds: 60 }, 1000)
    expect(claims).toEqual({ role: 'authenticated', aud: 'authenticated', iat: 1000, exp: 1060, sub: 'u1', email: 'a@b.c' })
  })

  it('drops user fields for anon', () => {
    expect(buildClaims({ role: 'anon', userId: 'u1', ttlSeconds: 60 }, 0)).toEqual({ role: 'anon', aud: 'anon', iat: 0, exp: 60 })
  })

  it('round-trips claims through the unsigned preview token, including non-ascii', () => {
    const claims = buildClaims({ role: 'authenticated', userId: 'u1', email: 'zoë@example.com', ttlSeconds: 60 }, 0)
    const token = unsignedJwt(claims)
    expect(token.split('.')).toHaveLength(3)
    expect(decodeJwt(token)).toEqual(claims)
  })

  it('returns null for malformed tokens', () => {
    expect(decodeJwt('nope')).toBeNull()
    expect(decodeJwt('a.!!!.c')).toBeNull()
  })

  it('mints an unsigned preview token only when demoMode is explicitly enabled', async () => {
    render(<JwtMinter branchId="main" demoMode />)
    expect(screen.getByRole('button', { name: 'Mint JWT' })).toBeDisabled()
    fireEvent.change(screen.getByLabelText('auth.users id'), { target: { value: 'user-42' } })
    fireEvent.click(screen.getByRole('button', { name: 'Mint JWT' }))
    await waitFor(() => expect(screen.getByText(/unsigned preview/)).toBeInTheDocument())
    expect(screen.getByText(/"sub": "user-42"/)).toBeInTheDocument()
    expect(request).not.toHaveBeenCalled()
  })

  it.each([
    ['404', () => Promise.resolve(json(404, {})), '404'],
    ['500', () => Promise.resolve(json(500, { message: 'jwt secret is not configured' })), 'jwt secret is not configured'],
    ['504', () => Promise.resolve(new Response(null, { status: 504, statusText: 'Gateway Timeout' })), '504'],
    ['network failure', () => Promise.resolve(networkErr()), 'Network error'],
  ])('never fakes a token on %s when demoMode is off', async (_, impl, expectedText) => {
    request.mockImplementation(impl)
    render(<JwtMinter branchId="main" />)
    fireEvent.click(screen.getByRole('button', { name: 'anon' }))
    fireEvent.click(screen.getByRole('button', { name: 'Mint JWT' }))
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent(expectedText))
    expect(screen.queryByText(/unsigned preview/)).toBeNull()
  })
})

describe('mailpit and sinks', () => {
  it('extracts OTP codes and magic links', () => {
    expect(extractOtp('Your code: 482913.')).toBe('482913')
    expect(extractOtp('order 12345 or 1234567')).toBeNull()
    expect(extractMagicLink('go to http://x/auth/v1/verify?token=abc&type=signup now')).toBe('http://x/auth/v1/verify?token=abc&type=signup')
    expect(extractMagicLink('see https://example.com/docs')).toBeNull()
  })

  it('renders the captured inbox with OTP and magic link actions', () => {
    render(<MailInbox messages={mail()} />)
    expect(screen.getByTestId('otp')).toHaveTextContent('482913')
    expect(screen.getByRole('button', { name: /Copy magic link/ })).toBeInTheDocument()
  })

  it('summarizes sinks and calls out leaks', () => {
    const sinks = [
      { name: 'pg_net', blocked: true, captured: 4 },
      { name: 'webhooks', blocked: false, captured: 1 },
    ]
    expect(sinkSummary(sinks)).toEqual({ safe: false, leaking: ['webhooks'], captured: 5 })
    render(<SinkBadges state={{ budgetMiB: 1024, profile: 'db', sinks }} source="live" />)
    expect(screen.getByTestId('sinks-summary')).toHaveTextContent('leaking: webhooks')
  })

  it('reports a live fully blocked setup as safe, and labels demo sinks as simulated', () => {
    const { rerender } = render(
      <SinkBadges state={{ budgetMiB: 1024, profile: 'db', sinks: [{ name: 'pg_net', blocked: true, captured: 2 }] }} source="live" />,
    )
    expect(screen.getByTestId('sinks-summary')).toHaveTextContent('all outbound sinks blocked')

    rerender(
      <SinkBadges state={{ budgetMiB: 1024, profile: 'db', sinks: [{ name: 'pg_net', blocked: true, captured: 2 }] }} source="demo" />,
    )
    expect(screen.getByTestId('sinks-summary')).toHaveTextContent('demo: outbound sinks blocked (simulated)')
    expect(screen.getByTestId('sinks-summary')).not.toHaveTextContent(/^all outbound sinks blocked$/)
  })
})

describe('Supabase panel honest badges and error handling', () => {
  it('hides companion stack controls when supabase capability is not enabled', async () => {
    request.mockImplementation(async (path: string) => {
      if (path === '/status') return json(200, { engine: { version: 'v5.0.0' }, cloning: { clones: [] } })
      if (path === '/api/v5/capabilities') return json(200, { zfs: true, joe: true, supabase: false })
      return json(404, {})
    })

    render(
      <MemoryRouter initialEntries={['/studio/supabase']}>
        <Studio />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByRole('region', { name: 'Quotas & PII guardrails' })).toBeInTheDocument())
    expect(screen.queryByRole('region', { name: 'Mailpit inbox' })).toBeNull()
    expect(screen.queryByRole('region', { name: 'Safe sinks' })).toBeNull()
    expect(screen.queryByText(/Supabase/i)).toBeNull()
  })

  it('shows honest live stopped/empty state on 404 without inventing demo OTPs or claiming sinks blocked (H2)', async () => {
    request.mockImplementation(async (path: string) => {
      if (path === '/status') return json(200, { engine: { version: 'v5.0.0' }, cloning: { clones: [] } })
      if (path === '/api/v5/capabilities') return json(200, { supabase: true })
      return json(404, {})
    })

    render(
      <MemoryRouter initialEntries={['/studio/supabase']}>
        <Studio />
      </MemoryRouter>,
    )

    const mailCard = await screen.findByRole('region', { name: 'Mailpit inbox' })
    const sinksCard = screen.getByRole('region', { name: 'Safe sinks' })

    await waitFor(() => expect(within(mailCard).getByText('live')).toBeInTheDocument())
    expect(within(mailCard).getByText('No mail captured yet.')).toBeInTheDocument()
    expect(screen.queryByText('482913')).toBeNull()
    expect(within(sinksCard).getByTestId('sinks-summary')).toHaveTextContent('No Supabase stack running on this clone yet.')
    expect(within(sinksCard).getByTestId('sinks-summary')).not.toHaveTextContent('all outbound sinks blocked')
    expect(screen.getByTestId('stack-state')).toHaveTextContent('stopped')
  })

  it('shows demo data badges on both Mailpit and Safe sinks cards on 501 not-implemented', async () => {
    request.mockResolvedValue(json(501, {}))

    render(
      <MemoryRouter initialEntries={['/studio/supabase']}>
        <Studio />
      </MemoryRouter>,
    )

    const mailCard = await screen.findByRole('region', { name: 'Mailpit inbox' })
    const sinksCard = screen.getByRole('region', { name: 'Safe sinks' })

    await waitFor(() => expect(within(mailCard).getByText('demo data')).toBeInTheDocument())
    expect(within(sinksCard).getByText('demo data')).toBeInTheDocument()
    expect(within(sinksCard).getByTestId('sinks-summary')).toHaveTextContent('simulated')
    expect(screen.getByText('1024 MiB')).toBeInTheDocument()
  })

  it('surfaces real errors on Mailpit and Safe sinks when offline and never claims sinks are blocked', async () => {
    request.mockImplementation(async (path: string) => {
      if (path === '/status') return json(200, { engine: { version: 'v5.0.0' }, cloning: { clones: [] } })
      if (path === '/api/v5/capabilities') return json(200, { supabase: true })
      return networkErr()
    })

    render(
      <MemoryRouter initialEntries={['/studio/supabase']}>
        <Studio />
      </MemoryRouter>,
    )

    const mailCard = await screen.findByRole('region', { name: 'Mailpit inbox' })
    const sinksCard = screen.getByRole('region', { name: 'Safe sinks' })

    await waitFor(() => expect(within(mailCard).getByRole('alert')).toHaveTextContent('Network error'))
    expect(within(sinksCard).getByRole('alert')).toHaveTextContent('Network error')
    expect(within(sinksCard).queryByTestId('sinks-summary')).toBeNull()
    expect(within(sinksCard).queryByText(/all outbound sinks blocked/)).toBeNull()
  })

  it('never fakes profile switch success when updateSupabaseStack fails', async () => {
    const clone = { id: 'c1', branch: 'main', status: { code: 'OK' }, db: { username: 'u', host: 'h', port: '6000', dbName: 'app' } }
    request.mockImplementation(async (path: string, init?: RequestInit) => {
      if (path === '/status') return json(200, { engine: { version: 'v5.0.0' }, cloning: { clones: [clone] } })
      if (path === '/api/v5/capabilities') return json(200, { supabase: true })
      if (path === '/supabase/branch/c1/stack' && init?.method === 'POST') return json(504, {})
      if (path === '/supabase/branch/c1/stack') {
        return json(200, { budgetMiB: 1024, profile: 'api', sinks: [{ name: 'pg_net', blocked: true, captured: 1 }] })
      }
      if (path === '/supabase/branch/c1/inbox') return json(200, [])
      return json(404, {})
    })

    render(
      <MemoryRouter initialEntries={['/studio/supabase']}>
        <Studio />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByRole('radio', { checked: true })).toHaveTextContent('api'))
    fireEvent.click(screen.getByRole('radio', { name: /^db/ }))

    const profileCard = screen.getByRole('region', { name: 'Real-data branch profile' })
    await waitFor(() => expect(within(profileCard).getByRole('alert')).toHaveTextContent('504'))
    expect(screen.getByRole('radio', { checked: true })).toHaveTextContent('api')
  })
})
