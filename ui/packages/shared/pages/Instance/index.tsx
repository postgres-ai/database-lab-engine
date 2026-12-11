/*--------------------------------------------------------------------------
 * Copyright (c) 2019-2021, Postgres.ai, Nikolay Samokhvalov nik@postgres.ai
 * All Rights Reserved. Proprietary and confidential.
 * Unauthorized copying of this file, via any medium is strictly prohibited
 *--------------------------------------------------------------------------
 */

import React, { useEffect } from 'react'
import { isInstanceReachable } from '@postgres.ai/shared/types/api/entities/instance'
import { makeStyles } from '@material-ui/core'
import { observer } from 'mobx-react-lite'

import { Button } from '@postgres.ai/shared/components/Button2'
import { StubSpinner } from '@postgres.ai/shared/components/StubSpinner'
import { SectionTitle } from '@postgres.ai/shared/components/SectionTitle'
import { ErrorStub } from '@postgres.ai/shared/components/ErrorStub'

import { TABS_INDEX, InstanceTabs } from './Tabs'
import { Logs } from '../Logs'
import { Clones } from './Clones'
import { Info } from './Info'
import { Snapshots } from './Snapshots'
import { Branches } from '../Branches'
import { Configuration } from './Configuration'
import { SnapshotsModal } from './SnapshotsModal'
import { ClonesModal } from './Clones/ClonesModal'
import { InactiveInstance } from './InactiveInstance'
import { Host, HostProvider, StoresProvider } from './context'
import { StudioProvider } from '../Studio/context'
import {
  CdcMaskingPanel,
  OverviewConnectCard,
  SnapshotsTerminologyNote,
  SqlPlansPanel,
  SyncGovernancePanel,
} from './V5Panels'

import Typography from '@material-ui/core/Typography'
import Box from '@mui/material/Box'

import { useCreatedStores } from './useCreatedStores'
import { consumeInstanceClonesDirty } from './clonesRefreshSignal'
import { isV5EngineVersion } from '@postgres.ai/shared/v5/version'

import './styles.scss'

type Props = Host & { hideBranchingFeatures?: boolean }

const useStyles = makeStyles(
  (theme) => ({
    title: {
      marginTop: '8px',
    },
    reloadButton: {
      flex: '0 0 auto',
      alignSelf: 'flex-start',
    },
    errorStub: {
      marginTop: '16px',
    },
    content: {
      display: 'flex',
      marginTop: '16px',
      position: 'relative',
      flex: '0 0 auto',

      [theme.breakpoints.down('sm')]: {
        flexDirection: 'column',
      },
    },
  }),
  { index: 1 },
)

const resolveAllowedTab = (tab: number, hasV5: boolean, canSeeAdmin: boolean): number => {
  if (tab === TABS_INDEX.SQL_PLANS) {
    return hasV5 ? tab : TABS_INDEX.OVERVIEW
  }
  if (tab === TABS_INDEX.CDC_MASKING || tab === TABS_INDEX.SYNC_GOVERNANCE) {
    return hasV5 && canSeeAdmin ? tab : TABS_INDEX.OVERVIEW
  }
  return tab
}

export const Instance = observer((props: Props) => {
  const classes = useStyles()

  const { instanceId, api, isPlatform, v5 } = props
  const hasV5 = Boolean(v5)
  const canSeeAdmin = !isPlatform || Boolean(props.isAdmin)
  const v5Theme = v5?.theme ?? 'light'

  const [activeTab, setActiveTab] = React.useState(() =>
    resolveAllowedTab(props.renderCurrentTab ?? TABS_INDEX.OVERVIEW, hasV5, canSeeAdmin),
  )
  const [hasBeenRedirected, setHasBeenRedirected] = React.useState(false)

  const effectiveTab = resolveAllowedTab(activeTab, hasV5, canSeeAdmin)

  useEffect(() => {
    if (props.renderCurrentTab !== undefined) {
      setActiveTab(resolveAllowedTab(props.renderCurrentTab, hasV5, canSeeAdmin))
    }
  }, [props.renderCurrentTab, hasV5, canSeeAdmin])

  const stores = useCreatedStores(props)
  const {
    instance,
    instanceError,
    instanceRetrieval,
    isLoadingInstance,
    isLoadingInstanceRetrieval,
    load,
  } = stores.main

  const switchTab = (_: React.ChangeEvent<object> | null, tabID: number) => {
    const contentElement = document.getElementById('content-container')
    setActiveTab(resolveAllowedTab(tabID, hasV5, canSeeAdmin))

    if (tabID === TABS_INDEX.OVERVIEW) {
      const needsRefresh = consumeInstanceClonesDirty(props.instanceId)
      load(props.instanceId, isPlatform, { refresh: needsRefresh })
    } else if (tabID === TABS_INDEX.CLONES) {
      const needsRefresh = consumeInstanceClonesDirty(props.instanceId)
      if (needsRefresh || stores.main.instance) {
        stores.main.reloadClones()
      } else {
        load(props.instanceId, isPlatform, { refresh: true })
      }
    }

    contentElement?.scrollTo(0, 0)
  }

  const isInstanceIntegrated =
    instanceRetrieval ||
    (!isLoadingInstance &&
      !isLoadingInstanceRetrieval &&
      instance &&
      isInstanceReachable(instance) &&
      !instanceError)

  useEffect(() => {
    const needsRefresh = consumeInstanceClonesDirty(instanceId)
    load(instanceId, isPlatform, { refresh: needsRefresh })
  }, [instanceId])

  useEffect(() => {
    if (effectiveTab !== TABS_INDEX.CLONES && effectiveTab !== TABS_INDEX.OVERVIEW) {
      return
    }
    if (consumeInstanceClonesDirty(instanceId)) {
      if (stores.main.instance) {
        stores.main.reloadClones()
      } else {
        load(instanceId, isPlatform, { refresh: true })
      }
    }
  }, [effectiveTab, instanceId])

  useEffect(() => {
    const onFocus = () => {
      if (consumeInstanceClonesDirty(instanceId)) {
        if (stores.main.instance) {
          stores.main.reloadClones()
        } else {
          load(instanceId, isPlatform, { refresh: true })
        }
      }
    }
    window.addEventListener('focus', onFocus)
    return () => window.removeEventListener('focus', onFocus)
  }, [instanceId, isPlatform])

  useEffect(() => {
    if (props.setProjectAlias)
      props.setProjectAlias(instance?.projectAlias || '')
  }, [instance])

  useEffect(() => {
    if (
      instance &&
      instance.state?.retrieving?.status === 'pending' &&
      !hasBeenRedirected
    ) {
      setActiveTab(TABS_INDEX.CONFIGURATION)
      setHasBeenRedirected(true)
    }
  }, [instance, hasBeenRedirected])

  const integratedContent = (
    <>
      <TabPanel value={effectiveTab} index={TABS_INDEX.OVERVIEW}>
        {!instanceError && (
          <>
            <div className={classes.content}>
              {instance && instance.state?.retrieving?.status ? (
                <>
                  <Clones />
                  <Info hideBranchingFeatures={props.hideBranchingFeatures} />
                </>
              ) : (
                <StubSpinner />
              )}
            </div>
            {hasV5 && instance && instance.state?.retrieving?.status && (
              <OverviewConnectCard theme={v5Theme} />
            )}
          </>
        )}

        <ClonesModal />

        <SnapshotsModal />
      </TabPanel>

      <TabPanel value={effectiveTab} index={TABS_INDEX.CLONES}>
        {effectiveTab === TABS_INDEX.CLONES && (
          <div className={classes.content}>
            {!instanceError &&
              (instance ? <Clones onlyRenderList /> : <StubSpinner />)}
          </div>
        )}
      </TabPanel>
      <TabPanel value={effectiveTab} index={TABS_INDEX.LOGS}>
        {effectiveTab === TABS_INDEX.LOGS && (
          <Logs api={api} instanceId={props.instanceId} />
        )}
      </TabPanel>
      <TabPanel value={effectiveTab} index={TABS_INDEX.CONFIGURATION}>
        {effectiveTab === TABS_INDEX.CONFIGURATION && (
          <Configuration
            instanceId={instanceId}
            switchActiveTab={switchTab}
            reload={() => load(props.instanceId)}
            disableConfigModification={
              instance?.state?.engine.disableConfigModification
            }
          />
        )}
      </TabPanel>
      <TabPanel value={effectiveTab} index={TABS_INDEX.SNAPSHOTS}>
        {effectiveTab === TABS_INDEX.SNAPSHOTS && (
          <>
            {hasV5 && <SnapshotsTerminologyNote theme={v5Theme} />}
            <Snapshots instanceId={instanceId} />
          </>
        )}
      </TabPanel>
      <TabPanel value={effectiveTab} index={TABS_INDEX.BRANCHES}>
        {effectiveTab === TABS_INDEX.BRANCHES && (
          <Branches instanceId={instanceId} />
        )}
      </TabPanel>
      {hasV5 && (
        <TabPanel value={effectiveTab} index={TABS_INDEX.SQL_PLANS}>
          {effectiveTab === TABS_INDEX.SQL_PLANS && (
            <SqlPlansPanel theme={v5Theme} />
          )}
        </TabPanel>
      )}
      {hasV5 && canSeeAdmin && (
        <TabPanel value={effectiveTab} index={TABS_INDEX.CDC_MASKING}>
          {effectiveTab === TABS_INDEX.CDC_MASKING && (
            <CdcMaskingPanel theme={v5Theme} />
          )}
        </TabPanel>
      )}
      {hasV5 && canSeeAdmin && (
        <TabPanel value={effectiveTab} index={TABS_INDEX.SYNC_GOVERNANCE}>
          {effectiveTab === TABS_INDEX.SYNC_GOVERNANCE && (
            <SyncGovernancePanel theme={v5Theme} />
          )}
        </TabPanel>
      )}
    </>
  )

  return (
    <HostProvider value={props}>
      <StoresProvider value={stores}>
        {props.elements.breadcrumbs}
        <SectionTitle
          text={props.title}
          level={1}
          tag="h1"
          className={classes.title}
          rightContent={
            <Button
              onClick={() => load(props.instanceId, isPlatform)}
              isDisabled={!instance && !instanceError}
              className={classes.reloadButton}
            >
              Reload info
            </Button>
          }
        >
          {isInstanceIntegrated && (
            <InstanceTabs
              instanceId={props.instanceId}
              tab={effectiveTab}
              onTabChange={(tabID) => setActiveTab(resolveAllowedTab(tabID, hasV5, canSeeAdmin))}
              isPlatform={isPlatform!}
              hasLogs={api.initWS !== undefined}
              hideInstanceTabs={props.hideBranchingFeatures}
              hasV5={Boolean(props.hasV5 ?? props.v5 ?? isV5EngineVersion(instance?.state?.engine?.version))}
              canSeeAdmin={canSeeAdmin}
            />
          )}
        </SectionTitle>

        {instanceError && (
          <ErrorStub {...instanceError} className={classes.errorStub} />
        )}

        {isInstanceIntegrated ? (
          v5 ? (
            <StudioProvider
              transport={v5.transport}
              apiUrl={v5.apiUrl}
              embedded={Boolean(isPlatform)}
              project={v5.project}
            >
              {integratedContent}
            </StudioProvider>
          ) : (
            integratedContent
          )
        ) : !isLoadingInstance && !isLoadingInstanceRetrieval && !instanceError ? (
          <TabPanel value={effectiveTab} index={effectiveTab}>
            <InactiveInstance
              instance={instance}
              org={
                (
                  props.elements.breadcrumbs as React.ReactElement<{
                    org?: string
                  }>
                )?.props.org ?? ''
              }
            />
          </TabPanel>
        ) : (
          !instanceError && (
            <TabPanel value={effectiveTab} index={effectiveTab}>
              <div className={classes.content}>
                <StubSpinner />
              </div>
            </TabPanel>
          )
        )}
      </StoresProvider>
    </HostProvider>
  )
})

function TabPanel(props: {
  children?: React.ReactNode
  index: number
  value: number
}) {
  const { children, value, index, ...other } = props

  return (
    <Typography
      component="div"
      role="tabpanel"
      hidden={value !== index}
      id={`scrollable-auto-tabpanel-${index}`}
      aria-labelledby={`scrollable-auto-tab-${index}`}
      {...other}
    >
      <Box p={3} sx={{ height: '100%' }}>
        {children}
      </Box>
    </Typography>
  )
}
