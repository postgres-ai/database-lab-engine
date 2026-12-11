import { observer } from 'mobx-react-lite'

import { getBranches } from 'api/branches/getBranches'
import { createBranch } from 'api/branches/createBranch'
import { getSnapshots } from 'api/snapshots/getSnapshots'
import { initWS } from 'api/engine/initWS'

import { CreateBranchPage } from '@postgres.ai/shared/pages/CreateBranch'
import { isV5EngineVersion } from '@postgres.ai/shared/v5/version'
import { appStore } from 'stores/app'

import { PageContainer } from 'components/PageContainer'
import { NavPath } from 'components/NavPath'
import { ROUTES } from 'config/routes'

export const CreateBranch = observer(() => {
  const isV5 = isV5EngineVersion(appStore.engine.data?.version)
  const routes = {
    branch: (branchName: string) =>
      ROUTES.INSTANCE.BRANCHES.BRANCH.createPath(branchName),
  }

  const api = {
    getBranches,
    createBranch,
    getSnapshots,
    initWS
  }

  const elements = {
    breadcrumbs: (
      <NavPath
        routes={[
          ROUTES,
          ROUTES.INSTANCE.BRANCHES.BRANCHES,
          ROUTES.INSTANCE.BRANCHES.CREATE,
        ]}
      />
    ),
  }

  return (
    <PageContainer>
      <CreateBranchPage
        instanceId={''}
        routes={routes}
        api={api}
        elements={elements}
        hasV5={isV5}
      />
    </PageContainer>
  )
})
