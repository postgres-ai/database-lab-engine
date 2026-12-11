import { useMemo } from 'react'
import { observer } from 'mobx-react-lite'

import { Instance } from '@postgres.ai/shared/pages/Instance'
import { isV5EngineVersion } from '@postgres.ai/shared/v5/version'
import { apiUrlFromLocation } from '@postgres.ai/shared/v5/lib/mcp'

import { PageContainer } from 'components/PageContainer'
import { NavPath } from 'components/NavPath'
import { API_URL_PREFIX } from 'config/env'
import { ROUTES } from 'config/routes'
import { appStore } from 'stores/app'
import { ceV5Transport } from 'api/v5/client'
import { getInstance } from 'api/instances/getInstance'
import { getInstanceRetrieval } from 'api/instances/getInstanceRetrieval'
import { getSnapshots } from 'api/snapshots/getSnapshots'
import { createSnapshot } from 'api/snapshots/createSnapshot'
import { destroyClone } from 'api/clones/destroyClone'
import { resetClone } from 'api/clones/resetClone'
import { getWSToken } from 'api/engine/getWSToken'
import { initWS } from 'api/engine/initWS'
import { getConfig } from 'api/configs/getConfig'
import { getFullConfig } from 'api/configs/getFullConfig'
import { getSeImages } from 'api/configs/getSeImages'
import { updateConfig } from 'api/configs/updateConfig'
import { testDbSource } from 'api/configs/testDbSource'
import { probeSource } from 'api/configs/probeSource'
import { getEngine } from 'api/engine/getEngine'
import { createBranch } from 'api/branches/createBranch'
import { getBranches } from 'api/branches/getBranches'
import { getSnapshotList } from 'api/branches/getSnapshotList'
import { deleteBranch } from 'api/branches/deleteBranch'
import { destroySnapshot } from 'api/snapshots/destroySnapshot'
import { fullRefresh } from 'api/instances/fullRefresh'

export const Page = observer(({ renderCurrentTab }: { renderCurrentTab?: number }) => {
  const isV5 = isV5EngineVersion(appStore.engine.data?.version)
  const v5 = useMemo(
    () =>
      isV5
        ? {
            transport: ceV5Transport,
            apiUrl: apiUrlFromLocation(window.location, API_URL_PREFIX),
          }
        : undefined,
    [isV5],
  )

  const routes = {
    createClone: () => ROUTES.INSTANCE.CLONES.CREATE.path,
    createBranch: () => ROUTES.INSTANCE.BRANCHES.CREATE.path,
    createSnapshot: () => ROUTES.INSTANCE.SNAPSHOTS.CREATE.path,
    clone: (cloneId: string) =>
      ROUTES.INSTANCE.CLONES.CLONE.createPath(cloneId),
    branch: (branchId: string) =>
      ROUTES.INSTANCE.BRANCHES.BRANCH.createPath(branchId),
    branches: () => ROUTES.INSTANCE.BRANCHES.path,
    snapshots: () => ROUTES.INSTANCE.SNAPSHOTS.path,
    snapshot: (snapshotId: string) =>
      ROUTES.INSTANCE.SNAPSHOTS.SNAPSHOT.createPath(snapshotId),
  }

  const api = {
    getInstance,
    getInstanceRetrieval,
    getSnapshots,
    createSnapshot,
    destroyClone,
    resetClone,
    getWSToken,
    getConfig,
    getFullConfig,
    getSeImages,
    updateConfig,
    testDbSource,
    probeSource,
    initWS,
    getEngine,
    createBranch,
    getBranches,
    getSnapshotList,
    deleteBranch,
    destroySnapshot,
    fullRefresh,
  }

  const elements = {
    breadcrumbs: <NavPath routes={[ROUTES, ROUTES.INSTANCE]} />,
  }

  return (
    <PageContainer>
      <Instance
        title={'Instance'}
        instanceId={''}
        routes={routes}
        api={api}
        elements={elements}
        renderCurrentTab={renderCurrentTab}
        v5={v5}
      />
    </PageContainer>
  )
})
