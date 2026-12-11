/*--------------------------------------------------------------------------
 * Copyright (c) 2019-2021, Postgres.ai, Nikolay Samokhvalov nik@postgres.ai
 * All Rights Reserved. Proprietary and confidential.
 * Unauthorized copying of this file, via any medium is strictly prohibited
 *--------------------------------------------------------------------------
 */

import React from 'react'
import { Link } from 'react-router-dom'
import { Tab as TabComponent, Tabs as TabsComponent } from '@material-ui/core'

import { PostgresSQLIcon } from '@postgres.ai/shared/icons/PostgresSQL'
import { useTabsStyles } from './styles'
import { PlatformTabs } from "./PlatformTabs";
import { useCreatedStores } from "../useCreatedStores";
import { Host } from '../context'


export const TABS_INDEX = {
  OVERVIEW: 0,
  BRANCHES: 1,
  SNAPSHOTS: 2,
  CLONES: 3,
  LOGS: 4,
  CONFIGURATION: 5,
  SQL_PLANS: 6,
  CDC_MASKING: 7,
  SYNC_GOVERNANCE: 8,
  /** @deprecated Alias for SQL_PLANS kept for compile safety. */
  STUDIO: 6,
}

export interface TabsProps {
  value: number
  handleChange: (event: React.ChangeEvent<object>, newValue: number) => void
  hasLogs: boolean
  isPlatform?: boolean
  hideInstanceTabs?: boolean
  hasV5?: boolean
  canSeeAdmin?: boolean
}

export const Tabs = ({
  value,
  handleChange,
  hasLogs,
  hideInstanceTabs,
  hasV5 = false,
  canSeeAdmin = true,
}: TabsProps) => {
  const classes = useTabsStyles()

  const tabData = [
    { label: '👁️ Overview', to: '/instance', value: TABS_INDEX.OVERVIEW },
    {
      label: '🖖 Branches',
      to: '/instance/branches',
      value: TABS_INDEX.BRANCHES,
      hide: hideInstanceTabs,
    },
    {
      label: '⚡ Snapshots',
      to: '/instance/snapshots',
      value: TABS_INDEX.SNAPSHOTS,
      hide: hideInstanceTabs,
    },
    {
      label: (
        <div className={classes.flexRow}>
          <PostgresSQLIcon /> Clones
        </div>
      ),
      to: '/instance/clones',
      value: TABS_INDEX.CLONES,
      hide: hideInstanceTabs,
    },
    {
      label: '📓 Logs',
      to: '/instance/logs',
      value: TABS_INDEX.LOGS,
      disabled: !hasLogs,
    },
    {
      label: '🛠️ Configuration',
      to: '/instance/configuration',
      value: TABS_INDEX.CONFIGURATION,
      hide: hideInstanceTabs,
    },
    ...(hasV5
      ? [
          {
            label: 'SQL & Plans',
            to: '/instance/sql',
            value: TABS_INDEX.SQL_PLANS,
            hide: false,
          },
          ...(canSeeAdmin
            ? [
                {
                  label: 'CDC & Masking',
                  to: '/instance/cdc',
                  value: TABS_INDEX.CDC_MASKING,
                  hide: false,
                },
                {
                  label: 'Sync & Governance',
                  to: '/instance/governance',
                  value: TABS_INDEX.SYNC_GOVERNANCE,
                  hide: false,
                },
              ]
            : []),
        ]
      : []),
  ]

  return (
    <TabsComponent
      value={value}
      onChange={handleChange}
      classes={{ root: classes.tabsRoot, indicator: classes.tabsIndicator }}
    >
      {tabData.map(({ label, to, value: tabValue, hide, disabled }) =>
        disabled ? (
          <TabComponent
            key={tabValue}
            label={label}
            value={tabValue}
            disabled
            classes={{
              root: hide ? classes.tabHidden : classes.tabRoot,
            }}
          />
        ) : (
          <TabComponent
            key={tabValue}
            component={Link}
            to={to}
            label={label}
            value={tabValue}
            classes={{
              root: hide ? classes.tabHidden : classes.tabRoot,
            }}
          />
        ),
      )}
    </TabsComponent>
  )
}

type InstanceTabProps = {
  tab: number
  isPlatform?: boolean
  onTabChange?: (tabID: number) => void
  instanceId: string
  hasLogs: boolean
  hideInstanceTabs?: boolean
  hasV5?: boolean
  canSeeAdmin?: boolean
}

export const InstanceTabs = (props: InstanceTabProps) => {
  const {
    instanceId,
    onTabChange,
    tab,
    hasLogs,
    hideInstanceTabs = false,
    hasV5 = false,
    canSeeAdmin = !props.isPlatform,
  } = props
  const stores = useCreatedStores({} as unknown as Host)
  const { load } = stores.main

  const switchTab = (_: React.ChangeEvent<object> | null, tabID: number) => {
    const contentElement = document.getElementById('content-container')
    if (onTabChange) {
      onTabChange(tabID)
    }

    if (tabID === 0) {
      load(instanceId)
    }

    contentElement?.scrollTo(0, 0)
  }

  const tabProps = {
    value: tab,
    handleChange: switchTab,
    hasLogs: Boolean(hasLogs),
    hideInstanceTabs: hideInstanceTabs,
    hasV5,
    canSeeAdmin,
  }

  return props.isPlatform ? <PlatformTabs {...tabProps} /> : <Tabs {...tabProps} />
}
