/*--------------------------------------------------------------------------
 * Copyright (c) 2019-2021, Postgres.ai, Nikolay Samokhvalov nik@postgres.ai
 * All Rights Reserved. Proprietary and confidential.
 * Unauthorized copying of this file, via any medium is strictly prohibited
 *--------------------------------------------------------------------------
 */

import React from 'react'
import { Link, useParams } from 'react-router-dom'
import { Tab as TabComponent, Tabs as TabsComponent } from '@material-ui/core'

import { TABS_INDEX } from '.'
import { useTabsStyles } from './styles'
import { PostgresSQLIcon } from '@postgres.ai/shared/icons/PostgresSQL'

type Props = {
  value: number
  handleChange: (event: React.ChangeEvent<object>, newValue: number) => void
  hasLogs: boolean
  isPlatform?: boolean
  hideInstanceTabs?: boolean
  hasV5?: boolean
  canSeeAdmin?: boolean
}

export const PlatformTabs = ({
  value,
  handleChange,
  hideInstanceTabs,
  hasV5 = false,
  canSeeAdmin = false,
}: Props) => {
  const classes = useTabsStyles()
  const { org, instanceId } = useParams<{ org: string; instanceId: string }>()

  const tabs = [
    {
      label: '👁️ Overview',
      to: 'overview',
      value: TABS_INDEX.OVERVIEW,
    },
    {
      label: '🖖 Branches',
      to: 'branches',
      value: TABS_INDEX.BRANCHES,
      hide: hideInstanceTabs,
    },
    {
      label: '⚡ Snapshots',
      to: 'snapshots',
      value: TABS_INDEX.SNAPSHOTS,
      hide: hideInstanceTabs,
    },
    {
      label: (
        <div className={classes.flexRow}>
          <PostgresSQLIcon /> Clones
        </div>
      ),
      to: 'clones',
      value: TABS_INDEX.CLONES,
      hide: hideInstanceTabs,
    },
    ...(hasV5
      ? [
          {
            label: 'SQL & Plans',
            to: 'sql',
            value: TABS_INDEX.SQL_PLANS,
            hide: false,
          },
          ...(canSeeAdmin
            ? [
                {
                  label: 'CDC & Masking',
                  to: 'cdc',
                  value: TABS_INDEX.CDC_MASKING,
                  hide: false,
                },
                {
                  label: 'Sync & Governance',
                  to: 'governance',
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
      {tabs.map(({ label, to, value, hide }) => (
        <TabComponent
          key={value}
          component={Link}
          to={`/${org}/instances/${instanceId}/${to}`}
          label={label}
          value={value}
          classes={{ root: hide ? classes.tabHidden : classes.tabRoot }}
        />
      ))}
    </TabsComponent>
  )
}
