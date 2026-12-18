import { render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'

import { formatSnapshotDto } from '@postgres.ai/shared/types/api/entities/snapshot'
import { SnapshotPage } from './index'

vi.mock('../../Instance/Tabs', () => ({
  InstanceTabs: () => null,
  TABS_INDEX: { SNAPSHOTS: 2 },
}))

afterEach(() => {
  vi.useRealTimers()
})

it('shows the data lag at snapshot creation separately from the current data age', async () => {
  vi.useFakeTimers({ toFake: ['Date'] })
  vi.setSystemTime(new Date('2026-12-17T12:21:29Z'))
  const snapshot = formatSnapshotDto({
    id: 'pool@snapshot_20261216081629',
    dataStateAt: '2026-12-16T08:16:29Z',
    createdAt: '2026-12-17T08:39:11Z',
    pool: 'pool',
    branch: 'main',
    numClones: 0,
    clones: [],
    logicalSize: 0,
    physicalSize: 0,
    message: '',
    protected: false,
  })

  render(
    <MemoryRouter>
      <SnapshotPage
        instanceId="843"
        snapshotId="20261216081629"
        elements={{ breadcrumbs: null }}
        routes={{
          snapshot: vi.fn(),
          snapshots: vi.fn(),
          branch: vi.fn(),
          clone: vi.fn(),
          createClone: vi.fn(),
        }}
        api={{
          getSnapshots: async () => ({ response: [snapshot], error: null }),
          getBranchSnapshot: async () => ({ response: null, error: null }),
          destroySnapshot: vi.fn(),
        }}
      />
    </MemoryRouter>,
  )

  const lag = await screen.findByText('Data lag at creation:')
  expect(lag.parentElement).toHaveTextContent('1 day 22 minutes')
  expect(screen.getByText('Current data age:').parentElement).toHaveTextContent(
    '1 day 4 hours 5 minutes',
  )
})
