import React from 'react'
import { describe, it, expect, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route } from 'react-router-dom'
import { ThemeProvider } from '@material-ui/core/styles'

import { theme } from '@postgres.ai/shared/styles/theme'
import {
  v5SnapshotCreateCommand,
  v5SnapshotDestroyCommand,
  v5SnapshotListCommand,
} from '@postgres.ai/shared/v5/lib/cli'

import { CreateSnapshotPage } from './index'

const makeMockInstance = (version: string) => ({
  id: 'inst-1',
  projectName: 'acme-prod',
  state: {
    engine: { version },
    cloning: {
      clones: [
        {
          id: 'clone-42',
          branch: 'main',
          status: { code: 'OK', message: 'Clone is ready' },
          snapshot: {
            id: 'dblab_pool/main@snap-1',
            createdAt: '2026-12-11T09:00:00Z',
            dataStateAt: '2026-12-11T09:00:00Z',
          },
        },
      ],
    },
  },
})

const makeApi = (version = '5.0.0') => ({
  getInstance: vi.fn().mockResolvedValue({ response: makeMockInstance(version), error: null }),
  createSnapshot: vi.fn().mockResolvedValue({
    response: { snapshotID: 'dblab_pool/main@snap-2' },
    error: null,
  }),
})

describe('v5 snapshot CLI command builders', () => {
  it('formats embedded snapshot commands with multi-line continuations and --org/--project', () => {
    const target = { embedded: true, org: 'acme', project: 'acme-prod' }

    const create = v5SnapshotCreateCommand('clone-42', target, 'before release')
    expect(create).toContain('\\\n  ')
    expect(create).toContain('npx pgai dblab snapshot create')
    expect(create).toContain("--clone 'clone-42'")
    expect(create).toContain("--message 'before release'")
    expect(create).toContain("--org 'acme'")
    expect(create).toContain("--project 'acme-prod'")

    const destroy = v5SnapshotDestroyCommand('dblab_pool/main@snap-2', target)
    expect(destroy).toContain("npx pgai dblab snapshot destroy 'dblab_pool/main@snap-2'")
    expect(destroy).toContain("--org 'acme'")
    expect(destroy).toContain("--project 'acme-prod'")

    const list = v5SnapshotListCommand('main', target)
    expect(list).toContain('npx pgai dblab snapshot list')
    expect(list).toContain("--branch 'main'")
    expect(list).toContain("--org 'acme'")
    expect(list).toContain("--project 'acme-prod'")
  })
})

describe('CreateSnapshotPage v5 gating', () => {
  it('renders modernized CreateSnapshotV5 with live --org/--project CLI when hasV5 is true', async () => {
    const api = makeApi('5.0.0')
    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/acme/acme-prod/instances/inst-1/snapshots/add?clone_id=clone-42']}>
          <Route path="/:org/:project/instances/:instanceId/snapshots/add">
            <CreateSnapshotPage
              instanceId="inst-1"
              api={api as never}
              routes={{ snapshot: (id) => `/snapshots/${id}` }}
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

    const surface = await screen.findByTestId('v5-create-snapshot-page')
    expect(surface).toBeTruthy()

    const msgInput = screen.getByLabelText(/Message/i) as HTMLInputElement
    fireEvent.change(msgInput, { target: { value: 'before release' } })

    await waitFor(() => {
      const cliBlock = screen.getByTestId('v5-create-snapshot-cli')
      expect(cliBlock.textContent).toContain('npx pgai dblab snapshot create')
      expect(cliBlock.textContent).toContain("--clone 'clone-42'")
      expect(cliBlock.textContent).toContain("--message 'before release'")
      expect(cliBlock.textContent).toContain("--org 'acme'")
      expect(cliBlock.textContent).toContain("--project 'acme-prod'")
      expect(cliBlock.textContent).toContain('\\\n  ')
    })

    expect(screen.queryByText('The same using CLI')).toBeNull()
  })

  it('keeps legacy CreateSnapshot UI unchanged on DBLab < 5.0', async () => {
    const api = makeApi('4.0.0')
    render(
      <ThemeProvider theme={theme}>
        <MemoryRouter initialEntries={['/instances/inst-1/snapshots/add']}>
          <Route path="/instances/:instanceId/snapshots/add">
            <CreateSnapshotPage
              instanceId="inst-1"
              api={api as never}
              routes={{ snapshot: (id) => `/snapshots/${id}` }}
              elements={{ breadcrumbs: <div>Breadcrumbs</div> }}
              isPlatform
              hasV5={false}
            />
          </Route>
        </MemoryRouter>
      </ThemeProvider>,
    )

    expect(await screen.findByText('The same using CLI')).toBeTruthy()
    expect(screen.queryByTestId('v5-create-snapshot-page')).toBeNull()
  })
})
