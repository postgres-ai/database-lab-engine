import { useCallback, useEffect, useRef, useState } from 'react'
import cn from 'classnames'

import { getSupabaseState, listMail, mintAuthJwt, Source, SupabaseState, updateSupabaseStack } from 'api/v5/client'
import { useStudio } from 'App/Studio/context'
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

type ProfileProps = { value: ProfileId; budgetMiB: number; onChange: (id: ProfileId) => void; disabled?: boolean }

export const ProfileSwitcher = ({ value, budgetMiB, onChange, disabled = false }: ProfileProps) => (
  <div className={local.profiles} role="radiogroup" aria-label="Supabase profile">
    {PROFILES.map((p) => {
      const fit = budgetFit(p, budgetMiB)
      return (
        <button
          key={p.id}
          type="button"
          role="radio"
          aria-checked={p.id === value}
          disabled={disabled}
          className={cn(local.profile, p.id === value && local.profileActive)}
          onClick={() => onChange(p.id)}
        >
          <div className={styles.row}>
            <strong>{p.title}</strong>
            <span className={styles.spacer} />
            <Pill tone={FIT_TONE[fit]} testId={`ram-${p.id}`}>
              ~{p.ramMiB} MiB · {fit}
            </Pill>
          </div>
          <span className={styles.muted}>{p.note}</span>
          <span className={cn(styles.num, styles.muted)}>{p.services.join(' · ')}</span>
          <span className={cn(styles.num)}>{clonesWithinBudget(p, budgetMiB)} branches fit in budget</span>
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

type JwtMinterProps = {
  branchId?: string
  demoMode?: boolean
  onTryDemo?: () => void
}

export const JwtMinter = ({ branchId = 'main', demoMode = false, onTryDemo }: JwtMinterProps) => {
  const [role, setRole] = useState<AuthRole>('authenticated')
  const [userId, setUserId] = useState('')
  const [email, setEmail] = useState('')
  const [token, setToken] = useState<string | null>(null)
  const [source, setSource] = useState<Source | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [minting, setMinting] = useState(false)
  const generationRef = useRef(0)
  const needsUser = role === 'authenticated'

  useEffect(() => {
    generationRef.current += 1
    setMinting(false)
    setError(null)
    setToken(null)
    setSource(null)
  }, [branchId, demoMode])

  const mint = async () => {
    const gen = generationRef.current
    setMinting(true)
    setError(null)
    const r = await mintAuthJwt(
      branchId,
      { role, userId: userId || undefined, email: email || undefined, ttlSeconds: 3600 },
      { demo: demoMode },
    )
    if (generationRef.current !== gen) return
    setMinting(false)
    setSource(r.source)
    setError(r.error)
    setToken(r.data?.token ?? null)
  }

  return (
    <div className={styles.stack}>
      <div className={styles.row}>
        <Segmented label="Auth role" value={role} options={ROLES} onChange={setRole} />
        <span className={styles.spacer} />
        {source && <SourceBadge source={source} />}
      </div>
      {needsUser && (
        <div className={styles.row}>
          <input className={styles.input} aria-label="auth.users id" placeholder="auth.users id" value={userId} onChange={(e) => setUserId(e.target.value)} />
          <input className={styles.input} aria-label="email" placeholder="email" value={email} onChange={(e) => setEmail(e.target.value)} />
        </div>
      )}
      <div className={styles.row}>
        <button type="button" className={btn('primary')} onClick={mint} disabled={minting || (needsUser && !userId)}>
          {minting ? 'Minting…' : 'Mint JWT'}
        </button>
      </div>
      <ErrorNotice error={error} onTryDemo={!demoMode ? onTryDemo : undefined} />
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

export const SinkBadges = ({ state, source = 'live' }: { state: SupabaseState; source?: Source | null }) => {
  const summary = sinkSummary(state.sinks)
  const isDemo = source === 'demo'
  return (
    <div className={styles.stack}>
      <div className={styles.row}>
        {isDemo ? (
          <Pill tone="neutral" testId="sinks-summary">
            {summary.safe ? 'demo: outbound sinks blocked (simulated)' : `demo: leaking ${summary.leaking.join(', ')}`}
          </Pill>
        ) : (
          <Pill tone={summary.safe ? 'ok' : 'bad'} testId="sinks-summary">
            {summary.safe ? 'all outbound sinks blocked' : `leaking: ${summary.leaking.join(', ')}`}
          </Pill>
        )}
        <span className={cn(styles.muted, styles.num)}>{summary.captured} calls captured</span>
      </div>
      <table className={styles.table}>
        <tbody>
          {state.sinks.map((s) => (
            <tr key={s.name}>
              <td>{s.name}</td>
              <td>
                <Pill tone={isDemo ? 'neutral' : s.blocked ? 'ok' : 'bad'}>{s.blocked ? 'blocked' : 'open'}</Pill>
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
  const { clone, demoMode, setDemoMode } = useStudio()
  const branchId = clone?.branch || clone?.id || 'main'
  const [state, setState] = useState<SupabaseState | null>(null)
  const [profile, setProfile] = useState<ProfileId>('api')
  const [updatingStack, setUpdatingStack] = useState(false)
  const [mail, setMail] = useState<MailMessage[]>([])
  const [mailSource, setMailSource] = useState<Source | null>(null)
  const [mailError, setMailError] = useState<string | null>(null)
  const [source, setSource] = useState<Source | null>(null)
  const [error, setError] = useState<string | null>(null)
  const stateGenRef = useRef(0)
  const mailGenRef = useRef(0)

  const tryDemo = !demoMode ? () => setDemoMode(true) : undefined

  const loadMail = useCallback(() => {
    const gen = mailGenRef.current + 1
    mailGenRef.current = gen
    listMail(branchId, { demo: demoMode }).then((r) => {
      if (mailGenRef.current !== gen) return
      setMail(r.data ?? [])
      setMailSource(r.source)
      setMailError(r.error)
    })
  }, [branchId, demoMode])

  useEffect(() => {
    const gen = stateGenRef.current + 1
    stateGenRef.current = gen
    setUpdatingStack(false)
    getSupabaseState(branchId, { demo: demoMode }).then((r) => {
      if (stateGenRef.current !== gen) return
      setSource(r.source)
      setError(r.error)
      setState(r.data)
      if (r.data) setProfile(r.data.profile)
    })
    loadMail()
  }, [branchId, demoMode, loadMail])

  const onProfileChange = async (next: ProfileId) => {
    if (updatingStack) return
    const gen = stateGenRef.current + 1
    stateGenRef.current = gen
    setUpdatingStack(true)
    setError(null)
    const r = await updateSupabaseStack(branchId, next, { demo: demoMode })
    if (stateGenRef.current !== gen) return
    setUpdatingStack(false)
    setSource(r.source)
    setError(r.error)
    if (!r.data) return
    setState(r.data)
    setProfile(r.data.profile)
  }

  return (
    <div className={styles.stack}>
      <Card
        eyebrow="F1"
        title="Real-data branch profile"
        description="Pick how much of the Supabase stack each branch runs."
        actions={source && <SourceBadge source={source} />}
      >
        <ErrorNotice error={error} onTryDemo={tryDemo} />
        {state && (
          <div className={styles.row}>
            <Pill tone="neutral" plain>
              RAM budget <span className={styles.num}>{state.budgetMiB} MiB</span>
            </Pill>
          </div>
        )}
        <ProfileSwitcher value={profile} budgetMiB={state?.budgetMiB ?? 0} onChange={onProfileChange} disabled={updatingStack} />
      </Card>
      <div className={styles.split}>
        <Card eyebrow="F2" title="Impersonate an auth user" description="Mint a JWT for anon, a real auth.users row or service_role.">
          <JwtMinter branchId={branchId} demoMode={demoMode} onTryDemo={tryDemo} />
        </Card>
        <div className={styles.stack}>
          <Card
            eyebrow="F3"
            title="Mailpit inbox"
            description="Auth email is captured, never sent."
            actions={
              <div className={styles.row}>
                {mailSource && <SourceBadge source={mailSource} />}
                <button type="button" className={btn(undefined, 'small')} onClick={loadMail}>
                  Refresh
                </button>
              </div>
            }
          >
            <ErrorNotice error={mailError} onTryDemo={tryDemo} />
            {!mailError && <MailInbox messages={mail} />}
          </Card>
          <Card
            eyebrow="F3"
            title="Safe sinks"
            description="pg_net and webhooks are captured on branches."
            actions={source && <SourceBadge source={source} />}
          >
            <ErrorNotice error={error} onTryDemo={tryDemo} />
            {state ? (
              <SinkBadges state={state} source={source} />
            ) : (
              !error && <div className={styles.notice}>Sink status unavailable.</div>
            )}
          </Card>
        </div>
      </div>
    </div>
  )
}
