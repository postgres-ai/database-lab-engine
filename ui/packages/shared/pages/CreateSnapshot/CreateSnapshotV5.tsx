import React, { useMemo } from 'react'
import cn from 'classnames'

import type { Clone } from '@postgres.ai/shared/types/api/entities/clone'
import {
  v5SnapshotCreateCommand,
  v5SnapshotListCommand,
} from '@postgres.ai/shared/v5/lib/cli'

import type { InstanceV5Config } from '../Instance/context'
import { V5Surface } from '../Instance/V5Panels'
import { btn, Card, CodeBlock, ErrorNotice } from '../Studio/components'
import studioStyles from '../Studio/styles.module.scss'
import type { FormValues } from './useForm'
import styles from './v5.module.scss'

export type CreateSnapshotV5Props = {
  isPlatform?: boolean
  org?: string
  project?: string
  v5?: InstanceV5Config
  clonesList: Clone[]
  values: FormValues
  errors: Partial<Record<keyof FormValues, string>>
  isSubmitting: boolean
  isCreatingSnapshot: boolean
  snapshotError: string | null
  onChangeField: <K extends keyof FormValues>(
    field: K,
    value: FormValues[K],
  ) => void
  onSubmit: () => void
}

export const CreateSnapshotV5 = ({
  isPlatform,
  org,
  project,
  v5,
  clonesList,
  values,
  errors,
  isSubmitting,
  isCreatingSnapshot,
  snapshotError,
  onChangeField,
  onSubmit,
}: CreateSnapshotV5Props) => {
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
    () => v5SnapshotCreateCommand(values.cloneID, cliTarget, values.message),
    [values.cloneID, values.message, cliTarget],
  )

  const listCmd = useMemo(
    () => v5SnapshotListCommand(undefined, cliTarget),
    [cliTarget],
  )

  const selectedClone = clonesList.find((c) => c.id === values.cloneID)
  const isBusy = isSubmitting || isCreatingSnapshot

  return (
    <V5Surface theme={theme} testId="v5-create-snapshot-page">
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
            <div className={styles.section}>
              <h2 className={styles.sectionTitle}>Snapshot source</h2>

              <div className={styles.field}>
                <label className={styles.fieldLabel} htmlFor="snapshot-clone">
                  Clone ID *
                </label>
                <select
                  id="snapshot-clone"
                  className={cn(studioStyles.select, styles.control)}
                  value={values.cloneID}
                  onChange={(e) => onChangeField('cloneID', e.target.value)}
                  disabled={clonesList.length === 0 || isBusy}
                  aria-invalid={Boolean(errors.cloneID)}
                >
                  <option value="">
                    {clonesList.length === 0
                      ? 'No clones available'
                      : 'Select a clone…'}
                  </option>
                  {clonesList.map((clone, i) => {
                    const parts = [
                      clone.id,
                      i === 0 ? 'latest' : null,
                      clone.snapshot?.dataStateAt || null,
                    ].filter(Boolean)
                    return (
                      <option key={clone.id} value={clone.id}>
                        {parts.join(' · ')}
                      </option>
                    )
                  })}
                </select>
                {selectedClone && (
                  <span className={styles.cloneMeta}>
                    {selectedClone.branch ? `branch ${selectedClone.branch}` : null}
                    {selectedClone.branch && selectedClone.snapshot?.dataStateAt
                      ? ' · '
                      : null}
                    {selectedClone.snapshot?.dataStateAt
                      ? `data state ${selectedClone.snapshot.dataStateAt}`
                      : null}
                  </span>
                )}
                {errors.cloneID ? (
                  <span className={styles.fieldError}>{errors.cloneID}</span>
                ) : (
                  <span className={styles.fieldHelp}>
                    Choose the clone whose current state will be captured into the new snapshot.
                  </span>
                )}
              </div>

              <div className={styles.field}>
                <label className={styles.fieldLabel} htmlFor="snapshot-message">
                  Message *
                </label>
                <input
                  id="snapshot-message"
                  type="text"
                  className={cn(studioStyles.input, styles.control)}
                  placeholder="Describe what changed in this snapshot"
                  value={values.message}
                  onChange={(e) => onChangeField('message', e.target.value)}
                  disabled={isBusy}
                  aria-invalid={Boolean(errors.message)}
                />
                {errors.message ? (
                  <span className={styles.fieldError}>{errors.message}</span>
                ) : (
                  <span className={styles.fieldHelp}>
                    Short label attached to the snapshot in branch history.
                  </span>
                )}
              </div>
            </div>

            <div className={styles.footer}>
              <ErrorNotice error={snapshotError} />
              <div className={styles.footerRow}>
                <div className={styles.metaSummary}>
                  <span>
                    Clones available: <strong>{clonesList.length}</strong>
                  </span>
                  {selectedClone && (
                    <span>
                      Source: <strong>{selectedClone.id}</strong>
                    </span>
                  )}
                </div>
                <button
                  type="submit"
                  className={btn('primary')}
                  disabled={isBusy}
                >
                  {isCreatingSnapshot ? 'Creating…' : 'Create snapshot'}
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
                title="Create snapshot"
                code={createCmd}
                testId="v5-create-snapshot-cli"
              />
              <CodeBlock
                title="List snapshots"
                code={listCmd}
                testId="v5-list-snapshots-cli"
              />
            </Card>
          </aside>
        </div>
      </div>
    </V5Surface>
  )
}
