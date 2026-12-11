import { useMemo } from 'react'
import { useParams } from 'react-router-dom'
import { observer } from 'mobx-react-lite'

import { Clone as ClonePage } from '@postgres.ai/shared/pages/Clone'
import { isV5EngineVersion } from '@postgres.ai/shared/v5/version'
import { apiUrlFromLocation } from '@postgres.ai/shared/v5/lib/mcp'
import { API_URL_PREFIX } from 'config/env'
import { ceV5Transport } from 'api/v5/client'
import { appStore } from 'stores/app'

import { getSnapshots } from 'api/snapshots/getSnapshots'
import { getInstance } from 'api/instances/getInstance'
import { getInstanceRetrieval } from 'api/instances/getInstanceRetrieval'
import { getClone } from 'api/clones/getClone'
import { resetClone } from 'api/clones/resetClone'
import { upgradeClone } from 'api/clones/upgradeClone'
import { destroyClone } from 'api/clones/destroyClone'
import { updateClone } from 'api/clones/updateClone'
import { createSnapshot } from 'api/snapshots/createSnapshot'
import { initWS } from 'api/engine/initWS'
import { destroySnapshot } from 'api/snapshots/destroySnapshot'

import { PageContainer } from 'components/PageContainer'
import { NavPath } from 'components/NavPath'
import { ROUTES } from 'config/routes'

type Params = {
  cloneId: string
}

export const Clone = observer(() => {
  const { cloneId } = useParams<Params>()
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

  const api = {
    getSnapshots,
    getInstance,
    getInstanceRetrieval,
    getClone,
    resetClone,
    upgradeClone,
    destroyClone,
    destroySnapshot,
    updateClone,
    createSnapshot,
    initWS,
  }

  const elements = {
    breadcrumbs: (
      <NavPath
        routes={[
          ROUTES,
          ROUTES.INSTANCE.CLONES.CLONES,
          {
            name: `${ROUTES.INSTANCE.CLONES.CLONE.name}/${cloneId}`,
            path: ROUTES.INSTANCE.CLONES.CLONE.createPath(cloneId),
          },
        ]}
      />
    ),
  }

  return (
    <PageContainer>
      <ClonePage
        instanceId={''}
        cloneId={cloneId}
        routes={{
          instance: () => ROUTES.INSTANCE.path,
          snapshot: (snapshotId: string) =>
            ROUTES.INSTANCE.SNAPSHOTS.SNAPSHOT.createPath(snapshotId),
          createSnapshot: (cloneId: string) => ROUTES.INSTANCE.SNAPSHOTS.CREATE.createPath(cloneId),
        }}
        api={api}
        elements={elements}
        hasV5={isV5}
        v5={v5}
      />
    </PageContainer>
  )
})
