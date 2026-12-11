import { useParams } from 'react-router-dom'
import { observer } from 'mobx-react-lite'

import { getBranches } from 'api/branches/getBranches'
import { deleteBranch } from 'api/branches/deleteBranch'
import { updateBranch } from 'api/branches/updateBranch'
import { getSnapshotList } from 'api/branches/getSnapshotList'
import { initWS } from 'api/engine/initWS'

import { PageContainer } from 'components/PageContainer'
import { NavPath } from 'components/NavPath'
import { ROUTES } from 'config/routes'
import { BranchesPage } from '@postgres.ai/shared/pages/Branches/Branch'
import { isV5EngineVersion } from '@postgres.ai/shared/v5/version'
import { appStore } from 'stores/app'

type Params = {
  branchId: string
}

export const Branch = observer(() => {
  const { branchId } = useParams<Params>()
  const isV5 = isV5EngineVersion(appStore.engine.data?.version)

  const api = {
    getBranches,
    deleteBranch,
    updateBranch,
    getSnapshotList,
    initWS
  }

  const elements = {
    breadcrumbs: (
      <NavPath
        routes={[
          ROUTES,
          ROUTES.INSTANCE.BRANCHES.BRANCHES,
          {
            name: `${ROUTES.INSTANCE.BRANCHES.BRANCH.name}/${branchId}`,
            path: ROUTES.INSTANCE.BRANCHES.BRANCH.createPath(branchId),
          },
        ]}
      />
    ),
  }

  return (
    <PageContainer>
      <BranchesPage
        instanceId=""
        api={api}
        elements={elements}
        branchId={branchId}
        routes={{
          branch: () => ROUTES.INSTANCE.BRANCHES.BRANCHES.path,
          branches: () => ROUTES.INSTANCE.BRANCHES.BRANCHES.path,
          snapshot: (snapshotId: string) =>
            ROUTES.INSTANCE.SNAPSHOTS.SNAPSHOT.createPath(snapshotId),
          createClone: (branchId: string) => ROUTES.INSTANCE.CLONES.CREATE.createPath(branchId),
          createBranch: (baseBranch?: string) =>
            baseBranch
              ? `${ROUTES.INSTANCE.BRANCHES.CREATE.path}?base_branch=${encodeURIComponent(baseBranch)}`
              : ROUTES.INSTANCE.BRANCHES.CREATE.path,
        }}
        hasV5={isV5}
      />
    </PageContainer>
  )
})
