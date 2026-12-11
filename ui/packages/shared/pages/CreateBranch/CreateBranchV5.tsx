import React, { useMemo } from 'react'
import cn from 'classnames'

import type { Branch } from '@postgres.ai/shared/types/api/endpoints/getBranches'
import type { CreateBranchFormValues } from '@postgres.ai/shared/types/api/endpoints/createBranch'
import type { Snapshot } from '@postgres.ai/shared/types/api/entities/snapshot'
import {
  v5BranchCreateCommand,
  v5BranchListCommand,
} from '@postgres.ai/shared/v5/lib/cli'

import type { InstanceV5Config } from '../Instance/context'
import { V5Surface } from '../Instance/V5Panels'
import { btn, Card, CodeBlock, ErrorNotice } from '../Studio/components'
import studioStyles from '../Studio/styles.module.scss'
import styles from './v5.module.scss'

export type CreateBranchV5Props = {
  isPlatform?: boolean
  org?: string
  project?: string
  v5?: InstanceV5Config
  branchesList: Branch[]
  selectedBranchKey: string
  branchSnapshots: Snapshot[]
  values: CreateBranchFormValues
  errors: Partial<Record<keyof CreateBranchFormValues, string>>
  isSubmitting: boolean
  isCreatingBranch: boolean
  loadError: string | null
  createBranchError: string | null
  onSelectParentBranch: (compositeKey: string) => void
  onChangeField: <K extends keyof CreateBranchFormValues>(
    field: K,
    value: CreateBranchFormValues[K],
  ) => void
  onSubmit: () => void
}

export const CreateBranchV5 = ({
  isPlatform,
  org,
  project,
  v5,
  branchesList,
  selectedBranchKey,
  branchSnapshots,
  values,
  errors,
  isSubmitting,
  isCreatingBranch,
  loadError,
  createBranchError,
  onSelectParentBranch,
  onChangeField,
  onSubmit,
}: CreateBranchV5Props) => {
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

  const createCmd = useMemo(
    () =>
      v5BranchCreateCommand(
        values.branchName,
        values.baseBranch,
        cliTarget,
        values.snapshotID,
      ),
    [values.branchName, values.baseBranch, values.snapshotID, cliTarget],
  )

  const listCmd = useMemo(() => v5BranchListCommand(cliTarget), [cliTarget])

  const selectedSnapshot =
    branchSnapshots.find((s) => s.id === values.snapshotID) ?? branchSnapshots[0]

  const isBusy = isSubmitting || isCreatingBranch

  return (
    <V5Surface theme={theme} testId="v5-create-branch-page">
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
            {loadError && (
              <div className={styles.section}>
                <ErrorNotice error={loadError} />
              </div>
            )}

            <div className={styles.section}>
              <h2 className={styles.sectionTitle}>Branch details</h2>

              <div className={styles.field}>
                <label className={styles.fieldLabel} htmlFor="branch-name">
                  Branch name *
                </label>
                <input
                  id="branch-name"
                  type="text"
                  className={cn(studioStyles.input, styles.control)}
                  placeholder="e.g. feat_billing_v2"
                  value={values.branchName}
                  onChange={(e) => onChangeField('branchName', e.target.value)}
                  disabled={isBusy}
                  aria-invalid={Boolean(errors.branchName)}
                />
                {errors.branchName ? (
                  <span className={styles.fieldError}>{errors.branchName}</span>
                ) : (
                  <span className={styles.fieldHelp}>
                    Letters, numbers, underscores, and hyphens. Must start with a letter, number, or underscore.
                  </span>
                )}
              </div>
            </div>

            <div className={styles.section}>
              <h2 className={styles.sectionTitle}>Branch source</h2>

              <div className={styles.field}>
                <label className={styles.fieldLabel} htmlFor="parent-branch">
                  Parent branch
                </label>
                <select
                  id="parent-branch"
                  className={cn(studioStyles.select, styles.control)}
                  value={selectedBranchKey}
                  onChange={(e) => onSelectParentBranch(e.target.value)}
                  disabled={branchesList.length === 0 || isBusy}
                  aria-invalid={Boolean(errors.baseBranch)}
                >
                  {branchesList.map((branch) => {
                    const compositeValue = `${branch.name}|${branch.baseDataset || ''}`
                    const displayName = branch.baseDataset
                      ? `${branch.name} (${branch.baseDataset})`
                      : branch.name
                    return (
                      <option key={compositeValue} value={compositeValue}>
                        {displayName}
                      </option>
                    )
                  })}
                </select>
                <span className={styles.fieldHelp}>
                  The new branch initially points to the selected snapshot, then evolves independently from its parent.
                </span>
              </div>

              <div className={styles.field}>
                <label className={styles.fieldLabel} htmlFor="branch-snapshot">
                  Snapshot
                </label>
                <select
                  id="branch-snapshot"
                  className={cn(studioStyles.select, styles.control)}
                  value={values.snapshotID}
                  onChange={(e) => onChangeField('snapshotID', e.target.value)}
                  disabled={branchSnapshots.length === 0 || isBusy}
                  aria-invalid={Boolean(errors.snapshotID)}
                >
                  {branchSnapshots.map((snapshot, i) => {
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
                  Memorized as the fork point for the new branch; it cannot be deleted while the branch exists.
                </span>
              </div>
            </div>

            <div className={styles.footer}>
              <ErrorNotice error={createBranchError} />
              <div className={styles.footerRow}>
                <div className={styles.metaSummary}>
                  <span>
                    Base: <strong>{values.baseBranch || 'main'}</strong>
                  </span>
                  {branchSnapshots.length > 0 && (
                    <span>
                      Snapshots: <strong>{branchSnapshots.length}</strong>
                    </span>
                  )}
                </div>
                <button
                  type="submit"
                  className={btn('primary')}
                  disabled={isBusy}
                >
                  {isCreatingBranch ? 'Creating…' : 'Create branch'}
                </button>
              </div>
            </div>
          </form>

          {/* Right column: Sticky live CLI preview */}
          <aside className={styles.preview} aria-label="CLI preview">
            <Card
              title="CLI"
              description="Run the same operation from your terminal."
            >
              <CodeBlock
                title="Create branch"
                code={createCmd}
                testId="v5-create-branch-cli"
              />
              <CodeBlock
                title="List branches"
                code={listCmd}
                testId="v5-list-branches-cli"
              />
            </Card>
          </aside>
        </div>
      </div>
    </V5Surface>
  )
}
