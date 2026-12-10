import React, { useState } from 'react'
import cn from 'classnames'
import copyToClipboard from 'copy-to-clipboard'

import type { Source } from '@postgres.ai/shared/v5/types'
import type { Tone } from '@postgres.ai/shared/v5/lib/verdict'

import styles from '../styles.module.scss'

export const btn = (variant?: 'primary' | 'danger', size?: 'small') =>
  cn(
    styles.button,
    variant === 'primary' && styles.primary,
    variant === 'danger' && styles.danger,
    size && styles.small,
  )

type PillProps = { tone: Tone; children: React.ReactNode; plain?: boolean; title?: string; testId?: string }

export const Pill = ({ tone, children, plain, title, testId }: PillProps) => (
  <span className={cn(styles.pill, styles[tone], plain && styles.plain)} title={title} data-testid={testId}>
    {children}
  </span>
)

type CardProps = {
  eyebrow?: string
  title: string
  description?: string
  actions?: React.ReactNode
  children: React.ReactNode
  className?: string
}

export const Card = ({ eyebrow, title, description, actions, children, className }: CardProps) => (
  <section className={cn(styles.card, className)} aria-label={title}>
    <header className={styles.cardHeader}>
      <div>
        {eyebrow && <div className={styles.eyebrow}>{eyebrow}</div>}
        <h2>{title}</h2>
        {description && <p>{description}</p>}
      </div>
      <div className={styles.spacer} />
      {actions}
    </header>
    {children}
  </section>
)

type StatCardProps = {
  label: string
  value: React.ReactNode
  sub?: React.ReactNode
  testId?: string
}

export const StatCard = ({ label, value, sub, testId }: StatCardProps) => (
  <div className={styles.statCard} data-testid={testId}>
    <span className={styles.eyebrow}>{label}</span>
    <span className={styles.statValue}>{value}</span>
    {sub && <span className={styles.statSub}>{sub}</span>}
  </div>
)

export const CopyButton = ({ text, label = 'Copy' }: { text: string; label?: string }) => {
  const [copied, setCopied] = useState(false)
  const onCopy = () => {
    copyToClipboard(text)
    setCopied(true)
    window.setTimeout(() => setCopied(false), 1200)
  }
  return (
    <button type="button" onClick={onCopy} aria-label={`${label}: ${text.slice(0, 40)}`}>
      {copied ? 'Copied' : label}
    </button>
  )
}

export const CodeBlock = ({ title, code }: { title: string; code: string }) => (
  <figure className={styles.code}>
    <figcaption className={styles.codeHeader}>
      <span>{title}</span>
      <CopyButton text={code} />
    </figcaption>
    <pre>
      <code>{code}</code>
    </pre>
  </figure>
)

export const SourceBadge = ({ source }: { source: Source }) =>
  source === 'live' ? (
    <Pill tone="ok">live</Pill>
  ) : (
    <Pill tone="neutral" title="Showing simulated demo data">
      demo data
    </Pill>
  )

export const ErrorNotice = ({ error, onTryDemo }: { error: string | null; onTryDemo?: () => void }) =>
  error ? (
    <div role="alert" className={cn(styles.notice, styles.errorNotice)}>
      <span>{error}</span>
      {onTryDemo && (
        <>
          <span className={styles.spacer} />
          <button type="button" className={btn(undefined, 'small')} onClick={onTryDemo}>
            Try Demo Mode
          </button>
        </>
      )}
    </div>
  ) : null

export const Meter = ({ ratio, tone, label }: { ratio: number; tone: Tone; label: string }) => (
  <div
    className={styles.meter}
    role="meter"
    aria-label={label}
    aria-valuemin={0}
    aria-valuemax={100}
    aria-valuenow={Math.round(ratio * 100)}
  >
    <span className={styles[tone]} style={{ width: `${Math.max(2, Math.min(100, ratio * 100))}%` }} />
  </div>
)

type Option<T extends string> = { value: T; label: string }

type SegmentedProps<T extends string> = { label: string; value: T; options: Option<T>[]; onChange: (v: T) => void }

export const Segmented = <T extends string>({ label, value, options, onChange }: SegmentedProps<T>) => (
  <div className={styles.segmented} role="group" aria-label={label}>
    {options.map((o) => (
      <button key={o.value} type="button" aria-pressed={o.value === value} onClick={() => onChange(o.value)}>
        {o.label}
      </button>
    ))}
  </div>
)

export const isSubmitShortcut = (e: React.KeyboardEvent) => e.key === 'Enter' && (e.metaKey || e.ctrlKey)
