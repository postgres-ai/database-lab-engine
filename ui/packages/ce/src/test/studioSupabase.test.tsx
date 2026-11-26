import { describe, it, expect, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'

const { mintJwt } = vi.hoisted(() => ({ mintJwt: vi.fn() }))

vi.mock('api/v5/client', async (importOriginal) => ({ ...(await importOriginal<object>()), mintJwt }))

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
import { jwt, mail } from 'api/v5/demo'

const profile = (id: string) => PROFILES.find((p) => p.id === id)!

describe('profiles and RAM budget', () => {
  it('ships db, api and full tiers with growing RAM', () => {
    expect(PROFILES.map((p) => [p.id, p.ramMb])).toEqual([['db', 150], ['api', 250], ['full', 1200]])
  })

  it.each([
    ['db', 1024, 'fits'],
    ['api', 300, 'tight'],
    ['full', 1024, 'over'],
  ])('%s in %i MB → %s', (id, budget, fit) => expect(budgetFit(profile(id), budget)).toBe(fit))

  it('counts branches that fit the budget', () => {
    expect(clonesWithinBudget(profile('api'), 1024)).toBe(4)
  })

  it('switches profile and renders RAM pills', () => {
    const onChange = vi.fn()
    render(<ProfileSwitcher value="api" budgetMb={1024} onChange={onChange} />)
    expect(screen.getByRole('radio', { checked: true })).toHaveTextContent('api')
    expect(screen.getByTestId('ram-full')).toHaveTextContent('~1200 MB · over')
    expect(screen.getByTestId('ram-db')).toHaveTextContent('~150 MB · fits')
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

  it('mints a token and shows decoded claims with an unsigned warning', async () => {
    mintJwt.mockImplementation(async (req) => ({ data: jwt(req), source: 'demo', error: null }))
    render(<JwtMinter />)
    expect(screen.getByRole('button', { name: 'Mint JWT' })).toBeDisabled()
    fireEvent.change(screen.getByLabelText('auth.users id'), { target: { value: 'user-42' } })
    fireEvent.click(screen.getByRole('button', { name: 'Mint JWT' }))
    await waitFor(() => expect(screen.getByText(/unsigned preview/)).toBeInTheDocument())
    expect(mintJwt).toHaveBeenCalledWith(expect.objectContaining({ role: 'authenticated', userId: 'user-42' }))
    expect(screen.getByText(/"sub": "user-42"/)).toBeInTheDocument()
  })

  it('surfaces engine errors instead of a token', async () => {
    mintJwt.mockResolvedValue({ data: null, source: 'live', error: 'jwt secret is not configured' })
    render(<JwtMinter />)
    fireEvent.click(screen.getByRole('button', { name: 'anon' }))
    fireEvent.click(screen.getByRole('button', { name: 'Mint JWT' }))
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('jwt secret is not configured'))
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
    render(<SinkBadges state={{ budgetMb: 1024, profile: 'db', sinks }} />)
    expect(screen.getByTestId('sinks-summary')).toHaveTextContent('leaking: webhooks')
  })

  it('reports a fully blocked setup as safe', () => {
    render(<SinkBadges state={{ budgetMb: 1024, profile: 'db', sinks: [{ name: 'pg_net', blocked: true, captured: 2 }] }} />)
    expect(screen.getByTestId('sinks-summary')).toHaveTextContent('all outbound sinks blocked')
  })
})
