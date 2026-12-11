/*--------------------------------------------------------------------------
 * Copyright (c) 2019-2021, Postgres.ai, Nikolay Samokhvalov nik@postgres.ai
 * All Rights Reserved. Proprietary and confidential.
 * Unauthorized copying of this file, via any medium is strictly prohibited
 *--------------------------------------------------------------------------
 */

import cn from 'classnames'
import { useHistory } from 'react-router'
import { observer } from 'mobx-react-lite'
import React, { useEffect, useState } from 'react'
import { TextField, makeStyles } from '@material-ui/core'

import { Button } from '@postgres.ai/shared/components/Button'
import { ResponseMessage } from '@postgres.ai/shared/pages/Instance/Configuration/ResponseMessage'
import { Select } from '@postgres.ai/shared/components/Select'
import { CreateBranchFormValues } from '@postgres.ai/shared/types/api/endpoints/createBranch'
import { SectionTitle } from '@postgres.ai/shared/components/SectionTitle'
import { ErrorStub } from '@postgres.ai/shared/components/ErrorStub'
import { SyntaxHighlight } from '@postgres.ai/shared/components/SyntaxHighlight'
import { StubSpinner } from '@postgres.ai/shared/components/StubSpinnerFlex'
import { Spinner } from '@postgres.ai/shared/components/Spinner'

import { useForm } from './useForm'
import { MainStoreApi } from './stores/Main'
import { useCreatedStores } from './useCreatedStores'
import { getCliBranchListCommand, getCliCreateBranchCommand } from './utils'
import { Snapshot } from '@postgres.ai/shared/types/api/entities/snapshot'
import { InstanceTabs, TABS_INDEX } from "../Instance/Tabs";
import type { InstanceV5Config } from '../Instance/context'
import { CreateBranchV5 } from './CreateBranchV5'

interface CreateBranchProps {
  instanceId: string
  api: MainStoreApi
  routes: {
    branch: (branchName: string) => string
  }
  elements: {
    breadcrumbs: React.ReactNode
  }
  isPlatform?: boolean
  hideBranchingFeatures?: boolean
  hasV5?: boolean
  v5?: InstanceV5Config
  isAdmin?: boolean
  org?: string
  project?: string
}

const useStyles = makeStyles(
  {
    wrapper: {
      display: 'flex',
      gap: '60px',
      maxWidth: '1200px',
      fontSize: '14px',
      marginTop: '20px',

      '@media (max-width: 1300px)': {
        flexDirection: 'column',
        gap: '20px',
      },
    },
    container: {
      maxWidth: '100%',
      flex: '1 1 0',
      minWidth: 0,

      '&  p,span': {
        fontSize: 14,
      },
    },
    snippetContainer: {
      flex: '1 1 0',
      minWidth: 0,
      boxShadow: 'rgba(0, 0, 0, 0.1) 0px 4px 12px',
      padding: '10px 20px 10px 20px',
      height: 'max-content',
      borderRadius: '4px',
    },
    marginBottom: {
      marginBottom: '8px',
    },
    marginBottom2x: {
      marginBottom: '16px',
    },
    marginTop: {
      marginTop: '8px',
    },
    title: {
      marginTop: '8px',
      lineHeight: '26px'
    },
    form: {
      marginTop: '16px',
    },
    spinner: {
      marginLeft: '8px',
      color: '#fff',
    },
    snapshotOverflow: {
      width: '100%',
      wordWrap: 'break-word',
      whiteSpace: 'initial',
    },
  },
  { index: 1 },
)

export const CreateBranchPage = observer(
  ({ instanceId, api, elements, routes, isPlatform, hideBranchingFeatures, hasV5: hasV5Prop, v5, isAdmin, org, project }: CreateBranchProps) => {
    const stores = useCreatedStores(api)
    const classes = useStyles()
    const history = useHistory()
    const [branchSnapshots, setBranchSnapshots] = useState<Snapshot[]>([])
    const [selectedBranchKey, setSelectedBranchKey] = useState<string>('main|')
    const hasV5 = Boolean(hasV5Prop ?? v5)

    const {
      load,
      branchesList,
      getBranchesError,
      createBranch,
      createBranchError,
      isBranchesLoading,
      isCreatingBranch,
      getSnapshots,
      snapshotsError,
    } = stores.main

    const handleSubmit = async (values: CreateBranchFormValues) => {
      await createBranch({
        ...values,
        instanceId,
      }).then((branch) => {
        if (branch && branch?.name) {
          history.push(routes.branch(branch.name))
        }
      })
    }

    const fetchSnapshots = async (branchName: string, dataset?: string, initialSnapshotId?: string) => {
      await getSnapshots(instanceId, branchName, dataset).then((response) => {
        if (response) {
          setBranchSnapshots(response)
          const matched = initialSnapshotId
            ? response.find((s) => s.id === initialSnapshotId)
            : undefined
          formik.setFieldValue('snapshotID', matched?.id ?? response[0]?.id)
        }
      })
    }

    const handleParentBranchSelect = async (compositeKey: string) => {
      const [branchName, dataset] = compositeKey.split('|')

      setSelectedBranchKey(compositeKey)
      formik.setFieldValue('baseBranch', branchName)
      await fetchSnapshots(branchName, dataset)
    }

    const handleParentBranchChange = async (
      e: React.ChangeEvent<HTMLInputElement>,
    ) => {
      await handleParentBranchSelect(e.target.value)
    }

    const [{ formik }] = useForm(handleSubmit)

      useEffect(() => {
          load(instanceId);
      }, [instanceId]);

      useEffect(() => {
          if (!branchesList?.length) return;
          const params = new URLSearchParams(history.location.search || '');
          const requestedBranch = params.get('base_branch') || params.get('branch');
          const requestedSnapshot = params.get('snapshot_id') || undefined;
          const targetBranchName = requestedBranch || formik.values.baseBranch;
          const selected = branchesList.find(b => b.name === targetBranchName) || branchesList[0];
          if (!selected) return;
          const compositeKey = `${selected.name}|${selected.baseDataset || ''}`;
          setSelectedBranchKey(compositeKey);
          if (selected.name !== formik.values.baseBranch) {
            formik.setFieldValue('baseBranch', selected.name);
          }
          fetchSnapshots(selected.name, selected.baseDataset, requestedSnapshot);
      }, [branchesList]);

    if (isBranchesLoading) {
      return <StubSpinner />
    }

    const headerRendered = (
      <>
        {elements.breadcrumbs}
        <SectionTitle tag="h1" level={1} text="Create branch" className={classes.title}>
          <InstanceTabs
            tab={TABS_INDEX.BRANCHES}
            isPlatform={isPlatform}
            instanceId={instanceId}
            hasLogs={api.initWS !== undefined}
            hideInstanceTabs={hideBranchingFeatures}
            hasV5={hasV5}
            canSeeAdmin={!isPlatform || Boolean(isAdmin)}
          />
        </SectionTitle>
      </>
    )

    if (hasV5) {
      return (
        <>
          {headerRendered}
          <CreateBranchV5
            isPlatform={isPlatform}
            org={org}
            project={project}
            v5={v5}
            branchesList={branchesList ?? []}
            selectedBranchKey={selectedBranchKey}
            branchSnapshots={branchSnapshots}
            values={formik.values}
            errors={formik.errors}
            isSubmitting={formik.isSubmitting}
            isCreatingBranch={isCreatingBranch}
            loadError={snapshotsError?.message || getBranchesError?.message || null}
            createBranchError={createBranchError || null}
            onSelectParentBranch={handleParentBranchSelect}
            onChangeField={(field, value) => formik.setFieldValue(field, value)}
            onSubmit={formik.submitForm}
          />
        </>
      )
    }

    return (
      <>
        {headerRendered}
        <div className={classes.wrapper}>
          <div className={classes.container}>
            {(snapshotsError || getBranchesError) && (
              <div className={classes.marginTop}>
                <ErrorStub
                  message={snapshotsError?.message || getBranchesError?.message}
                />
              </div>
            )}
            <div className={classes.form}>
              <TextField
                label="Branch name"
                variant="outlined"
                required
                fullWidth
                size="small"
                InputLabelProps={{
                  shrink: true,
                }}
                value={formik.values.branchName}
                error={Boolean(formik.errors.branchName)}
                helperText={formik.errors.branchName}
                className={classes.marginBottom}
                onChange={(e) =>
                  formik.setFieldValue('branchName', e.target.value)
                }
              />
              <p className={cn(classes.marginTop, classes.marginBottom)}>
                Choose an existing branch. The new branch will initially point
                at the same snapshot as the parent branch but going further,
                their evolution paths will be independent - new snapshots can be
                created for both branches.
              </p>
              <Select
                fullWidth
                label="Parent branch"
                value={selectedBranchKey}
                disabled={!branchesList || formik.isSubmitting}
                onChange={handleParentBranchChange}
                error={Boolean(formik.errors.baseBranch)}
                items={
                  branchesList
                    ? branchesList.map((branch) => {
                        const displayName = branch.baseDataset
                          ? `${branch.name} (${branch.baseDataset})`
                          : branch.name
                        const compositeValue = `${branch.name}|${branch.baseDataset || ''}`
                        return {
                          value: compositeValue,
                          children: displayName,
                        }
                      })
                    : []
                }
              />
              <strong>Snapshot ID</strong>
              <p className={cn(classes.marginTop, classes.marginBottom)}>
                Choose an existing snapshot. This snapshot will be memorized as
                a forking point for the new branch; it cannot be deleted while
                the branch exists.
              </p>
              <Select
                fullWidth
                className={classes.marginBottom2x}
                label="Snapshot ID"
                value={formik.values.snapshotID}
                disabled={!branchesList || formik.isSubmitting}
                onChange={(e) =>
                  formik.setFieldValue('snapshotID', e.target.value)
                }
                error={Boolean(formik.errors.baseBranch)}
                items={
                  branchSnapshots
                    ? branchSnapshots.map((snapshot, i) => {
                        const isLatest = i === 0
                        return {
                          value: snapshot.id,
                          children: (
                            <div>
                              <strong className={classes.snapshotOverflow}>
                                {snapshot?.id} {isLatest && <span>Latest</span>}
                              </strong>
                              {snapshot?.dataStateAt && (
                                <p>Data state at: {snapshot?.dataStateAt}</p>
                              )}
                            </div>
                          ),
                        }
                      })
                    : []
                }
              />
              <Button
                variant="primary"
                size="medium"
                className={classes.marginTop}
                onClick={formik.submitForm}
              >
                Create branch
                {isCreatingBranch && (
                  <Spinner size="sm" className={classes.spinner} />
                )}
              </Button>
              {createBranchError && (
                <ResponseMessage type={'error'} message={createBranchError} />
              )}
            </div>
          </div>{' '}
          <div className={classes.snippetContainer}>
            <SectionTitle tag="h1" level={1} text="The same using CLI" />
            <p className={classes.marginTop}>
              Alternatively, you can create a new branch using CLI. Fill the
              form, copy the command below and paste it into your terminal.
            </p>
            <SyntaxHighlight
              content={getCliCreateBranchCommand(
                formik.values.branchName,
                formik.values.baseBranch,
              )}
            />
            <SectionTitle
              className={classes.marginTop}
              tag="h2"
              level={2}
              text={'Get branches using CLI'}
            />
            <p className={classes.marginTop}>
              You can get a list of all branches using CLI. Copy the command
              below and paste it into your terminal.
            </p>
            <SyntaxHighlight content={getCliBranchListCommand()} />
          </div>
        </div>
      </>
    )
  },
)
