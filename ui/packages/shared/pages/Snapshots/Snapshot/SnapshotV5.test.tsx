import React from 'react'
import { describe, it, expect, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import { MemoryRouter, Route } from 'react-router-dom'
import { ThemeProvider } from '@material-ui/core/styles'

import { theme } from '@postgres.ai/shared/styles/theme'

import { SnapshotPage } from './index'

const mockSnapshots = [
  {
    id: 'dblab_pool/main@snap-1',
    createdAt: '2026-12-11T09:00:00Z',
    dataStateAt: '2026-12-11T09:00:00Z',
    pool: 'dblab_pool',
    numClones: 1,
    physicalSize: 4 * 1024 * 1024,
    logicalSize: 512 * 1024 * 1024,
    branch: 'main',
    clones: ['clone-1'],
    protected: false,
  },
]

const mockBranchSnapshot = {
  id: 'dblab_pool/main@snap-1',
  branch: ['main', 'staging'],
  message: 'Nightly logical refresh',
}

const makeApi = () => ({
  getSnapshots: vi.fn().mockResolvedValue({ response: mockSnapshots, error: null }),
  getBranchSnapshot: vi.fn().mockResolvedValue({ response: mockBranchSnapshot, error: null }),
  destroySnapshot: vi.fn().mockResolvedValue({ response: {}, error: null }),
})

const makeRoutes = () => ({
  snapshot: () => '/snapshots/snap-1',
  snapshots: () => '/snapshots',
  branch: (name: string) => `/branches/${name}`,
  clone: (id: string) => `/clones/${id}`,
  createClone: (branchId: string, snapId: string) =>
    `/clones/add?branch=${branchId}&snapshot=${snapId}`,
  createBranch: (branchId?: string, snapId?: string) =>
    `/branches/add?base_branch=${branchId ?? ''}&snapshot_id=${snapId ?? ''}`,
})

describe('SnapshotPage v5 gating', () => {
  it('renders modernized SnapshotV5 with pills, metadata, actions, and --org/--project CLI when hasV5 is true', async () => {
    const api = makeApi()
    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/acme/acme-prod/instances/inst-1/snapshots/snap-1']}>
          <Route path="/:org/:project/instances/:instanceId/snapshots/:snapshotId">
            <SnapshotPage
              instanceId="inst-1"
              snapshotId="snap-1"
              api={api as never}
              routes={makeRoutes()}
              elements={{ breadcrumbs: <div>Breadcrumbs</div> }}
              isPlatform
              hasV5
              org="acme"
              project="acme-prod"
            />
          </Route>
        </MemoryRouter>
      </ThemeProvider>,
    )

    const surface = await screen.findByTestId('v5-snapshot-page')
    expect(surface).toBeTruthy()

    expect(screen.getByRole('button', { name: 'Create clone' })).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Create branch' })).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Delete' })).toBeTruthy()
    expect(screen.getByText('Nightly logical refresh')).toBeTruthy()
    expect(screen.getByText('512 MiB')).toBeTruthy()
    expect(screen.getByText('4 MiB')).toBeTruthy()
    expect(screen.getByText('staging')).toBeTruthy()
    expect(screen.getByText('clone-1')).toBeTruthy()

    const destroyCli = screen.getByTestId('v5-snapshot-destroy-cli')
    expect(destroyCli.textContent).toContain("npx pgai dblab snapshot destroy 'dblab_pool/main@snap-1'")
    expect(destroyCli.textContent).toContain("--org 'acme'")
    expect(destroyCli.textContent).toContain("--project 'acme-prod'")
    expect(destroyCli.textContent).toContain('\\\n  ')

    const listCli = screen.getByTestId('v5-snapshot-list-cli')
    expect(listCli.textContent).toContain('npx pgai dblab snapshot list')
    expect(listCli.textContent).toContain("--branch 'main'")
    expect(listCli.textContent).toContain("--org 'acme'")
    expect(listCli.textContent).toContain("--project 'acme-prod'")
  })

  it('keeps legacy Snapshot UI unchanged when hasV5 is false', async () => {
    const api = makeApi()
    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/instances/inst-1/snapshots/snap-1']}>
          <Route path="/instances/:instanceId/snapshots/:snapshotId">
            <SnapshotPage
              instanceId="inst-1"
              snapshotId="snap-1"
              api={api as never}
              routes={makeRoutes()}
              elements={{ breadcrumbs: <div>Breadcrumbs</div> }}
              isPlatform
              hasV5={false}
            />
          </Route>
        </MemoryRouter>
      </ThemeProvider>,
    )

    expect(await screen.findByText('Delete snapshot using CLI')).toBeTruthy()
    expect(screen.queryByTestId('v5-snapshot-page')).toBeNull()
  })
})
