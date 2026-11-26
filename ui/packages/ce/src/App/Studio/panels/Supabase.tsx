import { useEffect, useState } from 'react'
import cn from 'classnames'

import { getSupabaseState, listMail, mintJwt, Source, SupabaseState } from 'api/v5/client'
import {
  AuthRole,
  budgetFit,
  BudgetFit,
  clonesWithinBudget,
  decodeJwt,
  DEMO_SIGNATURE,
  extractMagicLink,
  extractOtp,
  MailMessage,
  ProfileId,
  PROFILES,
  sinkSummary,
} from 'App/Studio/lib/supabase'
import { relativeTime } from 'App/Studio/lib/checkpoints'
import { btn, Card, CodeBlock, CopyButton, ErrorNotice, Pill, Segmented, SourceBadge } from 'App/Studio/components'

import styles from '../styles.module.scss'
import local from './Supabase.module.scss'

const FIT_TONE: Record<BudgetFit, 'ok' | 'warn' | 'bad'> = { fits: 'ok', tight: 'warn', over: 'bad' }

type ProfileProps = { value: ProfileId; budgetMb: number; onChange: (id: ProfileId) => void }

export const ProfileSwitcher = ({ value, budgetMb, onChange }: ProfileProps) => (
  <div className={local.profiles} role="radiogroup" aria-label="Supabase profile">
    {PROFILES.map((p) => {
      const fit = budgetFit(p, budgetMb)
      return (
        <button
          key={p.id}
          type="button"
          role="radio"
          aria-checked={p.id === value}
          className={cn(local.profile, p.id === value && local.profileActive)}
          onClick={() => onChange(p.id)}
        >
          <div className={styles.row}>
            <strong>{p.title}</strong>
            <span className={styles.spacer} />
            <Pill tone={FIT_TONE[fit]} testId={`ram-${p.id}`}>
              ~{p.ramMb} MB · {fit}
            </Pill>
          </div>
          <span className={styles.muted}>{p.note}</span>
          <span className={cn(styles.num, styles.muted)}>{p.services.join(' · ')}</span>
          <span className={cn(styles.num)}>{clonesWithinBudget(p, budgetMb)} branches fit in budget</span>
        </button>
      )
    })}
  </div>
)

const ROLES: { value: AuthRole; label: string }[] = [
  { value: 'anon', label: 'anon' },
  { value: 'authenticated', label: 'authenticated' },
  { value: 'service_role', label: 'service_role' },
]

export const JwtMinter = () => {
  const [role, setRole] = useState<AuthRole>('authenticated')
  const [userId, setUserId] = useState('')
  const [email, setEmail] = useState('')
  const [token, setToken] = useState<string | null>(null)
  const [error, setError] = useState<string | null>(null)
  const needsUser = role === 'authenticated'

  const mint = async () => {
    const r = await mintJwt({ role, userId: userId || undefined, email: email || undefined, ttlSeconds: 3600 })
    setError(r.error)
    setToken(r.data?.token ?? null)
  }

  return (
    <div className={styles.stack}>
      <Segmented label="Auth role" value={role} options={ROLES} onChange={setRole} />
      {needsUser && (
        <div className={styles.row}>
          <input className={styles.input} aria-label="auth.users id" placeholder="auth.users id" value={userId} onChange={(e) => setUserId(e.target.value)} />
          <input className={styles.input} aria-label="email" placeholder="email" value={email} onChange={(e) => setEmail(e.target.value)} />
        </div>
      )}
      <div className={styles.row}>
        <button type="button" className={btn('primary')} onClick={mint} disabled={needsUser && !userId}>
          Mint JWT
        </button>
      </div>
      <ErrorNotice error={error} />
      {token && (
        <>
          {token.endsWith(DEMO_SIGNATURE) && <Pill tone="warn">unsigned preview: PostgREST will reject it</Pill>}
          <CodeBlock title="Authorization: Bearer" code={token} />
          <CodeBlock title="claims" code={JSON.stringify(decodeJwt(token), null, 2)} />
        </>
      )}
    </div>
  )
}

export const MailInbox = ({ messages }: { messages: MailMessage[] }) => {
  if (messages.length === 0) return <div className={styles.notice}>No mail captured yet.</div>
  return (
    <ul className={local.inbox} aria-label="captured mail">
      {messages.map((m) => {
        const otp = extractOtp(m.text)
        const link = extractMagicLink(m.text)
        return (
          <li key={m.id} className={local.mail}>
            <div className={styles.row}>
              <strong>{m.subject}</strong>
              <span className={styles.spacer} />
              <span className={cn(styles.muted, styles.num)}>{relativeTime(m.receivedAt)}</span>
            </div>
            <span className={styles.muted}>to {m.to}</span>
            <div className={styles.row}>
              {otp && (
                <span className={local.otp} data-testid="otp">
                  {otp}
                </span>
              )}
              {otp && <span className={styles.copyGroup}><CopyButton text={otp} label="Copy code" /></span>}
              {link && (
                <span className={styles.copyGroup}>
                  <CopyButton text={link} label="Copy magic link" />
                </span>
              )}
            </div>
          </li>
        )
      })}
    </ul>
  )
}

export const SinkBadges = ({ state }: { state: SupabaseState }) => {
  const summary = sinkSummary(state.sinks)
  return (
    <div className={styles.stack}>
      <div className={styles.row}>
        <Pill tone={summary.safe ? 'ok' : 'bad'} testId="sinks-summary">
          {summary.safe ? 'all outbound sinks blocked' : `leaking: ${summary.leaking.join(', ')}`}
        </Pill>
        <span className={cn(styles.muted, styles.num)}>{summary.captured} calls captured</span>
      </div>
      <table className={styles.table}>
        <tbody>
          {state.sinks.map((s) => (
            <tr key={s.name}>
              <td>{s.name}</td>
              <td>
                <Pill tone={s.blocked ? 'ok' : 'bad'}>{s.blocked ? 'blocked' : 'open'}</Pill>
              </td>
              <td className={cn(styles.num, styles.right)}>{s.captured}</td>
              <td className={cn(styles.muted, styles.num)}>{s.lastTarget ?? '—'}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

export const Supabase = () => {
  const [state, setState] = useState<SupabaseState | null>(null)
  const [profile, setProfile] = useState<ProfileId>('api')
  const [mail, setMail] = useState<MailMessage[]>([])
  const [source, setSource] = useState<Source | null>(null)
  const [error, setError] = useState<string | null>(null)

  const loadMail = () => listMail().then((r) => setMail(r.data ?? []))

  useEffect(() => {
    getSupabaseState().then((r) => {
      setSource(r.source)
      setError(r.error)
      setState(r.data)
      if (r.data) setProfile(r.data.profile)
    })
    loadMail()
  }, [])

  return (
    <div className={styles.stack}>
      <Card
        eyebrow="F1"
        title="Real-data branch profile"
        description="Pick how much of the Supabase stack each branch runs."
        actions={source && <SourceBadge source={source} />}
      >
        <ErrorNotice error={error} />
        {state && (
          <div className={styles.row}>
            <Pill tone="neutral" plain>
              RAM budget <span className={styles.num}>{state.budgetMb} MB</span>
            </Pill>
          </div>
        )}
        <ProfileSwitcher value={profile} budgetMb={state?.budgetMb ?? 0} onChange={setProfile} />
      </Card>
      <div className={styles.split}>
        <Card eyebrow="F2" title="Impersonate an auth user" description="Mint a JWT for anon, a real auth.users row or service_role.">
          <JwtMinter />
        </Card>
        <div className={styles.stack}>
          <Card
            eyebrow="F3"
            title="Mailpit inbox"
            description="Auth email is captured, never sent."
            actions={
              <button type="button" className={btn(undefined, 'small')} onClick={loadMail}>
                Refresh
              </button>
            }
          >
            <MailInbox messages={mail} />
          </Card>
          <Card eyebrow="F3" title="Safe sinks" description="pg_net and webhooks are captured on branches.">
            {state && <SinkBadges state={state} />}
          </Card>
        </div>
      </div>
    </div>
  )
}
