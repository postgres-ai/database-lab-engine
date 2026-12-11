import { observer } from 'mobx-react-lite'

import { createSnapshot } from 'api/snapshots/createSnapshot'
import { getInstance } from 'api/instances/getInstance'
import { initWS } from 'api/engine/initWS'

import { CreateSnapshotPage } from '@postgres.ai/shared/pages/CreateSnapshot'
import { isV5EngineVersion } from '@postgres.ai/shared/v5/version'
import { appStore } from 'stores/app'

import { PageContainer } from 'components/PageContainer'
import { NavPath } from 'components/NavPath'
import { ROUTES } from 'config/routes'

export const CreateSnapshot = observer(() => {
  const isV5 = isV5EngineVersion(appStore.engine.data?.version)
  const api = {
    createSnapshot,
    getInstance,
    initWS
  }

  const elements = {
    breadcrumbs: (
      <NavPath
        routes={[
          ROUTES,
          ROUTES.INSTANCE.SNAPSHOTS.SNAPSHOTS,
          ROUTES.INSTANCE.SNAPSHOTS.CREATE,
        ]}
      />
    ),
  }

  return (
    <PageContainer>
      <CreateSnapshotPage
        instanceId=""
        api={api}
        elements={elements}
        routes={{
          snapshot: (snapshotId: string) =>
            ROUTES.INSTANCE.SNAPSHOTS.SNAPSHOT.createPath(snapshotId),
        }}
        hasV5={isV5}
      />
    </PageContainer>
  )
})
