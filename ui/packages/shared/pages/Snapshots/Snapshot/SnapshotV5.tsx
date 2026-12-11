import React, { useMemo } from 'react'
import cn from 'classnames'

import type { SnapshotDto } from '@postgres.ai/shared/types/api/entities/snapshot'
import type { BranchSnapshotDto } from '@postgres.ai/shared/types/api/entities/branchSnapshot'
import { formatBytesIEC } from '@postgres.ai/shared/utils/units'
import { formatDataLag } from '@postgres.ai/shared/utils/date'
import {
  v5SnapshotDestroyCommand,
  v5SnapshotListCommand,
} from '@postgres.ai/shared/v5/lib/cli'

import type { InstanceV5Config } from '../../Instance/context'
import { V5Surface } from '../../Instance/V5Panels'
import { btn, Card, CodeBlock, CopyButton, ErrorNotice, Pill } from '../../Studio/components'
import studioStyles from '../../Studio/styles.module.scss'
import styles from './v5.module.scss'

export type SnapshotV5Props = {
  snapshotId: string
  snapshot: SnapshotDto | null
  branchSnapshot: BranchSnapshotDto | null
  isPlatform?: boolean
  org?: string
  project?: string
  v5?: InstanceV5Config
  isUpdatingSnapshot: boolean
  updateSnapshotError: string | null
  protectionItems: Array<{ value: string; children: string }>
  currentProtectionValue: string
  onProtectionChange: (value: string) => void
  onCreateClone: () => void
  onCreateBranch?: () => void
  onDelete: () => void
  onOpenBranch: (branchName: string) => void
  onOpenClone: (cloneId: string) => void
}

export const SnapshotV5 = ({
  snapshotId,
  snapshot,
  branchSnapshot,
  isPlatform,
  org,
  project,
  v5,
  isUpdatingSnapshot,
  updateSnapshotError,
  protectionItems,
  currentProtectionValue,
  onProtectionChange,
  onCreateClone,
  onCreateBranch,
  onDelete,
  onOpenBranch,
  onOpenClone,
}: SnapshotV5Props) => {
  const theme = v5?.theme ?? 'light'
  const effectiveOrg = org || v5?.org
  const effectiveProject = project || v5?.project

  const cliTarget = useMemo(
    () => ({
      embedded: Boolean(isPlatform),
      org: effectiveOrg,
      project: effectiveProject,
      apiUrl: v5?.apiUrl,
    }),
    [isPlatform, effectiveOrg, effectiveProject, v5?.apiUrl],
  )

  const displaySnapshotId = snapshot?.id || snapshotId

  const destroyCmd = useMemo(
    () => v5SnapshotDestroyCommand(displaySnapshotId, cliTarget),
    [displaySnapshotId, cliTarget],
  )
  const listCmd = useMemo(
    () => v5SnapshotListCommand(snapshot?.branch, cliTarget),
    [snapshot?.branch, cliTarget],
  )

  const relatedBranches = branchSnapshot?.branch ?? []
  const clones = snapshot?.clones ?? []

  return (
    <V5Surface theme={theme} testId="v5-snapshot-page">
      <div className={styles.page}>
        {/* Rounded summary card */}
        <section className={studioStyles.card} aria-label="Snapshot summary">
          <div className={styles.summaryHeader}>
            <div className={styles.identity}>
              <span className={styles.snapshotId}>{displaySnapshotId}</span>
              <CopyButton
                text={displaySnapshotId}
                label="Copy ID"
                className={btn(undefined, 'small')}
              />
              {snapshot?.branch && (
                <Pill tone="info" plain>
                  {snapshot.branch}
                </Pill>
              )}
              {snapshot?.pool && (
                <Pill tone="neutral" plain>
                  {snapshot.pool}
                </Pill>
              )}
              {snapshot?.protected && (
                <Pill tone="info" plain>
                  Protected
                </Pill>
              )}
            </div>

            <div className={styles.toolbar}>
              <button
                type="button"
                className={btn('primary')}
                onClick={onCreateClone}
              >
                Create clone
              </button>

              {onCreateBranch && (
                <button
                  type="button"
                  className={btn()}
                  onClick={onCreateBranch}
                >
                  Create branch
                </button>
              )}

              <label className={styles.protectionControl}>
                <span className={styles.protectionLabel}>Protection</span>
                <select
                  aria-label="Deletion protection"
                  className={studioStyles.select}
                  value={currentProtectionValue}
                  onChange={(e) => onProtectionChange(e.target.value)}
                  disabled={isUpdatingSnapshot}
                >
                  {protectionItems.map((opt) => (
                    <option key={opt.value} value={opt.value}>
                      {opt.children}
                    </option>
                  ))}
                </select>
              </label>

              <div className={styles.toolbarEnd}>
                <button
                  type="button"
                  className={btn('danger')}
                  onClick={onDelete}
                >
                  Delete
                </button>
              </div>
            </div>
          </div>

          {branchSnapshot?.message && (
            <div className={cn(studioStyles.notice, styles.messageNotice)}>
              {branchSnapshot.message}
            </div>
          )}

          <ErrorNotice error={updateSnapshotError} />

          <dl className={styles.facts}>
            <div>
              <dt>Data state at</dt>
              <dd>{snapshot?.dataStateAt || '—'}</dd>
            </div>
            <div>
              <dt>Data lag</dt>
              <dd>{formatDataLag(snapshot?.dataStateAt)}</dd>
            </div>
            <div>
              <dt>Created</dt>
              <dd>{snapshot?.createdAt || '—'}</dd>
            </div>
            <div>
              <dt>Logical size</dt>
              <dd>
                {snapshot?.logicalSize
                  ? formatBytesIEC(snapshot.logicalSize)
                  : '—'}
              </dd>
            </div>
            <div>
              <dt>Physical diff size</dt>
              <dd>
                {snapshot?.physicalSize
                  ? formatBytesIEC(snapshot.physicalSize)
                  : '—'}
              </dd>
            </div>
            <div>
              <dt>Clones</dt>
              <dd>{snapshot?.numClones ?? clones.length}</dd>
            </div>
            <div>
              <dt>Pool</dt>
              <dd className={styles.monoFact}>{snapshot?.pool || '—'}</dd>
            </div>
          </dl>
        </section>

        {/* Two-column body: Related branches & clones + CLI card */}
        <div className={styles.columns}>
          <div className={styles.leftStack}>
            <Card
              title="Related branches"
              description="Branches pointing at this snapshot."
              actions={<Pill tone="neutral" plain>{relatedBranches.length}</Pill>}
            >
              {relatedBranches.length === 0 ? (
                <div className={studioStyles.notice}>
                  No branches currently point to this snapshot.
                </div>
              ) : (
                <ul className={styles.refList}>
                  {relatedBranches.map((branchName) => (
                    <li key={branchName} className={styles.refItem}>
                      <button
                        type="button"
                        className={styles.refLink}
                        onClick={() => onOpenBranch(branchName)}
                      >
                        {branchName}
                      </button>
                      <div className={styles.refActions}>
                        <button
                          type="button"
                          className={btn(undefined, 'small')}
                          onClick={() => onOpenBranch(branchName)}
                        >
                          Open
                        </button>
                        <CopyButton
                          text={branchName}
                          label="Copy"
                          className={btn(undefined, 'small')}
                        />
                      </div>
                    </li>
                  ))}
                </ul>
              )}
            </Card>

            <Card
              title="Clones"
              description="Clones currently provisioned from this snapshot."
              actions={<Pill tone="neutral" plain>{clones.length}</Pill>}
            >
              {clones.length === 0 ? (
                <div className={studioStyles.notice}>
                  No clones are using this snapshot.
                </div>
              ) : (
                <ul className={styles.refList}>
                  {clones.map((cloneId) => (
                    <li key={cloneId} className={styles.refItem}>
                      <button
                        type="button"
                        className={styles.refLink}
                        onClick={() => onOpenClone(cloneId)}
                      >
                        {cloneId}
                      </button>
                      <div className={styles.refActions}>
                        <button
                          type="button"
                          className={btn(undefined, 'small')}
                          onClick={() => onOpenClone(cloneId)}
                        >
                          Open
                        </button>
                        <CopyButton
                          text={cloneId}
                          label="Copy"
                          className={btn(undefined, 'small')}
                        />
                      </div>
                    </li>
                  ))}
                </ul>
              )}
            </Card>
          </div>

          <Card
            title="CLI"
            description="Manage this snapshot from your terminal."
          >
            <CodeBlock
              title="Destroy snapshot"
              code={destroyCmd}
              testId="v5-snapshot-destroy-cli"
            />
            <CodeBlock
              title="List snapshots"
              code={listCmd}
              testId="v5-snapshot-list-cli"
            />
          </Card>
        </div>
      </div>
    </V5Surface>
  )
}
