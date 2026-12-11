import React, { useMemo, useState } from 'react'
import cn from 'classnames'
import copy from 'copy-to-clipboard'

import type { Instance as InstanceEntity } from '@postgres.ai/shared/types/api/entities/instance'
import type { Snapshot } from '@postgres.ai/shared/types/api/entities/snapshot'
import type { Branch } from '@postgres.ai/shared/types/api/endpoints/getBranches'
import { formatBytesIEC } from '@postgres.ai/shared/utils/units'
import { round } from '@postgres.ai/shared/utils/numbers'
import { generatePassword } from '@postgres.ai/shared/helpers/getEntropy'
import {
  v5CloneCreateCommand,
  v5CloneStatusCommand,
  v5SubcloneCreateCommand,
} from '@postgres.ai/shared/v5/lib/cli'

import type { InstanceV5Config } from '../Instance/context'
import { V5Surface } from '../Instance/V5Panels'
import { btn, Card, CodeBlock, ErrorNotice } from '../Studio/components'
import studioStyles from '../Studio/styles.module.scss'
import type { FormValues } from './useForm'
import styles from './v5.module.scss'

export type CreateCloneV5Props = {
  instance: InstanceEntity
  isPlatform?: boolean
  org?: string
  project?: string
  v5?: InstanceV5Config
  branchesList: Branch[]
  selectedBranchKey: string
  snapshots: Snapshot[]
  values: FormValues
  errors: Partial<Record<keyof FormValues, string>>
  isCreatingClone: boolean
  isCreatingSubclones: boolean
  cloneError: string | null
  subcloneWarning: string | null
  createdCloneId: string | null
  showPassword: boolean
  passwordGenerated: boolean
  onToggleShowPassword: () => void
  onSelectBranch: (compositeKey: string) => void
  onChangeField: <K extends keyof FormValues>(field: K, value: FormValues[K]) => void
  onClearPasswordError: () => void
  onPasswordGenerated: (generated: boolean) => void
  onSubmit: () => void
  onOpenClone: (cloneId: string) => void
}

const ALL_DURATION_OPTIONS = [
  { value: '60', minutes: 60, label: '1 hour' },
  { value: '720', minutes: 720, label: '12 hours' },
  { value: '1440', minutes: 1440, label: '1 day' },
  { value: '2880', minutes: 2880, label: '2 days' },
  { value: '4320', minutes: 4320, label: '3 days' },
  { value: '5760', minutes: 5760, label: '4 days' },
  { value: '7200', minutes: 7200, label: '5 days' },
  { value: '8640', minutes: 8640, label: '6 days' },
  { value: '10080', minutes: 10080, label: '7 days' },
  { value: '20160', minutes: 20160, label: '14 days' },
  { value: '43200', minutes: 43200, label: '30 days' },
]

export const CreateCloneV5 = ({
  instance,
  isPlatform,
  org,
  project,
  v5,
  branchesList,
  selectedBranchKey,
  snapshots,
  values,
  errors,
  isCreatingClone,
  isCreatingSubclones,
  cloneError,
  subcloneWarning,
  createdCloneId,
  showPassword,
  passwordGenerated,
  onToggleShowPassword,
  onSelectBranch,
  onChangeField,
  onClearPasswordError,
  onPasswordGenerated,
  onSubmit,
  onOpenClone,
}: CreateCloneV5Props) => {
  const [copiedPwd, setCopiedPwd] = useState(false)
  const [subcloneInput, setSubcloneInput] = useState(() => String(values.subcloneCount ?? 0))
  const theme = v5?.theme ?? 'light'
  const effectiveOrg = org || v5?.org
  const effectiveProject = project || v5?.project || instance.projectName || undefined

  const cliTarget = useMemo(
    () => ({
      embedded: Boolean(isPlatform),
      org: effectiveOrg,
      project: effectiveProject,
      apiUrl: v5?.apiUrl,
    }),
    [isPlatform, effectiveOrg, effectiveProject, v5?.apiUrl],
  )

  const createCmd = useMemo(
    () => v5CloneCreateCommand(values, showPassword, cliTarget),
    [values, showPassword, cliTarget],
  )

  const subcloneCmd = useMemo(
    () =>
      values.subcloneCount > 0
        ? v5SubcloneCreateCommand(values.cloneId, values.subcloneCount, cliTarget)
        : null,
    [values.cloneId, values.subcloneCount, cliTarget],
  )

  const statusCmd = useMemo(
    () => v5CloneStatusCommand(values.cloneId, cliTarget),
    [values.cloneId, cliTarget],
  )

  const protectionOptions = useMemo(() => {
    const maxDurationMinutes = instance.state?.cloning?.protectionMaxDurationMinutes ?? 0
    const allowForever = maxDurationMinutes === 0
    return [
      { value: 'none', label: 'No protection' },
      ...ALL_DURATION_OPTIONS.filter(
        (opt) => maxDurationMinutes === 0 || opt.minutes <= maxDurationMinutes,
      ).map(({ value, label }) => ({ value, label })),
      ...(allowForever ? [{ value: '0', label: 'Forever' }] : []),
    ]
  }, [instance.state?.cloning?.protectionMaxDurationMinutes])

  const selectedSnapshot = snapshots.find((s) => s.id === values.snapshotId) ?? snapshots[0]

  const handleCopyPassword = () => {
    if (!values.dbPassword) return
    copy(values.dbPassword)
    setCopiedPwd(true)
    window.setTimeout(() => setCopiedPwd(false), 1200)
  }

  const handleGeneratePassword = () => {
    const next = generatePassword(16)
    onChangeField('dbPassword', next)
    onPasswordGenerated(true)
    onClearPasswordError()
  }

  return (
    <V5Surface theme={theme} testId="v5-create-clone-page">
      <div className={styles.page}>
        <div className={styles.layout}>
          {/* Left column: Form card */}
          <form
            className={cn(studioStyles.card, styles.formCard)}
            onSubmit={(e) => {
              e.preventDefault()
              onSubmit()
            }}
            noValidate
          >
            {/* Section 1: Source & Identity */}
            <div className={styles.section}>
              <h2 className={styles.sectionTitle}>Clone source</h2>

              <div className={styles.field}>
                <label className={styles.fieldLabel} htmlFor="clone-id">
                  Clone ID
                </label>
                <input
                  id="clone-id"
                  type="text"
                  className={cn(studioStyles.input, styles.control)}
                  placeholder="Auto-generated if empty"
                  value={values.cloneId}
                  onChange={(e) =>
                    onChangeField('cloneId', e.target.value.replace(/\s/g, ''))
                  }
                  disabled={isCreatingClone}
                  aria-invalid={Boolean(errors.cloneId)}
                />
                {errors.cloneId && (
                  <span className={styles.fieldError}>{errors.cloneId}</span>
                )}
              </div>

              {branchesList.length > 0 && (
                <div className={styles.field}>
                  <label className={styles.fieldLabel} htmlFor="clone-branch">
                    Branch
                  </label>
                  <select
                    id="clone-branch"
                    className={cn(studioStyles.select, styles.control)}
                    value={selectedBranchKey}
                    onChange={(e) => onSelectBranch(e.target.value)}
                    disabled={isCreatingClone}
                    aria-invalid={Boolean(errors.branch)}
                  >
                    {branchesList.map((branch) => {
                      const key = `${branch.name}|${branch.baseDataset}`
                      return (
                        <option key={key} value={key}>
                          {branch.name} ({branch.baseDataset})
                        </option>
                      )
                    })}
                  </select>
                </div>
              )}

              <div className={styles.field}>
                <label className={styles.fieldLabel} htmlFor="clone-snapshot">
                  Snapshot *
                </label>
                <select
                  id="clone-snapshot"
                  className={cn(studioStyles.select, styles.control)}
                  value={values.snapshotId}
                  onChange={(e) => onChangeField('snapshotId', e.target.value)}
                  disabled={snapshots.length === 0 || isCreatingClone}
                  aria-invalid={Boolean(errors.snapshotId)}
                >
                  {snapshots.map((snapshot, i) => {
                    const parts = [
                      snapshot.dataStateAt || snapshot.id,
                      i === 0 ? 'latest' : null,
                      snapshot.message || null,
                    ].filter(Boolean)
                    return (
                      <option key={snapshot.id} value={snapshot.id}>
                        {parts.join(' · ')}
                      </option>
                    )
                  })}
                </select>
                {selectedSnapshot?.id && (
                  <span className={styles.snapshotMeta}>{selectedSnapshot.id}</span>
                )}
                <span className={styles.fieldHelp}>
                  Uses the latest snapshot by default. Pick an earlier snapshot if you need a previous state.
                </span>
              </div>
            </div>

            {/* Section 2: Credentials */}
            <div className={styles.section}>
              <h2 className={styles.sectionTitle}>Database credentials</h2>

              <div className={styles.field}>
                <label className={styles.fieldLabel} htmlFor="db-user">
                  Database username *
                </label>
                <input
                  id="db-user"
                  type="text"
                  className={cn(studioStyles.input, styles.control)}
                  value={values.dbUser}
                  onChange={(e) => onChangeField('dbUser', e.target.value)}
                  disabled={isCreatingClone}
                  aria-invalid={Boolean(errors.dbUser)}
                />
                {errors.dbUser && (
                  <span className={styles.fieldError}>{errors.dbUser}</span>
                )}
              </div>

              <div className={styles.field}>
                <label className={styles.fieldLabel} htmlFor="db-password">
                  Database password *
                </label>
                <div className={styles.passwordRow}>
                  <input
                    id="db-password"
                    type={showPassword ? 'text' : 'password'}
                    className={cn(studioStyles.input, styles.control)}
                    value={values.dbPassword}
                    onChange={(e) => {
                      onChangeField('dbPassword', e.target.value)
                      onPasswordGenerated(false)
                      if (errors.dbPassword) onClearPasswordError()
                    }}
                    disabled={isCreatingClone}
                    aria-invalid={Boolean(errors.dbPassword)}
                  />
                  <button
                    type="button"
                    className={btn()}
                    onClick={onToggleShowPassword}
                    disabled={isCreatingClone}
                  >
                    {showPassword ? 'Hide' : 'Show'}
                  </button>
                  <button
                    type="button"
                    className={btn()}
                    onClick={handleGeneratePassword}
                    disabled={isCreatingClone}
                  >
                    Generate
                  </button>
                  <button
                    type="button"
                    className={btn()}
                    onClick={handleCopyPassword}
                    disabled={isCreatingClone || !values.dbPassword}
                  >
                    {copiedPwd ? 'Copied' : 'Copy'}
                  </button>
                </div>
                {passwordGenerated && (
                  <span className={styles.fieldHelp}>
                    New password generated. Copy and save it securely.
                  </span>
                )}
                {errors.dbPassword ? (
                  <span className={styles.fieldError}>{errors.dbPassword}</span>
                ) : (
                  <span className={styles.fieldHelp}>
                    The password is not stored and cannot be read after creation.
                  </span>
                )}
              </div>
            </div>

            {/* Section 3: Protection & Subclones */}
            <div className={styles.section}>
              <h2 className={styles.sectionTitle}>Options</h2>

              <div className={styles.field}>
                <label className={styles.fieldLabel} htmlFor="clone-protection">
                  Deletion protection
                </label>
                <select
                  id="clone-protection"
                  className={cn(studioStyles.select, styles.control)}
                  value={values.protectionDurationMinutes}
                  onChange={(e) =>
                    onChangeField('protectionDurationMinutes', e.target.value)
                  }
                  disabled={isCreatingClone}
                >
                  {protectionOptions.map((opt) => (
                    <option key={opt.value} value={opt.value}>
                      {opt.label}
                    </option>
                  ))}
                </select>
                <span className={styles.fieldHelp}>
                  Protected clones cannot be deleted manually or automatically until the protection expires.
                </span>
              </div>

              <div className={styles.inlineField}>
                <div className={styles.field}>
                  <label className={styles.fieldLabel} htmlFor="subclone-count">
                    Pre-create PG18 subclones (count)
                  </label>
                  <span className={styles.fieldHelp}>
                    Optional (Postgres 18+): create copy-on-write databases inside this clone for parallel test workers or agents. Leave 0 to skip.
                  </span>
                  {errors.subcloneCount && (
                    <span className={styles.fieldError}>{errors.subcloneCount}</span>
                  )}
                </div>
                <input
                  id="subclone-count"
                  type="text"
                  inputMode="numeric"
                  pattern="[0-9]*"
                  className={cn(studioStyles.input, styles.subcloneInput)}
                  value={subcloneInput}
                  onChange={(e) => {
                    const digits = e.target.value.replace(/[^0-9]/g, '').replace(/^0+(?=\d)/, '')
                    setSubcloneInput(digits)
                    if (digits === '') {
                      onChangeField('subcloneCount', 0)
                      return
                    }
                    const parsed = Math.max(0, Math.min(64, parseInt(digits, 10)))
                    setSubcloneInput(String(parsed))
                    onChangeField('subcloneCount', parsed)
                  }}
                  onBlur={() => {
                    if (subcloneInput === '') {
                      setSubcloneInput('0')
                    }
                  }}
                  disabled={isCreatingClone}
                  aria-invalid={Boolean(errors.subcloneCount)}
                />
              </div>
            </div>

            {/* Footer */}
            <div className={styles.footer}>
              <ErrorNotice error={cloneError} />

              {subcloneWarning && createdCloneId && (
                <div
                  role="alert"
                  className={cn(studioStyles.notice, studioStyles.warnNotice, styles.warningBlock)}
                >
                  <div>{subcloneWarning}</div>
                  <button
                    type="button"
                    className={btn(undefined, 'small')}
                    onClick={() => onOpenClone(createdCloneId)}
                  >
                    Open clone
                  </button>
                </div>
              )}

              <div className={styles.footerRow}>
                <button
                  type="submit"
                  className={btn('primary')}
                  disabled={isCreatingClone}
                >
                  {isCreatingSubclones ? 'Pre-creating subclones...' : 'Create clone'}
                </button>

                <div className={styles.metaSummary}>
                  <span>
                    Data size:{' '}
                    <strong>
                      {instance.state?.dataSize
                        ? formatBytesIEC(instance.state.dataSize)
                        : '—'}
                    </strong>
                  </span>
                  <span>
                    Estimated time:{' '}
                    <strong>
                      {instance.state?.cloning?.expectedCloningTime !== undefined
                        ? `~${round(instance.state.cloning.expectedCloningTime, 2)} s`
                        : '—'}
                    </strong>
                  </span>
                </div>
              </div>
            </div>
          </form>

          {/* Right column: Sticky CLI & Agent preview */}
          <div className={styles.preview}>
            <Card
              title="CLI & Agent preview"
              description="Updates live as you edit the form. Copy and paste into your terminal or coding agent."
            >
              <CodeBlock
                title="Create clone"
                code={createCmd.display}
                copyText={createCmd.copy}
                testId="v5-create-clone-cli"
              />

              {subcloneCmd && (
                <CodeBlock
                  title="Pre-create PG18 subclones (run after clone is ready)"
                  code={subcloneCmd}
                  testId="v5-create-subclones-cli"
                />
              )}

              <CodeBlock
                title="Check clone status"
                code={statusCmd}
                testId="v5-clone-status-cli"
              />
            </Card>
          </div>
        </div>
      </div>
    </V5Surface>
  )
}
