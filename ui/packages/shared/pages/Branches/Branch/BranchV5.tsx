import React, { useMemo } from 'react'
import cn from 'classnames'

import type { Branch } from '@postgres.ai/shared/types/api/endpoints/getBranches'
import type { SnapshotList } from '@postgres.ai/shared/types/api/endpoints/getSnapshotList'
import { formatDataLag } from '@postgres.ai/shared/utils/date'
import { generateSnapshotPageId } from '@postgres.ai/shared/pages/Instance/Snapshots/utils'
import {
  v5BranchDeleteCommand,
  v5BranchListCommand,
  v5SnapshotListCommand,
} from '@postgres.ai/shared/v5/lib/cli'

import type { InstanceV5Config } from '../../Instance/context'
import { V5Surface } from '../../Instance/V5Panels'
import { btn, Card, CodeBlock, CopyButton, ErrorNotice, Pill } from '../../Studio/components'
import studioStyles from '../../Studio/styles.module.scss'
import styles from './v5.module.scss'

export type BranchV5Props = {
  branchId: string
  branch: Branch | null
  snapshotList: SnapshotList[] | null
  isPlatform?: boolean
  org?: string
  project?: string
  v5?: InstanceV5Config
  isReloading: boolean
  isUpdatingBranch: boolean
  updateBranchError: string | null
  protectionItems: Array<{ value: string; children: string }>
  currentProtectionValue: string
  onProtectionChange: (value: string) => void
  onCreateClone: () => void
  onCreateBranch?: () => void
  onDelete: () => void
  onRefresh: () => void
  onOpenSnapshot: (snapshotPageId: string) => void
}

export const BranchV5 = ({
  branchId,
  branch,
  snapshotList,
  isPlatform,
  org,
  project,
  v5,
  isReloading,
  isUpdatingBranch,
  updateBranchError,
  protectionItems,
  currentProtectionValue,
  onProtectionChange,
  onCreateClone,
  onCreateBranch,
  onDelete,
  onRefresh,
  onOpenSnapshot,
}: BranchV5Props) => {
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

  const snapshotsCmd = useMemo(
    () => v5SnapshotListCommand(branchId, cliTarget),
    [branchId, cliTarget],
  )
  const deleteCmd = useMemo(
    () => v5BranchDeleteCommand(branchId, cliTarget),
    [branchId, cliTarget],
  )
  const listBranchesCmd = useMemo(
    () => v5BranchListCommand(cliTarget),
    [cliTarget],
  )

  const snapshots = snapshotList ?? []
  const headSnapshotId = branch?.snapshotID || snapshots[0]?.id || null
  const headSnapshotPageId = headSnapshotId
    ? generateSnapshotPageId(headSnapshotId)
    : undefined

  return (
    <V5Surface theme={theme} testId="v5-branch-page">
      <div className={styles.page}>
        {/* Rounded summary card */}
        <section className={studioStyles.card} aria-label="Branch summary">
          <div className={styles.summaryHeader}>
            <div className={styles.identity}>
              <span className={styles.branchName}>{branch?.name || branchId}</span>
              {branch?.parent && (
                <Pill tone="neutral" plain>
                  from {branch.parent}
                </Pill>
              )}
              {branch?.protected && (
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
                disabled={isReloading}
              >
                Create clone
              </button>

              {onCreateBranch && (
                <button
                  type="button"
                  className={btn()}
                  onClick={onCreateBranch}
                  disabled={isReloading}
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
                  disabled={isReloading || isUpdatingBranch}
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
                  className={btn()}
                  onClick={onRefresh}
                  disabled={isReloading}
                >
                  {isReloading ? 'Refreshing…' : 'Refresh'}
                </button>
                <button
                  type="button"
                  className={btn('danger')}
                  onClick={onDelete}
                  disabled={isReloading}
                >
                  Delete
                </button>
              </div>
            </div>
          </div>

          <ErrorNotice error={updateBranchError} />

          <dl className={styles.facts}>
            <div>
              <dt>Head snapshot</dt>
              <dd className={styles.monoFact}>
                {headSnapshotId ? (
                  <div className={styles.headSnapshotRow}>
                    {headSnapshotPageId ? (
                      <button
                        type="button"
                        className={styles.snapshotLink}
                        onClick={() => onOpenSnapshot(headSnapshotPageId)}
                      >
                        {headSnapshotId}
                      </button>
                    ) : (
                      <span>{headSnapshotId}</span>
                    )}
                    <CopyButton
                      text={headSnapshotId}
                      label="Copy"
                      className={btn(undefined, 'small')}
                    />
                  </div>
                ) : (
                  '—'
                )}
              </dd>
            </div>
            <div>
              <dt>Parent branch</dt>
              <dd>{branch?.parent || '—'}</dd>
            </div>
            <div>
              <dt>Data state at</dt>
              <dd>{branch?.dataStateAt || '—'}</dd>
            </div>
            <div>
              <dt>Data lag</dt>
              <dd>{formatDataLag(branch?.dataStateAt)}</dd>
            </div>
            <div>
              <dt>Snapshots</dt>
              <dd>{snapshots.length}</dd>
            </div>
          </dl>
        </section>

        {/* Two-column body: Snapshot history timeline + CLI card */}
        <div className={styles.columns}>
          <Card
            title="Branch snapshot history"
            description="Snapshots on this branch, newest first."
            actions={<Pill tone="neutral" plain>{snapshots.length}</Pill>}
          >
            {snapshots.length === 0 ? (
              <div className={studioStyles.notice}>
                No snapshots recorded on this branch yet.
              </div>
            ) : (
              <ol
                className={styles.timeline}
                aria-label="branch snapshot history"
                data-testid="v5-branch-timeline"
              >
                {snapshots.map((snapshot, index) => {
                  const isHead =
                    (headSnapshotId && snapshot.id === headSnapshotId) ||
                    (!headSnapshotId && index === 0)
                  const snapshotPageId = generateSnapshotPageId(snapshot.id)
                  const branches = snapshot.branch ?? []
                  return (
                    <li
                      key={snapshot.id || index}
                      className={cn(styles.item, isHead && styles.head)}
                    >
                      <span className={styles.dot} aria-hidden />
                      <div className={styles.body}>
                        <div className={styles.itemTitleRow}>
                          {snapshotPageId ? (
                            <button
                              type="button"
                              className={styles.snapshotLink}
                              onClick={() => onOpenSnapshot(snapshotPageId)}
                            >
                              {snapshot.id || '—'}
                            </button>
                          ) : (
                            <strong className={styles.monoFact}>
                              {snapshot.id || '—'}
                            </strong>
                          )}
                          {isHead && <Pill tone="info">head</Pill>}
                          {branches.map((b) => (
                            <Pill key={b} tone="neutral" plain>
                              {b}
                            </Pill>
                          ))}
                        </div>
                        {snapshot.message && (
                          <span className={styles.itemMessage}>
                            {snapshot.message}
                          </span>
                        )}
                        <span className={styles.itemMeta}>
                          {snapshot.dataStateAt || '—'}
                        </span>
                      </div>
                      <div className={styles.itemActions}>
                        {snapshotPageId && (
                          <button
                            type="button"
                            className={btn(undefined, 'small')}
                            onClick={() => onOpenSnapshot(snapshotPageId)}
                          >
                            Open
                          </button>
                        )}
                        {snapshot.id && (
                          <CopyButton
                            text={snapshot.id}
                            label="Copy"
                            className={btn(undefined, 'small')}
                          />
                        )}
                      </div>
                    </li>
                  )
                })}
              </ol>
            )}
          </Card>

          <Card
            title="CLI"
            description="Manage this branch from your terminal."
          >
            <CodeBlock
              title="List branch snapshots"
              code={snapshotsCmd}
              testId="v5-branch-snapshots-cli"
            />
            <CodeBlock
              title="Delete branch"
              code={deleteCmd}
              testId="v5-branch-delete-cli"
            />
            <CodeBlock
              title="List all branches"
              code={listBranchesCmd}
              testId="v5-branch-list-cli"
            />
          </Card>
        </div>
      </div>
    </V5Surface>
  )
}
