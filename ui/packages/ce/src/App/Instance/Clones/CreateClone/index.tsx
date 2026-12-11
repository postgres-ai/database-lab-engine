import { useMemo } from 'react'
import { observer } from 'mobx-react-lite'

import { CreateClone as CreateClonePage } from '@postgres.ai/shared/pages/CreateClone'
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
import { createClone } from 'api/clones/createClone'
import { getClone } from 'api/clones/getClone'
import { getBranches } from 'api/branches/getBranches'
import { getSnapshots } from 'api/snapshots/getSnapshots'
import { initWS } from 'api/engine/initWS'

export const CreateClone = observer(() => {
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
    clone: (cloneId: string) =>
      ROUTES.INSTANCE.CLONES.CLONE.createPath(cloneId),
  }

  const api = {
    getInstance,
    getInstanceRetrieval,
    createClone,
    getClone,
    getBranches,
    getSnapshots,
    initWS,
  }

  const elements = {
    breadcrumbs: (
      <NavPath
        routes={[
          ROUTES,
          ROUTES.INSTANCE.CLONES.CLONES,
          ROUTES.INSTANCE.CLONES.CREATE,
        ]}
      />
    ),
  }

  return (
    <PageContainer>
      <CreateClonePage
        instanceId={''}
        routes={routes}
        api={api}
        elements={elements}
        v5={v5}
      />
    </PageContainer>
  )
})
