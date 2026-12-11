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
  hasStudio?: boolean
}

export const PlatformTabs = ({
  value,
  handleChange,
  hideInstanceTabs,
  hasStudio,
}: Props) => {
  const classes = useTabsStyles()
  const { org, instanceId } = useParams<{ org: string; instanceId: string }>()

  const tabs = [
    {
      label: '👁️ Overview',
      to: 'overview',
      value: TABS_INDEX.OVERVIEW,
    },
    ...(hasStudio
      ? [
          {
            label: (
              <div className={classes.flexRow}>
                <svg
                  width="14"
                  height="14"
                  viewBox="0 0 16 16"
                  fill="none"
                  aria-hidden="true"
                  style={{ marginRight: 6, flexShrink: 0 }}
                >
                  <path
                    d="M8 1.75L2 5L8 8.25L14 5L8 1.75Z"
                    stroke="currentColor"
                    strokeWidth="1.4"
                    strokeLinejoin="round"
                  />
                  <path
                    d="M2 8.25L8 11.5L14 8.25"
                    stroke="currentColor"
                    strokeWidth="1.4"
                    strokeLinecap="round"
                    strokeLinejoin="round"
                  />
                  <path
                    d="M2 11.25L8 14.5L14 11.25"
                    stroke="currentColor"
                    strokeWidth="1.4"
                    strokeLinecap="round"
                    strokeLinejoin="round"
                  />
                </svg>
                DBLab 5
              </div>
            ),
            to: 'studio',
            value: TABS_INDEX.STUDIO,
            hide: false,
          },
        ]
      : []),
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
    }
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
