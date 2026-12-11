import { useParams } from 'react-router-dom'
import { observer } from 'mobx-react-lite'

import { SnapshotPage } from '@postgres.ai/shared/pages/Snapshots/Snapshot'
import { isV5EngineVersion } from '@postgres.ai/shared/v5/version'
import { appStore } from 'stores/app'

import { NavPath } from 'components/NavPath'
import { ROUTES } from 'config/routes'
import { PageContainer } from 'components/PageContainer'

import { destroySnapshot } from 'api/snapshots/destroySnapshot'
import { getSnapshots } from 'api/snapshots/getSnapshots'
import { updateSnapshot } from 'api/snapshots/updateSnapshot'
import { getBranchSnapshot } from 'api/snapshots/getBranchSnapshot'
import { initWS } from 'api/engine/initWS'

type Params = {
  snapshotId: string
}

export const Snapshot = observer(() => {
  const { snapshotId } = useParams<Params>()
  const isV5 = isV5EngineVersion(appStore.engine.data?.version)

  const api = {
    destroySnapshot,
    getSnapshots,
    updateSnapshot,
    getBranchSnapshot,
    initWS,
  }

  const elements = {
    breadcrumbs: (
      <NavPath
        routes={[
          ROUTES,
          ROUTES.INSTANCE.SNAPSHOTS.SNAPSHOTS,
          {
            name: `${ROUTES.INSTANCE.SNAPSHOTS.SNAPSHOT.name}/${snapshotId}`,
            path: ROUTES.INSTANCE.SNAPSHOTS.SNAPSHOT.createPath(snapshotId),
          },
        ]}
      />
    ),
  }

  return (
    <PageContainer>
      <SnapshotPage
        instanceId={''}
        snapshotId={snapshotId}
        routes={{
          snapshots: () => ROUTES.INSTANCE.SNAPSHOTS.SNAPSHOTS.path,
          snapshot: () => ROUTES.INSTANCE.SNAPSHOTS.SNAPSHOTS.path,
          branch: (branchName: string) =>
            ROUTES.INSTANCE.BRANCHES.BRANCH.createPath(branchName),
          clone: (cloneId: string) =>
            ROUTES.INSTANCE.CLONES.CLONE.createPath(cloneId),
          createClone: (branchId: string, snapshotId: string) => ROUTES.INSTANCE.CLONES.CREATE.createPath(branchId, snapshotId),
          createBranch: (baseBranch?: string, snapId?: string) => {
            const params = new URLSearchParams()
            if (baseBranch) params.set('base_branch', baseBranch)
            if (snapId) params.set('snapshot_id', snapId)
            const query = params.toString()
            return query
              ? `${ROUTES.INSTANCE.BRANCHES.CREATE.path}?${query}`
              : ROUTES.INSTANCE.BRANCHES.CREATE.path
          },
        }}
        api={api}
        elements={elements}
        hasV5={isV5}
      />
    </PageContainer>
  )
})
