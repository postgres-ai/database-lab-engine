/*--------------------------------------------------------------------------
 * Copyright (c) 2019-2021, Postgres.ai, Nikolay Samokhvalov nik@postgres.ai
 * All Rights Reserved. Proprietary and confidential.
 * Unauthorized copying of this file, via any medium is strictly prohibited
 *--------------------------------------------------------------------------
 */

import { createStrictContext } from '@postgres.ai/shared/utils/react'
import type { V5Transport } from '@postgres.ai/shared/v5/transport'

import { Api } from './stores/Main'
import { Stores } from './useCreatedStores'

export type InstanceV5Config = {
  transport: V5Transport
  apiUrl?: string
  org?: string
  project?: string
  theme?: 'light' | 'dark'
}

export type Host = {
  instanceId: string
  routes: {
    createClone: () => string
    createBranch: () => string
    createSnapshot: () => string
    clone: (cloneId: string) => string
    branch: (branchId: string) => string
    branches: () => string
    snapshot: (snapshotId: string) => string
  }
  api: Api
  title: string
  callbacks?: {
    showDeprecatedApiBanner: () => void
    hideDeprecatedApiBanner: () => void
  }
  elements: {
    breadcrumbs: React.ReactNode
  }
  wsHost?: string
  hideBranchingFeatures?: boolean
  renderCurrentTab?: number
  isPlatform?: boolean
  setProjectAlias?: (alias: string) => void
  /**
   * Presence of `v5` gates all DBLab 5 unified UI extensions.
   * When undefined, engines < 5.0 render the existing UI unchanged.
   */
  v5?: InstanceV5Config
  /**
   * Explicit v5 engine flag (optional; derived from `v5` or loaded engine version when omitted).
   */
  hasV5?: boolean
  /**
   * Controls visibility of admin-only v5 tabs (`CDC & Masking`, `Sync & Governance`).
   * Defaults to `true` in standalone CE (`!isPlatform`) and `false` in embedded Platform (`isPlatform`).
   */
  isAdmin?: boolean
}

// Host context.
export const { useStrictContext: useHost, Provider: HostProvider } =
  createStrictContext<Host>()

// Stores context.
export const { useStrictContext: useStores, Provider: StoresProvider } =
  createStrictContext<Stores>()
