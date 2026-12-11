import React from 'react'
import { describe, it, expect, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import { MemoryRouter, Route } from 'react-router-dom'
import { ThemeProvider } from '@material-ui/core/styles'

import { theme } from '@postgres.ai/shared/styles/theme'

import { BranchesPage } from './index'

const mockBranches = [
  {
    name: 'feat_billing',
    parent: 'main',
    snapshotID: 'dblab_pool/feat_billing@snap-2',
    dataStateAt: '2026-12-11T10:00:00Z',
    baseDataset: 'dblab_pool',
    protected: false,
  },
]

const mockSnapshotList = [
  {
    id: 'dblab_pool/feat_billing@snap-2',
    dataStateAt: '2026-12-11T10:00:00Z',
    branch: ['feat_billing'],
    message: 'After billing migration',
  },
  {
    id: 'dblab_pool/main@snap-1',
    dataStateAt: '2026-12-11T09:00:00Z',
    branch: ['main'],
    message: 'Initial snapshot',
  },
]

const makeApi = () => ({
  getBranches: vi.fn().mockResolvedValue({ response: mockBranches, error: null }),
  deleteBranch: vi.fn().mockResolvedValue({ response: {}, error: null }),
  getSnapshotList: vi.fn().mockResolvedValue({ response: mockSnapshotList, error: null }),
})

const makeRoutes = () => ({
  branch: () => '/branches/feat_billing',
  branches: () => '/branches',
  snapshot: (id: string) => `/snapshots/${id}`,
  createClone: (branchId: string) => `/clones/add?branch=${branchId}`,
  createBranch: (branchId?: string) => `/branches/add?base_branch=${branchId ?? ''}`,
})

describe('BranchesPage v5 gating', () => {
  it('renders modernized BranchV5 with timeline, actions, and --org/--project CLI when hasV5 is true', async () => {
    const api = makeApi()
    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/acme/acme-prod/instances/inst-1/branches/feat_billing']}>
          <Route path="/:org/:project/instances/:instanceId/branches/:branchId">
            <BranchesPage
              instanceId="inst-1"
              branchId="feat_billing"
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

    const surface = await screen.findByTestId('v5-branch-page')
    expect(surface).toBeTruthy()

    expect(screen.getByRole('button', { name: 'Create clone' })).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Create branch' })).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Refresh' })).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Delete' })).toBeTruthy()

    const timeline = screen.getByTestId('v5-branch-timeline')
    expect(timeline.textContent).toContain('dblab_pool/feat_billing@snap-2')
    expect(timeline.textContent).toContain('After billing migration')
    expect(timeline.textContent).toContain('dblab_pool/main@snap-1')

    const deleteCli = screen.getByTestId('v5-branch-delete-cli')
    expect(deleteCli.textContent).toContain("npx pgai dblab branch delete 'feat_billing'")
    expect(deleteCli.textContent).toContain("--org 'acme'")
    expect(deleteCli.textContent).toContain("--project 'acme-prod'")
    expect(deleteCli.textContent).toContain('\\\n  ')

    const snapshotsCli = screen.getByTestId('v5-branch-snapshots-cli')
    expect(snapshotsCli.textContent).toContain('npx pgai dblab snapshot list')
    expect(snapshotsCli.textContent).toContain("--branch 'feat_billing'")
    expect(snapshotsCli.textContent).toContain("--org 'acme'")
    expect(snapshotsCli.textContent).toContain("--project 'acme-prod'")
  })

  it('keeps legacy Branch UI unchanged when hasV5 is false', async () => {
    const api = makeApi()
    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/instances/inst-1/branches/feat_billing']}>
          <Route path="/instances/:instanceId/branches/:branchId">
            <BranchesPage
              instanceId="inst-1"
              branchId="feat_billing"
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

    expect(await screen.findByText('Delete branch using CLI')).toBeTruthy()
    expect(screen.getByText('Reload info')).toBeTruthy()
    expect(screen.queryByTestId('v5-branch-page')).toBeNull()
  })
})
