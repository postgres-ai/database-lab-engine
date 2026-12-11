import React from 'react'
import { describe, it, expect, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route } from 'react-router-dom'
import { ThemeProvider } from '@material-ui/core/styles'

import { theme } from '@postgres.ai/shared/styles/theme'
import {
  v5BranchCreateCommand,
  v5BranchDeleteCommand,
  v5BranchListCommand,
} from '@postgres.ai/shared/v5/lib/cli'

import { CreateBranchPage } from './index'

const mockBranches = [
  {
    name: 'main',
    parent: '',
    snapshotID: 'dblab_pool/main@snap-1',
    dataStateAt: '2026-12-11T09:00:00Z',
    baseDataset: 'dblab_pool',
    protected: false,
  },
  {
    name: 'staging',
    parent: 'main',
    snapshotID: 'dblab_pool/staging@snap-2',
    dataStateAt: '2026-12-11T10:00:00Z',
    baseDataset: 'dblab_pool',
    protected: false,
  },
]

const mockSnapshots = [
  {
    id: 'dblab_pool/main@snap-1',
    createdAt: '2026-12-11T09:00:00Z',
    createdAtDate: new Date('2026-12-11T09:00:00Z'),
    dataStateAt: '2026-12-11T09:00:00Z',
    dataStateAtDate: new Date('2026-12-11T09:00:00Z'),
    pool: 'dblab_pool',
    numClones: 1,
    physicalSize: 1024,
    logicalSize: 2048,
    branch: 'main',
    message: 'Initial snapshot',
    dataset: 'dblab_pool/main',
    protected: false,
  },
]

const makeApi = () => ({
  getBranches: vi.fn().mockResolvedValue({ response: mockBranches, error: null }),
  getSnapshots: vi.fn().mockResolvedValue({ response: mockSnapshots, error: null }),
  createBranch: vi.fn().mockResolvedValue({ response: { name: 'feat_billing' }, error: null }),
})

describe('v5 branch CLI command builders', () => {
  it('formats embedded branch commands with multi-line continuations and --org/--project', () => {
    const target = { embedded: true, org: 'acme', project: 'acme-prod' }

    const create = v5BranchCreateCommand('feat_billing', 'staging', target, 'dblab_pool/staging@snap-2')
    expect(create).toContain('\\\n  ')
    expect(create).toContain("npx pgai dblab branch create 'feat_billing'")
    expect(create).toContain("--base-branch 'staging'")
    expect(create).toContain("--snapshot 'dblab_pool/staging@snap-2'")
    expect(create).toContain("--org 'acme'")
    expect(create).toContain("--project 'acme-prod'")

    const del = v5BranchDeleteCommand('feat_billing', target)
    expect(del).toContain("npx pgai dblab branch delete 'feat_billing'")
    expect(del).toContain("--org 'acme'")
    expect(del).toContain("--project 'acme-prod'")

    const list = v5BranchListCommand(target)
    expect(list).toContain('npx pgai dblab branch list')
    expect(list).toContain("--org 'acme'")
    expect(list).toContain("--project 'acme-prod'")
  })

  it('omits --org/--project in standalone mode and includes --engine-url when set', () => {
    const cmd = v5BranchCreateCommand('feat_billing', 'main', {
      embedded: false,
      apiUrl: 'https://dblab.local:2345',
    })
    expect(cmd).not.toContain('--org')
    expect(cmd).not.toContain('--project')
    expect(cmd).not.toContain('--base-branch')
    expect(cmd).toContain("--engine-url 'https://dblab.local:2345'")
  })
})

describe('CreateBranchPage v5 gating', () => {
  it('renders modernized CreateBranchV5 with live --org/--project CLI when hasV5 is true', async () => {
    const api = makeApi()
    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/acme/acme-prod/instances/inst-1/branches/add']}>
          <Route path="/:org/:project/instances/:instanceId/branches/add">
            <CreateBranchPage
              instanceId="inst-1"
              api={api as never}
              routes={{ branch: (name) => `/branches/${name}` }}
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

    const surface = await screen.findByTestId('v5-create-branch-page')
    expect(surface).toBeTruthy()
    expect(surface.getAttribute('data-theme')).toBe('light')

    const input = screen.getByLabelText(/Branch name/i) as HTMLInputElement
    fireEvent.change(input, { target: { value: 'feat_billing' } })

    await waitFor(() => {
      const cliBlock = screen.getByTestId('v5-create-branch-cli')
      expect(cliBlock.textContent).toContain("npx pgai dblab branch create 'feat_billing'")
      expect(cliBlock.textContent).toContain("--org 'acme'")
      expect(cliBlock.textContent).toContain("--project 'acme-prod'")
      expect(cliBlock.textContent).toContain('\\\n  ')
    })

    expect(screen.queryByText('The same using CLI')).toBeNull()
  })

  it('keeps legacy CreateBranch UI unchanged when hasV5 is false', async () => {
    const api = makeApi()
    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/instances/inst-1/branches/add']}>
          <Route path="/instances/:instanceId/branches/add">
            <CreateBranchPage
              instanceId="inst-1"
              api={api as never}
              routes={{ branch: (name) => `/branches/${name}` }}
              elements={{ breadcrumbs: <div>Breadcrumbs</div> }}
              isPlatform
              hasV5={false}
            />
          </Route>
        </MemoryRouter>
      </ThemeProvider>,
    )

    expect(await screen.findByText('The same using CLI')).toBeTruthy()
    expect(screen.queryByTestId('v5-create-branch-page')).toBeNull()
  })
})
