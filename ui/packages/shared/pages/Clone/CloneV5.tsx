import React, { useMemo, useState } from 'react'
import cn from 'classnames'

import type { Clone as CloneEntity } from '@postgres.ai/shared/types/api/entities/clone'
import type { Instance as InstanceEntity } from '@postgres.ai/shared/types/api/entities/instance'
import { formatBytesIEC } from '@postgres.ai/shared/utils/units'
import { formatDataLag } from '@postgres.ai/shared/utils/date'
import { round } from '@postgres.ai/shared/utils/numbers'
import { getCloneStatusText, getCloneStatusType } from '@postgres.ai/shared/utils/clone'
import { getJdbcConnectionStr } from '@postgres.ai/shared/utils/connection'
import type { Tone } from '@postgres.ai/shared/v5/lib/verdict'
import {
  v5AgentPrompt,
  v5CloneDestroyCommand,
  v5CloneDsn,
  v5CloneProtectCommand,
  v5CloneResetCommand,
  v5PsqlCommand,
  v5SavepointRewindCommand,
  v5SnapshotCreateCommand,
  v5SshTunnelCommands,
} from '@postgres.ai/shared/v5/lib/cli'

import type { InstanceV5Config } from '../Instance/context'
import { ClonesV5Section, V5Surface } from '../Instance/V5Panels'
import { StudioProvider } from '../Studio/context'
import { btn, Card, CodeBlock, CopyButton, ErrorNotice, Pill, Segmented } from '../Studio/components'
import studioStyles from '../Studio/styles.module.scss'
import styles from './styles.module.scss'

type ConnectTab = 'agent' | 'psql' | 'ssh' | 'jdbc'
type CliOp = 'reset' | 'protect' | 'unprotect' | 'destroy' | 'snapshot'

export type CloneV5Props = {
  instance: InstanceEntity
  clone: CloneEntity
  isPlatform?: boolean
  hideBranchingFeatures?: boolean
  org?: string
  project?: string
  v5?: InstanceV5Config
  isDisabledControls: boolean
  isResettingClone: boolean
  isUpgradingClone: boolean
  isDestroyingClone: boolean
  isReloading: boolean
  isUpdatingClone: boolean
  isCreatingSnapshot: boolean
  isUpgradeSupported: boolean
  upgradeUnavailableReason?: string | null
  resetCloneError?: string | null
  destroyCloneError?: string | null
  upgradeCloneError?: string | null
  updateCloneError?: string | null
  protectionOptions: Array<{ value: string; children: string }>
  currentProtectionValue: string
  onProtectionChange: (value: string) => void
  onReset: () => void
  onUpgrade: () => void
  onDestroy: () => void
  onCreateSnapshot: () => void
  onReload: () => void
}

const mapStatusTone = (code: CloneEntity['status']['code']): Tone => {
  const statusType = getCloneStatusType(code)
  if (statusType === 'ok') return 'ok'
  if (statusType === 'warning') return 'warn'
  if (statusType === 'error') return 'bad'
  return 'neutral'
}

export const CloneV5 = ({
  instance,
  clone,
  isPlatform,
  hideBranchingFeatures,
  org,
  project,
  v5,
  isDisabledControls,
  isResettingClone,
  isUpgradingClone,
  isDestroyingClone,
  isReloading,
  isUpdatingClone,
  isCreatingSnapshot,
  isUpgradeSupported,
  upgradeUnavailableReason,
  resetCloneError,
  destroyCloneError,
  upgradeCloneError,
  updateCloneError,
  protectionOptions,
  currentProtectionValue,
  onProtectionChange,
  onReset,
  onUpgrade,
  onDestroy,
  onCreateSnapshot,
  onReload,
}: CloneV5Props) => {
  const [connectTab, setConnectTab] = useState<ConnectTab>('agent')
  const [cliOp, setCliOp] = useState<CliOp>('reset')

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

  const dsn = useMemo(() => v5CloneDsn(clone), [clone])
  const psqlCmd = useMemo(() => v5PsqlCommand(clone), [clone])
  const jdbcStr = useMemo(() => getJdbcConnectionStr(clone), [clone])
  const sshCommands = useMemo(() => v5SshTunnelCommands(instance, clone), [instance, clone])
  const agentPrompt = useMemo(
    () => v5AgentPrompt({ cloneId: clone.id, dsn, target: cliTarget }),
    [clone.id, dsn, cliTarget],
  )
  const rewindCmd = useMemo(
    () => v5SavepointRewindCommand(clone.id, 'before-change', cliTarget),
    [clone.id, cliTarget],
  )

  const cliCommands: Record<CliOp, { label: string; command: string }> = useMemo(
    () => ({
      reset: { label: 'Reset clone', command: v5CloneResetCommand(clone.id, cliTarget) },
      protect: { label: 'Protect clone', command: v5CloneProtectCommand(clone.id, true, cliTarget) },
      unprotect: { label: 'Unprotect clone', command: v5CloneProtectCommand(clone.id, false, cliTarget) },
      destroy: { label: 'Destroy clone', command: v5CloneDestroyCommand(clone.id, cliTarget) },
      snapshot: { label: 'Create snapshot', command: v5SnapshotCreateCommand(clone.id, cliTarget) },
    }),
    [clone.id, cliTarget],
  )

  const availableCliOps: CliOp[] = hideBranchingFeatures
    ? ['reset', 'protect', 'unprotect', 'destroy']
    : ['reset', 'protect', 'unprotect', 'destroy', 'snapshot']

  const activeCli = cliCommands[cliOp] ?? cliCommands.reset
  const statusTone = mapStatusTone(clone.status.code)
  const statusText = getCloneStatusText(clone.status.code)

  const allProtectionItems =
    clone.protected && clone.protectedTillDate
      ? [
          {
            value: 'current',
            children: `Protected until ${clone.protectedTillDate.toLocaleString()}`,
          },
          ...protectionOptions,
        ]
      : protectionOptions

  return (
    <V5Surface theme={theme} testId="v5-clone-page">
      <div className={styles.page}>
        {/* Header / Summary card */}
        <section className={studioStyles.card} aria-label="Clone summary">
          <div className={styles.summaryHeader}>
            <div className={styles.identity}>
              <span className={styles.cloneId}>{clone.id}</span>
              <Pill tone={statusTone}>{statusText}</Pill>
              {!hideBranchingFeatures && clone.branch && (
                <Pill tone="neutral" plain>
                  {clone.branch}
                </Pill>
              )}
              {clone.protected && (
                <Pill tone="info" plain>
                  {clone.protectedTillDate
                    ? `Protected until ${clone.protectedTillDate.toLocaleDateString()}`
                    : 'Protected'}
                </Pill>
              )}
            </div>

            <div className={styles.toolbar}>
              <button
                type="button"
                className={btn()}
                onClick={onReset}
                disabled={isDisabledControls}
              >
                {isResettingClone ? 'Resetting…' : 'Reset'}
              </button>

              <label className={styles.protectionControl}>
                <span className={styles.protectionLabel}>Protection</span>
                <select
                  aria-label="Deletion protection"
                  className={studioStyles.select}
                  value={currentProtectionValue}
                  onChange={(e) => onProtectionChange(e.target.value)}
                  disabled={isDisabledControls || isUpdatingClone}
                >
                  {allProtectionItems.map((opt) => (
                    <option key={opt.value} value={opt.value}>
                      {opt.children}
                    </option>
                  ))}
                </select>
              </label>

              {!hideBranchingFeatures && (
                <button
                  type="button"
                  className={btn()}
                  onClick={onCreateSnapshot}
                  disabled={isDisabledControls}
                >
                  {isCreatingSnapshot ? 'Creating snapshot…' : 'Create snapshot'}
                </button>
              )}

              {isUpgradeSupported && (
                <button
                  type="button"
                  className={btn()}
                  onClick={onUpgrade}
                  disabled={isDisabledControls || Boolean(upgradeUnavailableReason)}
                  title={
                    upgradeUnavailableReason ??
                    'Upgrade clone to a newer PostgreSQL major version'
                  }
                >
                  {isUpgradingClone ? 'Upgrading…' : 'Upgrade'}
                </button>
              )}

              <div className={styles.toolbarEnd}>
                <button
                  type="button"
                  className={btn()}
                  onClick={onReload}
                  disabled={isDisabledControls}
                >
                  {isReloading ? 'Refreshing…' : 'Refresh'}
                </button>
                <button
                  type="button"
                  className={btn('danger')}
                  onClick={onDestroy}
                  disabled={isDisabledControls}
                >
                  {isDestroyingClone ? 'Destroying…' : 'Destroy'}
                </button>
              </div>
            </div>
          </div>

          {clone.status.message && (
            <div
              className={cn(
                studioStyles.notice,
                statusTone === 'bad'
                  ? studioStyles.errorNotice
                  : statusTone === 'warn'
                    ? studioStyles.warnNotice
                    : undefined,
                styles.statusMessage,
              )}
            >
              {clone.status.message}
            </div>
          )}

          <ErrorNotice error={resetCloneError ?? null} />
          <ErrorNotice error={destroyCloneError ?? null} />
          <ErrorNotice error={upgradeCloneError ?? null} />
          <ErrorNotice error={updateCloneError ?? null} />

          <dl className={styles.facts}>
            {!hideBranchingFeatures && (
              <div>
                <dt>Branch</dt>
                <dd>{clone.branch || '—'}</dd>
              </div>
            )}
            <div>
              <dt>Port</dt>
              <dd className={styles.monoFact}>{clone.db?.port || '—'}</dd>
            </div>
            <div>
              <dt>Diff size</dt>
              <dd>
                {clone.metadata?.cloneDiffSize
                  ? formatBytesIEC(clone.metadata.cloneDiffSize)
                  : '0 B'}
              </dd>
            </div>
            <div>
              <dt>Logical size</dt>
              <dd>
                {instance.state?.dataSize
                  ? formatBytesIEC(instance.state.dataSize)
                  : '—'}
              </dd>
            </div>
            <div>
              <dt>Snapshot</dt>
              <dd className={styles.monoFact}>{clone.snapshot?.id || '—'}</dd>
            </div>
            <div>
              <dt>Data state at</dt>
              <dd>{clone.snapshot?.dataStateAt || '—'}</dd>
            </div>
            <div>
              <dt>Created</dt>
              <dd>{clone.createdAt || '—'}</dd>
            </div>
            {clone.dbVersion && (
              <div>
                <dt>Postgres version</dt>
                <dd>{clone.dbVersion}</dd>
              </div>
            )}
            <div>
              <dt>Creation time</dt>
              <dd>
                {clone.metadata?.cloningTime
                  ? `${round(clone.metadata.cloningTime, 2)} s`
                  : '—'}
              </dd>
            </div>
            <div>
              <dt>Data lag</dt>
              <dd>{formatDataLag(clone.snapshot?.dataStateAt)}</dd>
            </div>
          </dl>
        </section>

        {/* Connection + CLI row */}
        <div className={styles.columns}>
          <Card
            title="Connection"
            description="Hand this clone directly to a coding agent or connect with psql, SSH, or JDBC."
            actions={
              <Segmented<ConnectTab>
                label="Connection method"
                value={connectTab}
                onChange={setConnectTab}
                options={[
                  { value: 'agent', label: 'Agent' },
                  { value: 'psql', label: 'psql' },
                  { value: 'ssh', label: 'SSH tunnel' },
                  { value: 'jdbc', label: 'JDBC' },
                ]}
              />
            }
          >
            {connectTab === 'agent' && (
              <div className={styles.tabBody} data-testid="v5-connect-agent">
                <CodeBlock
                  title="Prompt for Claude Code / Cursor / Codex / Antigravity"
                  code={agentPrompt}
                />
                <CodeBlock
                  title="Savepoint rewind via npx pgai"
                  code={rewindCmd}
                />
              </div>
            )}

            {connectTab === 'psql' && (
              <div className={styles.tabBody} data-testid="v5-connect-psql">
                {dsn ? (
                  <>
                    <div className={styles.dsnRow}>
                      <code className={studioStyles.monoWrap} style={{ flex: 1 }}>
                        {dsn}
                      </code>
                      <span className={studioStyles.copyGroup}>
                        <CopyButton text={dsn} label="Copy DSN" />
                      </span>
                    </div>
                    {psqlCmd && <CodeBlock title="psql" code={psqlCmd} />}
                  </>
                ) : (
                  <div className={studioStyles.notice}>
                    Connection details are not available yet for this clone.
                  </div>
                )}
                <p className={styles.helper}>
                  The password was set at clone creation and is not stored. Use PGPASSWORD or enter it when prompted.
                </p>
              </div>
            )}

            {connectTab === 'ssh' && (
              <div className={styles.tabBody} data-testid="v5-connect-ssh">
                {sshCommands ? (
                  <>
                    <CodeBlock
                      title="1. Open forward-only SSH tunnel"
                      code={sshCommands.tunnel}
                    />
                    <CodeBlock
                      title="2. Connect locally with psql"
                      code={sshCommands.psql}
                    />
                  </>
                ) : (
                  <div className={studioStyles.notice}>
                    SSH tunnel details require a clone port, database user, and host.
                  </div>
                )}
              </div>
            )}

            {connectTab === 'jdbc' && (
              <div className={styles.tabBody} data-testid="v5-connect-jdbc">
                {jdbcStr ? (
                  <CodeBlock title="JDBC connection string" code={jdbcStr} />
                ) : (
                  <div className={studioStyles.notice}>
                    JDBC connection details are not available yet for this clone.
                  </div>
                )}
                <p className={styles.helper}>
                  The password was set at clone creation and is not stored. Provide it in your JDBC client configuration.
                </p>
              </div>
            )}
          </Card>

          <Card
            title="CLI commands"
            description="Manage this clone from your terminal with npx pgai."
          >
            <div className={styles.cliSelectRow}>
              <label className={styles.protectionLabel} htmlFor="v5-clone-cli-op">
                Operation
              </label>
              <select
                id="v5-clone-cli-op"
                aria-label="CLI operation"
                className={cn(studioStyles.select, styles.cliSelect)}
                value={cliOp}
                onChange={(e) => setCliOp(e.target.value as CliOp)}
              >
                {availableCliOps.map((op) => (
                  <option key={op} value={op}>
                    {cliCommands[op].label}
                  </option>
                ))}
              </select>
            </div>
            <CodeBlock
              title={activeCli.label}
              code={activeCli.command}
              testId="v5-clone-cli-snippet"
            />
          </Card>
        </div>

        {/* Savepoints & Rewind timeline + PG18 Subclones */}
        {v5 && (
          <StudioProvider
            transport={v5.transport}
            apiUrl={v5.apiUrl}
            embedded={Boolean(isPlatform)}
            org={effectiveOrg}
            project={effectiveProject}
            initialCloneId={clone.id}
          >
            <ClonesV5Section
              cloneId={clone.id}
              theme={theme}
              className={styles.v5Stack}
            />
          </StudioProvider>
        )}
      </div>
    </V5Surface>
  )
}
