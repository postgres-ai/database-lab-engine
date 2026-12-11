import React, { useCallback, useEffect, useRef, useState } from 'react'
import cn from 'classnames'

import type {
  AuthImpersonateResponse,
  GovernanceDecision,
  ProvenanceResponse,
  QuotaPolicy,
  Source,
  SupabaseState,
} from '@postgres.ai/shared/v5/types'
import { relativeTime } from '@postgres.ai/shared/v5/lib/checkpoints'
import {
  AuthRole,
  budgetFit,
  BudgetFit,
  clonesWithinBudget,
  decodeJwt,
  DEMO_SIGNATURE,
  extractMagicLink,
  extractOtp,
  formatMailAddress,
  MailAddressInput,
  MailMessage,
  ProfileId,
  PROFILES,
  sinkSummary,
} from '@postgres.ai/shared/v5/lib/supabase'

import { btn, Card, CodeBlock, CopyButton, ErrorNotice, Pill, Segmented, SourceBadge } from '../components'
import { useStudio } from '../context'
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
            <Pill tone={budgetMiB > 0 ? FIT_TONE[fit] : 'warn'} testId={`ram-${p.id}`}>
              ~{p.ramMiB} MiB · {budgetMiB > 0 ? fit : 'budget unknown'}
            </Pill>
          </div>
          <span className={styles.muted}>{p.note}</span>
          <span className={cn(styles.num, styles.muted)}>{p.services.join(' · ')}</span>
          {budgetMiB > 0 && <span className={cn(styles.num)}>{clonesWithinBudget(p, budgetMiB)} branches fit in budget</span>}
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
  const { client } = useStudio()
  const [role, setRole] = useState<AuthRole>('authenticated')
  const [userId, setUserId] = useState('')
  const [email, setEmail] = useState('')
  const [result, setResult] = useState<AuthImpersonateResponse | null>(null)
  const [source, setSource] = useState<Source | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [minting, setMinting] = useState(false)
  const generationRef = useRef(0)
  const needsUser = role === 'authenticated'

  useEffect(() => {
    generationRef.current += 1
    setMinting(false)
    setError(null)
    setResult(null)
    setSource(null)
  }, [branchId, demoMode])

  const mint = async () => {
    const gen = generationRef.current
    setMinting(true)
    setError(null)
    const r = await client.mintAuthJwt(
      branchId,
      { role, userId: userId || undefined, email: email || undefined, ttlSeconds: 3600 },
      { demo: demoMode },
    )
    if (generationRef.current !== gen) return
    setMinting(false)
    setSource(r.source)
    setError(r.error)
    setResult(r.data)
  }

  const token = result?.token ?? null

  return (
    <div className={styles.stack}>
      <div className={styles.row}>
        <Segmented label="Auth role" value={role} options={ROLES} onChange={setRole} />
        <span className={styles.spacer} />
        {source && <SourceBadge source={source} />}
      </div>
      {needsUser && (
        <div className={styles.row}>
          <input
            className={styles.input}
            aria-label="auth.users id"
            placeholder="auth.users id"
            value={userId}
            onChange={(e) => setUserId(e.target.value)}
          />
          <input
            className={styles.input}
            aria-label="email"
            placeholder="email"
            value={email}
            onChange={(e) => setEmail(e.target.value)}
          />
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
          {result?.rlsSessionSql && <CodeBlock title="RLS session SQL" code={result.rlsSessionSql} />}
        </>
      )}
    </div>
  )
}

type MailInboxItem = Omit<MailMessage, 'to' | 'from'> & {
  to: MailAddressInput
  from?: MailAddressInput
  created?: string
  snippet?: string
}

export const MailInbox = ({ messages }: { messages: MailInboxItem[] }) => {
  const list = messages ?? []
  if (list.length === 0) return <div className={styles.notice}>No mail captured yet.</div>
  return (
    <ul className={local.inbox} aria-label="captured mail">
      {list.map((m, idx) => {
        const text = m.text || m.snippet || ''
        const otp = m.otpCodes?.[0] ?? extractOtp(text)
        const link = m.magicLinks?.[0] ?? extractMagicLink(text)
        const toText = formatMailAddress(m.to)
        const fromText = formatMailAddress(m.from)
        const timestamp = m.receivedAt || m.created || ''
        return (
          <li key={m.id || `mail-${idx}`} className={local.mail}>
            <div className={styles.row}>
              <strong>{m.subject || '(no subject)'}</strong>
              <span className={styles.spacer} />
              <span className={cn(styles.muted, styles.num)}>{relativeTime(timestamp)}</span>
            </div>
            {fromText && <span className={styles.muted}>from {fromText}</span>}
            <span className={styles.muted}>to {toText || '—'}</span>
            <div className={styles.row}>
              {otp && (
                <span className={local.otp} data-testid="otp">
                  {otp}
                </span>
              )}
              {otp && (
                <span className={styles.copyGroup}>
                  <CopyButton text={otp} label="Copy code" />
                </span>
              )}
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
  const sinks = state.sinks ?? []
  if (sinks.length === 0) {
    return (
      <div className={styles.notice} data-testid="sinks-summary">
        {state.state === 'stopped'
          ? 'No Supabase stack running on this clone yet.'
          : 'Safe sinks are not applied on this branch.'}
      </div>
    )
  }
  const summary = sinkSummary(sinks)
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
          {sinks.map((s) => (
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

const URL_ENTRIES: { key: keyof NonNullable<SupabaseState['urls']>; label: string }[] = [
  { key: 'api', label: 'API' },
  { key: 'rest', label: 'REST' },
  { key: 'auth', label: 'Auth' },
  { key: 'mailpitUi', label: 'Mailpit UI' },
  { key: 'studio', label: 'Studio' },
  { key: 'app', label: 'App' },
]

export const Supabase = () => {
  const { client, status, clone, demoMode } = useStudio()
  const branchId = clone?.id || clone?.branch || 'main'
  const hasSupabaseCap = Boolean(status?.data?.capabilities?.some((c) => c.key === 'supabase' && c.enabled))

  // Supabase stack state
  const [state, setState] = useState<SupabaseState | null>(null)
  const [profile, setProfile] = useState<ProfileId>('api')
  const [piiIsolated, setPiiIsolated] = useState(false)
  const [appContainerImage, setAppContainerImage] = useState('')
  const [appContainerPort, setAppContainerPort] = useState('3000')
  const [updatingStack, setUpdatingStack] = useState(false)
  const [mail, setMail] = useState<MailMessage[]>([])
  const [mailSource, setMailSource] = useState<Source | null>(null)
  const [mailError, setMailError] = useState<string | null>(null)
  const [source, setSource] = useState<Source | null>(null)
  const [error, setError] = useState<string | null>(null)

  // Governance policy & provenance state
  const [policy, setPolicy] = useState<QuotaPolicy | null>(null)
  const [allowedShasInput, setAllowedShasInput] = useState('')
  const [policySource, setPolicySource] = useState<Source | null>(null)
  const [policyError, setPolicyError] = useState<string | null>(null)
  const [policySaved, setPolicySaved] = useState(false)
  const [savingPolicy, setSavingPolicy] = useState(false)

  const [provId, setProvId] = useState(branchId)
  const [provResult, setProvResult] = useState<ProvenanceResponse | null>(null)
  const [provError, setProvError] = useState<string | null>(null)
  const [evalDecision, setEvalDecision] = useState<GovernanceDecision | null>(null)

  const stateGenRef = useRef(0)
  const mailGenRef = useRef(0)
  const policyGenRef = useRef(0)
  const provGenRef = useRef(0)

  const loadMail = useCallback(() => {
    if (!hasSupabaseCap) return
    const gen = mailGenRef.current + 1
    mailGenRef.current = gen
    client.listMail(branchId, { demo: demoMode }).then((r) => {
      if (mailGenRef.current !== gen) return
      setMail(r.data ?? [])
      setMailSource(r.source)
      setMailError(r.error)
    })
  }, [client, branchId, demoMode, hasSupabaseCap])

  const loadGovernance = useCallback(() => {
    const gen = policyGenRef.current + 1
    policyGenRef.current = gen
    setPolicy(null)
    setAllowedShasInput('')
    setPolicySaved(false)
    setPolicyError(null)
    setEvalDecision(null)
    client.getGovernancePolicy({ demo: demoMode }).then((r) => {
      if (policyGenRef.current !== gen) return
      setPolicySource(r.source)
      setPolicyError(r.error)
      setPolicy(r.data)
      setAllowedShasInput((r.data?.allowedMaskingShas ?? []).join(', '))
    })
  }, [client, demoMode])

  const loadProvenance = useCallback(
    (targetId: string) => {
      if (!targetId.trim()) return
      const gen = provGenRef.current + 1
      provGenRef.current = gen
      client.getProvenance(targetId.trim(), { demo: demoMode }).then((r) => {
        if (provGenRef.current !== gen) return
        setProvError(r.error)
        setProvResult(r.data)
      })
    },
    [client, demoMode],
  )

  useEffect(() => {
    const gen = stateGenRef.current + 1
    stateGenRef.current = gen
    setUpdatingStack(false)
    setState(null)
    setError(null)
    setMail([])
    setMailError(null)
    setProvResult(null)
    setProvError(null)
    setEvalDecision(null)
    if (hasSupabaseCap) {
      client.getSupabaseState(branchId, { demo: demoMode }).then((r) => {
        if (stateGenRef.current !== gen) return
        setSource(r.source)
        setError(r.error)
        setState(r.data)
        if (r.data) {
          setProfile(r.data.profile)
          setPiiIsolated(Boolean(r.data.networkIsolated))
        }
      })
      loadMail()
    }
    setProvId(branchId)
    loadProvenance(branchId)
  }, [client, branchId, demoMode, hasSupabaseCap, loadMail, loadProvenance])

  useEffect(loadGovernance, [loadGovernance])

  const applyStack = async (nextProfile: ProfileId, nextPiiIsolated: boolean, includeApp = true) => {
    if (updatingStack) return
    const gen = stateGenRef.current + 1
    stateGenRef.current = gen
    setUpdatingStack(true)
    setError(null)
    const r = await client.updateSupabaseStack(branchId, nextProfile, {
      demo: demoMode,
      piiIsolated: nextPiiIsolated ? true : undefined,
      ...(includeApp && appContainerImage.trim()
        ? {
            appContainerImage: appContainerImage.trim(),
            appContainerPort: parseInt(appContainerPort, 10) || undefined,
          }
        : {}),
    })
    if (stateGenRef.current !== gen) return
    setUpdatingStack(false)
    setSource(r.source)
    setError(r.error)
    if (!r.data) return
    setState(r.data)
    setProfile(r.data.profile)
    setPiiIsolated(Boolean(r.data.networkIsolated))
  }

  const onProfileChange = (next: ProfileId) => {
    applyStack(next, piiIsolated)
  }

  const onTogglePiiIsolated = async (checked: boolean) => {
    setPiiIsolated(checked)
    if (updatingStack) return
    const gen = stateGenRef.current + 1
    stateGenRef.current = gen
    setUpdatingStack(true)
    setError(null)
    const r = await client.updateSupabaseStack(branchId, profile, {
      demo: demoMode,
      piiIsolated: checked,
      ...(appContainerImage.trim()
        ? {
            appContainerImage: appContainerImage.trim(),
            appContainerPort: parseInt(appContainerPort, 10) || undefined,
          }
        : {}),
    })
    if (stateGenRef.current !== gen) return
    setUpdatingStack(false)
    setSource(r.source)
    setError(r.error)
    if (!r.data) return
    setState(r.data)
    setProfile(r.data.profile)
    setPiiIsolated(Boolean(r.data.networkIsolated))
  }

  const onStopStack = async () => {
    if (updatingStack) return
    const gen = stateGenRef.current + 1
    stateGenRef.current = gen
    setUpdatingStack(true)
    setError(null)
    const r = await client.deleteSupabaseStack(branchId, { demo: demoMode })
    if (stateGenRef.current !== gen) return
    setUpdatingStack(false)
    setSource(r.source)
    setError(r.error)
    if (r.data) {
      setState((prev) => (prev ? { ...prev, state: r.data.state } : prev))
    }
  }

  const onApplySinks = async () => {
    if (updatingStack) return
    setUpdatingStack(true)
    setError(null)
    const r = await client.applySupabaseSinks(branchId, { demo: demoMode })
    setUpdatingStack(false)
    if (r.error) setError(r.error)
    else {
      const refreshed = await client.getSupabaseState(branchId, { demo: demoMode })
      if (refreshed.data) setState(refreshed.data)
    }
  }

  const onSavePolicy = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!policy || savingPolicy) return
    setSavingPolicy(true)
    setPolicyError(null)
    setPolicySaved(false)
    const shas = allowedShasInput
      .split(/[\s,]+/)
      .map((s) => s.trim())
      .filter(Boolean)
    const next: QuotaPolicy = { ...policy, allowedMaskingShas: shas }
    const r = await client.updateGovernancePolicy(next, { demo: demoMode })
    setSavingPolicy(false)
    setPolicySource(r.source)
    if (r.error) {
      setPolicyError(r.error)
    } else if (r.data) {
      setPolicy(r.data)
      setAllowedShasInput((r.data.allowedMaskingShas ?? []).join(', '))
      setPolicySaved(true)
    }
  }

  const onEvaluatePolicy = async () => {
    const r = await client.evaluateGovernance(
      { action: 'clone', snapshotId: provResult?.provenance?.snapshotId || provId, agent: 'studio' },
      { demo: demoMode },
    )
    setProvError(r.error)
    setEvalDecision(r.data)
  }

  const urls = state?.urls
  const visibleUrls = urls ? URL_ENTRIES.filter((entry) => Boolean(urls[entry.key])) : []

  return (
    <div className={styles.stack}>
      <div className={styles.split}>
        <Card
          title="Quotas & PII guardrails"
          description="Enforce clone quotas, masking mandates, and zero-egress isolation."
          actions={policySource && <SourceBadge source={policySource} />}
        >
          <ErrorNotice error={policyError} />
          {policySaved && (
            <div className={cn(styles.notice, styles.okNotice)} role="status">
              Governance policy saved.
            </div>
          )}
          {policy && (
            <form className={styles.stack} onSubmit={onSavePolicy} data-testid="governance-policy-form">
              <div className={local.policyGrid}>
                <label className={styles.label}>
                  Max clones / user
                  <input
                    type="number"
                    min={0}
                    className={styles.input}
                    aria-label="Max clones per user"
                    value={policy.maxClonesPerUser}
                    onChange={(e) => setPolicy({ ...policy, maxClonesPerUser: Number(e.target.value) || 0 })}
                  />
                </label>
                <label className={styles.label}>
                  Max clones / agent
                  <input
                    type="number"
                    min={0}
                    className={styles.input}
                    aria-label="Max clones per agent"
                    value={policy.maxClonesPerAgent}
                    onChange={(e) => setPolicy({ ...policy, maxClonesPerAgent: Number(e.target.value) || 0 })}
                  />
                </label>
                <label className={styles.label}>
                  Default idle TTL (min)
                  <input
                    type="number"
                    min={0}
                    className={styles.input}
                    aria-label="Default idle TTL minutes"
                    value={policy.defaultIdleTTLMinutes}
                    onChange={(e) => setPolicy({ ...policy, defaultIdleTTLMinutes: Number(e.target.value) || 0 })}
                  />
                </label>
              </div>
              <div className={styles.row}>
                <label className={styles.row}>
                  <input
                    type="checkbox"
                    checked={policy.requireMaskedForAgents}
                    onChange={(e) => setPolicy({ ...policy, requireMaskedForAgents: e.target.checked })}
                  />
                  <span>Require masked for agents</span>
                </label>
                <label className={styles.row}>
                  <input
                    type="checkbox"
                    checked={policy.requireMaskedForPull}
                    onChange={(e) => setPolicy({ ...policy, requireMaskedForPull: e.target.checked })}
                  />
                  <span>Require masked for ZFS pull</span>
                </label>
                <label className={styles.row}>
                  <input
                    type="checkbox"
                    checked={policy.require_network_isolation_for_pii}
                    onChange={(e) => setPolicy({ ...policy, require_network_isolation_for_pii: e.target.checked })}
                  />
                  <span>Require PII network isolation</span>
                </label>
              </div>
              <label className={styles.label}>
                Allowed masking policy SHAs (comma-separated)
                <input
                  className={styles.input}
                  aria-label="Allowed masking policy SHAs"
                  value={allowedShasInput}
                  onChange={(e) => setAllowedShasInput(e.target.value)}
                  placeholder="64-char SHA-256 hex digest"
                />
              </label>
              <div className={styles.row}>
                <button type="submit" className={btn('primary')} disabled={savingPolicy}>
                  {savingPolicy ? 'Saving…' : 'Save policy'}
                </button>
              </div>
            </form>
          )}
        </Card>

        <Card
          title="Provenance & policy check"
          description="Verify masking provenance on any snapshot, branch, or clone."
        >
          <div className={styles.row}>
            <input
              className={styles.input}
              style={{ flex: 1 }}
              aria-label="Provenance entity ID"
              value={provId}
              onChange={(e) => setProvId(e.target.value)}
              placeholder="Clone or snapshot ID"
            />
            <button type="button" className={btn(undefined, 'small')} onClick={() => loadProvenance(provId)}>
              Inspect
            </button>
            <button type="button" className={btn('primary', 'small')} onClick={onEvaluatePolicy}>
              Evaluate policy
            </button>
          </div>
          <ErrorNotice error={provError} />
          {provResult?.provenance && (
            <div className={styles.subPanel} data-testid="provenance-card">
              <div className={styles.row}>
                <Pill tone={provResult.provenance.masked ? 'ok' : 'warn'} testId="provenance-masked-badge">
                  {provResult.provenance.masked ? 'masked' : 'unmasked'}
                </Pill>
                <Pill tone={provResult.stamped ? 'info' : 'neutral'} plain>
                  {provResult.stamped ? 'stamped' : 'derived'}
                </Pill>
                {provResult.provenance.pgVersion && (
                  <Pill tone="neutral" plain>
                    PG {provResult.provenance.pgVersion}
                  </Pill>
                )}
              </div>
              {provResult.provenance.maskingPolicySha && (
                <div className={styles.row}>
                  <span className={styles.muted}>policy_sha</span>
                  <code className={styles.monoWrap} data-testid="provenance-policy-sha">
                    {provResult.provenance.maskingPolicySha}
                  </code>
                </div>
              )}
              <div className={cn(styles.muted, styles.num)}>
                kind: {provResult.kind} · parent: {provResult.provenance.parentBranch || '—'} · lag: {provResult.provenance.lagSeconds ?? 0}s
              </div>
            </div>
          )}
          {evalDecision && (
            <div className={cn(styles.notice, evalDecision.allowed ? styles.okNotice : styles.errorNotice)}>
              <strong>{evalDecision.allowed ? 'ALLOWED' : 'DENIED'}</strong>
              <span>{evalDecision.reason || evalDecision.rule || 'Evaluated against current policy.'}</span>
            </div>
          )}
        </Card>
      </div>

      {hasSupabaseCap && (
        <>
          <Card
            title="Real-data branch profile"
            description="Configure companion stack services, zero-egress PII isolation, and preview app containers."
            actions={
              <div className={styles.row}>
                {source && <SourceBadge source={source} />}
                {state && state.state !== 'stopped' && (
                  <button type="button" className={btn(undefined, 'small')} onClick={onStopStack} disabled={updatingStack}>
                    Stop stack
                  </button>
                )}
              </div>
            }
          >
            <ErrorNotice error={error} />
            <div className={styles.row}>
              {state && (
                <Pill tone="neutral" plain>
                  RAM budget <span className={styles.num}>{state.budgetMiB} MiB</span>
                </Pill>
              )}
              {state?.state && (
                <Pill tone={state.state === 'running' ? 'ok' : 'neutral'} plain testId="stack-state">
                  {state.state}
                </Pill>
              )}
              {state?.networkIsolated && (
                <Pill tone="ok" testId="pii-isolated-badge">
                  PII isolated{state.internalNetwork ? ` · ${state.internalNetwork}` : ''}
                </Pill>
              )}
              <span className={styles.spacer} />
              <label className={styles.row}>
                <input
                  type="checkbox"
                  aria-label="PII isolated (--pii-isolated)"
                  checked={piiIsolated}
                  disabled={updatingStack}
                  onChange={(e) => onTogglePiiIsolated(e.target.checked)}
                />
                <span>PII isolated (--pii-isolated)</span>
              </label>
            </div>

            <ProfileSwitcher value={profile} budgetMiB={state?.budgetMiB ?? 0} onChange={onProfileChange} disabled={updatingStack} />

            <div className={styles.row}>
              <label className={styles.label} style={{ flex: 2 }}>
                Preview app container image (optional)
                <input
                  className={styles.input}
                  aria-label="App container image"
                  placeholder="ghcr.io/org/app:pr-42"
                  value={appContainerImage}
                  onChange={(e) => setAppContainerImage(e.target.value)}
                  disabled={updatingStack}
                />
              </label>
              <label className={styles.label}>
                Port
                <input
                  className={styles.input}
                  style={{ width: 90 }}
                  aria-label="App container port"
                  value={appContainerPort}
                  onChange={(e) => setAppContainerPort(e.target.value)}
                  disabled={updatingStack}
                />
              </label>
              <button
                type="button"
                className={btn('primary')}
                style={{ alignSelf: 'flex-end' }}
                disabled={updatingStack}
                onClick={() => applyStack(profile, piiIsolated, true)}
              >
                {updatingStack ? 'Applying…' : 'Apply stack'}
              </button>
            </div>

            {visibleUrls.length > 0 && (
              <div className={styles.tableWrap}>
                <table className={styles.table} aria-label="Companion stack endpoints">
                  <tbody>
                    {visibleUrls.map((entry) => (
                      <tr key={entry.key}>
                        <td className={styles.muted}>{entry.label}</td>
                        <td>
                          <code className={styles.monoWrap}>{urls?.[entry.key]}</code>
                        </td>
                        <td className={styles.right}>
                          <span className={styles.copyGroup}>
                            <CopyButton text={urls?.[entry.key] ?? ''} />
                          </span>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </Card>

          <div className={styles.split}>
            <Card title="Impersonate an auth user" description="Mint a JWT for anon, a real auth.users row or service_role.">
              <JwtMinter branchId={branchId} demoMode={demoMode} />
            </Card>
            <div className={styles.stack}>
              <Card
                title="Mailpit inbox"
                description="Auth email is captured, never sent."
                actions={mailSource && <SourceBadge source={mailSource} />}
              >
                <ErrorNotice error={mailError} />
                {!mailError && <MailInbox messages={mail} />}
              </Card>
              <Card
                title="Safe sinks"
                description="pg_net and webhooks are captured on branches."
                actions={
                  <div className={styles.row}>
                    {source && <SourceBadge source={source} />}
                    <button type="button" className={btn(undefined, 'small')} onClick={onApplySinks} disabled={updatingStack}>
                      Apply sinks
                    </button>
                  </div>
                }
              >
                <ErrorNotice error={error} />
                {state ? <SinkBadges state={state} source={source} /> : !error && <div className={styles.notice}>Sink status unavailable.</div>}
              </Card>
            </div>
          </div>
        </>
      )}
    </div>
  )
}

export const Governance = Supabase
