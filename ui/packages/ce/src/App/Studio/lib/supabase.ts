export type ProfileId = 'db' | 'api' | 'full'

export type SupabaseProfile = { id: ProfileId; title: string; ramMiB: number; services: string[]; note: string }

export const PROFILES: SupabaseProfile[] = [
  { id: 'db', title: 'db', ramMiB: 150, services: ['postgres'], note: 'Real data, schema and RLS only' },
  {
    id: 'api',
    title: 'api',
    ramMiB: 250,
    services: ['postgres', 'postgrest', 'gotrue'],
    note: 'Adds PostgREST and Auth for app-level tests',
  },
  {
    id: 'full',
    title: 'full',
    ramMiB: 1200,
    services: ['postgres', 'postgrest', 'gotrue', 'realtime', 'storage', 'kong', 'mailpit'],
    note: 'Full stack with captured email',
  },
]

export type BudgetFit = 'fits' | 'tight' | 'over'

const TIGHT_SHARE = 0.8

export const budgetFit = (profile: SupabaseProfile, budgetMiB: number): BudgetFit => {
  if (profile.ramMiB > budgetMiB) return 'over'
  return profile.ramMiB > budgetMiB * TIGHT_SHARE ? 'tight' : 'fits'
}

export const clonesWithinBudget = (profile: SupabaseProfile, budgetMiB: number) => Math.floor(budgetMiB / profile.ramMiB)

export type AuthRole = 'anon' | 'authenticated' | 'service_role'

export type ImpersonationRequest = { role: AuthRole; userId?: string; email?: string; ttlSeconds: number }

export type JwtClaims = {
  role: AuthRole
  aud: string
  iat: number
  exp: number
  sub?: string
  email?: string
}

export const buildClaims = (req: ImpersonationRequest, nowSeconds = Math.floor(Date.now() / 1000)): JwtClaims => {
  const claims: JwtClaims = { role: req.role, aud: req.role, iat: nowSeconds, exp: nowSeconds + req.ttlSeconds }
  if (req.role !== 'authenticated') return claims
  return { ...claims, aud: 'authenticated', sub: req.userId, email: req.email }
}

const base64Url = (input: string) => {
  const binary = Array.from(new TextEncoder().encode(input), (byte) => String.fromCharCode(byte)).join('')
  return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
}

const fromBase64Url = (input: string) => {
  const padded = input.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - (input.length % 4)) % 4)
  return new TextDecoder().decode(Uint8Array.from(atob(padded), (char) => char.charCodeAt(0)))
}

export const DEMO_SIGNATURE = 'demo-unsigned'

// unsignedJwt builds a preview token for demo mode. postgrest rejects it by design; real tokens
// are signed by the engine with the branch's jwt secret, which never reaches the browser.
export const unsignedJwt = (claims: JwtClaims) =>
  `${base64Url(JSON.stringify({ alg: 'HS256', typ: 'JWT' }))}.${base64Url(JSON.stringify(claims))}.${DEMO_SIGNATURE}`

export const decodeJwt = (token: string): Record<string, unknown> | null => {
  const [, payload] = token.split('.')
  if (!payload) return null
  try {
    return JSON.parse(fromBase64Url(payload))
  } catch {
    return null
  }
}

export type MailpitAddress = { name?: string; address?: string }

export type MailAddressInput = string | MailpitAddress | MailpitAddress[] | string[] | null | undefined

export type RawMailMessage = {
  id?: string
  messageId?: string
  from?: MailAddressInput
  to?: MailAddressInput
  subject?: string
  snippet?: string
  text?: string
  html?: string
  receivedAt?: string
  created?: string
  otpCodes?: string[] | null
  magicLinks?: string[] | null
}

export type MailMessage = {
  id: string
  from?: string
  to: string
  subject: string
  receivedAt: string
  text: string
  otpCodes?: string[]
  magicLinks?: string[]
}

export const formatMailAddress = (input: MailAddressInput): string => {
  if (!input) return ''
  if (typeof input === 'string') return input
  if (Array.isArray(input)) {
    return input
      .map((item) => formatMailAddress(item))
      .filter(Boolean)
      .join(', ')
  }
  const name = input.name?.trim()
  const address = input.address?.trim()
  if (name && address) return `${name} <${address}>`
  return address || name || ''
}

export const normalizeMailMessage = (raw: RawMailMessage, index = 0): MailMessage => ({
  id: raw.id ?? raw.messageId ?? `mail-${index}`,
  from: formatMailAddress(raw.from) || undefined,
  to: formatMailAddress(raw.to),
  subject: raw.subject ?? '(no subject)',
  receivedAt: raw.receivedAt ?? raw.created ?? '',
  text: raw.text ?? raw.snippet ?? '',
  otpCodes: Array.isArray(raw.otpCodes) ? raw.otpCodes : undefined,
  magicLinks: Array.isArray(raw.magicLinks) ? raw.magicLinks : undefined,
})

export const extractOtp = (text: string) => text.match(/\b(\d{6})\b/)?.[1] ?? null

export const extractMagicLink = (text: string) =>
  text.match(/https?:\/\/[^\s"'<>]*(?:\/auth\/v1\/verify|[?&]token(?:_hash)?=)[^\s"'<>]*/i)?.[0] ?? null

export type SinkStatus = { name: string; blocked: boolean; captured: number; lastTarget?: string }

export const sinkSummary = (sinks?: SinkStatus[] | null) => {
  const list = sinks ?? []
  const leaking = list.filter((s) => !s.blocked)
  const captured = list.reduce((acc, s) => acc + s.captured, 0)
  return { safe: leaking.length === 0, leaking: leaking.map((s) => s.name), captured }
}
