import { describe, it, expect, vi, beforeEach } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'

const { request } = vi.hoisted(() => ({ request: vi.fn() }))

vi.mock('helpers/request', () => ({ request }))

import { latencyPill, normalizeLabel, relativeTime, sortTimeline, stableDsn } from 'App/Studio/lib/checkpoints'
import { CheckpointTimeline, RewindSummary } from 'App/Studio/panels/Checkpoints'
import { Studio } from 'App/Studio'

const json = (status: number, body: unknown, statusText = '') => new Response(JSON.stringify(body), { status, statusText })
const networkErr = () => new Response(null, { status: 500, statusText: 'Unknown error' })

const clone = { id: 'c1', status: { code: 'OK' }, db: { username: 'agent', host: 'db.internal', port: '6001', dbName: 'billing' } }
const cloneNoDb = { id: 'c2', status: { code: 'OK' }, db: { username: 'agent', host: 'db.internal', port: '6002' } }

const checkpoints = [
  { id: 'b', cloneId: 'c1', label: 'second', createdAt: '2026-11-25T10:05:00Z' },
  { id: 'a', cloneId: 'c1', label: 'first', createdAt: '2026-11-25T10:00:00Z' },
]

beforeEach(() => {
  request.mockReset()
})

describe('stableDsn', () => {
  it('uses the clone db.dbName when provided', () => {
    expect(stableDsn(clone)).toBe('postgresql://agent@db.internal:6001/billing')
  })

  it('falls back to postgres only when db.dbName is missing or empty', () => {
    expect(stableDsn(cloneNoDb)).toBe('postgresql://agent@db.internal:6002/postgres')
    expect(stableDsn({ ...clone, db: { ...clone.db, dbName: '   ' } })).toBe('postgresql://agent@db.internal:6001/postgres')
  })

  it('falls back to localhost, encodes the user, and allows an explicit database override', () => {
    expect(stableDsn({ ...clone, db: { username: 'a@b', host: '', port: '6000', dbName: 'ignored' } }, 'app')).toBe(
      'postgresql://a%40b@localhost:6000/app',
    )
  })
})

describe('checkpoint helpers', () => {
  it('sorts the timeline oldest first without mutating the input', () => {
    expect(sortTimeline(checkpoints).map((c) => c.id)).toEqual(['a', 'b'])
    expect(checkpoints[0].id).toBe('b')
  })

  it.each([
    [184, '184 ms', true],
    [999.4, '999 ms', true],
    [1000, '1.00 s', false],
    [2350, '2.35 s', false],
  ])('formats %f ms as %s', (ms, text, subSecond) => expect(latencyPill(ms)).toEqual({ text, subSecond }))

  it.each([
    [30, '30s ago'],
    [600, '10m ago'],
    [7200, '2h ago'],
    [86400 * 3, '3d ago'],
  ])('renders %i seconds as %s', (seconds, text) => {
    const now = Date.parse('2026-11-25T12:00:00Z')
    expect(relativeTime(new Date(now - seconds * 1000).toISOString(), now)).toBe(text)
  })

  it('normalizes labels', () => {
    expect(normalizeLabel('  before   migration ')).toBe('before migration')
    expect(normalizeLabel('x'.repeat(100))).toHaveLength(64)
  })
})

describe('CheckpointTimeline', () => {
  it('renders checkpoints in order and marks the head', () => {
    render(<CheckpointTimeline checkpoints={checkpoints} headId="a" busyId={null} onRewind={() => undefined} />)
    const items = screen.getAllByRole('listitem')
    expect(items[0]).toHaveTextContent('first')
    expect(items[0]).toHaveTextContent('current')
    expect(items[1]).not.toHaveTextContent('current')
  })

  it('rewinds to the clicked checkpoint and disables buttons while busy', () => {
    const onRewind = vi.fn()
    const { rerender } = render(<CheckpointTimeline checkpoints={checkpoints} headId="b" busyId={null} onRewind={onRewind} />)
    fireEvent.click(screen.getByRole('button', { name: 'Rewind to first' }))
    expect(onRewind).toHaveBeenCalledWith('a')

    rerender(<CheckpointTimeline checkpoints={checkpoints} headId="b" busyId="a" onRewind={onRewind} />)
    expect(screen.getByText('Rewinding…')).toBeInTheDocument()
    screen.getAllByRole('button').forEach((b) => expect(b).toBeDisabled())
  })

  it('shows an empty state', () => {
    render(<CheckpointTimeline checkpoints={[]} headId={null} busyId={null} onRewind={() => undefined} />)
    expect(screen.getByText(/No checkpoints yet/)).toBeInTheDocument()
  })
})

describe('RewindSummary', () => {
  const dsn = stableDsn(clone)

  it('confirms the preserved DSN with a sub-second pill', () => {
    render(<RewindSummary result={{ checkpointId: 'a', dsn, durationMs: 212 }} expectedDsn={dsn} />)
    expect(screen.getByTestId('rewind-latency')).toHaveTextContent('sub-second · 212 ms')
    expect(screen.getByTestId('rewind-dsn')).toHaveTextContent('DSN preserved')
    expect(screen.queryByText(/new DSN/)).toBeNull()
  })

  it('marks a slow rewind', () => {
    render(<RewindSummary result={{ checkpointId: 'a', dsn, durationMs: 1800 }} expectedDsn={dsn} />)
    expect(screen.getByTestId('rewind-latency')).toHaveTextContent('slow · 1.80 s')
  })

  it('treats equivalent libpq keyword DSN from engine rewind as DSN preserved (H6)', () => {
    const libpq = 'host=db.internal port=6001 dbname=billing user=agent'
    render(<RewindSummary result={{ checkpointId: 'a', dsn: libpq, durationMs: 140 }} expectedDsn={dsn} />)
    expect(screen.getByTestId('rewind-dsn')).toHaveTextContent('DSN preserved')
  })

  it('calls out a changed DSN and shows the new one', () => {
    const moved = 'postgresql://agent@db.internal:6009/billing'
    render(<RewindSummary result={{ checkpointId: 'a', dsn: moved, durationMs: 200 }} expectedDsn={dsn} />)
    expect(screen.getByTestId('rewind-dsn')).toHaveTextContent('DSN changed')
    expect(screen.getByText(moved)).toBeInTheDocument()
  })
})

describe('Checkpoints panel error handling and stale-response guard', () => {
  it.each([
    ['404', () => Promise.resolve(json(404, {})), '404'],
    ['500', () => Promise.resolve(json(500, { message: 'zfs rollback failed' })), 'zfs rollback failed'],
    ['504', () => Promise.resolve(new Response(null, { status: 504, statusText: 'Gateway Timeout' })), '504'],
    ['network failure', () => Promise.resolve(networkErr()), 'Network error'],
  ])('never fakes a live rewind on %s and updates source badge & error banner', async (_, rewindReply, expectedText) => {
    request.mockImplementation(async (path: string) => {
      if (path === '/status') return json(200, { engine: { version: 'v5.0.0' }, cloning: { clones: [clone] } })
      if (path === '/api/v5/capabilities') return json(200, { zfs: true })
      if (path === '/clone/c1/checkpoints') return json(501, {})
      if (path.endsWith('/rewind')) return rewindReply()
      return json(404, {})
    })

    render(
      <MemoryRouter initialEntries={['/studio/checkpoints']}>
        <Studio />
      </MemoryRouter>,
    )

    const cpCard = screen.getByRole('region', { name: 'Checkpoints' })
    await waitFor(() => expect(within(cpCard).getByText('demo data')).toBeInTheDocument())
    expect(screen.getAllByText('postgresql://agent@db.internal:6001/billing').length).toBeGreaterThan(0)

    fireEvent.click(within(cpCard).getByRole('button', { name: 'Rewind to before-migration' }))

    await waitFor(() => expect(within(cpCard).getByRole('alert')).toHaveTextContent(expectedText))
    expect(screen.queryByTestId('rewind-summary')).toBeNull()
    expect(within(cpCard).getByText('live')).toBeInTheDocument()
  })

  it('never fakes createCheckpoint success on error and updates source badge', async () => {
    request.mockImplementation(async (path: string) => {
      if (path === '/status') return json(200, { engine: { version: 'v5.0.0' }, cloning: { clones: [clone] } })
      if (path === '/api/v5/capabilities') return json(200, { zfs: true })
      if (path === '/clone/c1/checkpoints') return json(501, {})
      if (path === '/clone/c1/checkpoint') return json(504, {})
      return json(404, {})
    })

    render(
      <MemoryRouter initialEntries={['/studio/checkpoints']}>
        <Studio />
      </MemoryRouter>,
    )

    const cpCard = screen.getByRole('region', { name: 'Checkpoints' })
    await waitFor(() => expect(within(cpCard).getByText('demo data')).toBeInTheDocument())
    fireEvent.change(within(cpCard).getByLabelText('Checkpoint label'), { target: { value: 'after-seed' } })
    fireEvent.click(within(cpCard).getByRole('button', { name: 'Create checkpoint' }))

    await waitFor(() => expect(within(cpCard).getByRole('alert')).toHaveTextContent('504'))
    expect(within(cpCard).queryByText('after-seed')).toBeNull()
    expect(within(cpCard).getByText('live')).toBeInTheDocument()
  })

  it('ignores stale rewind responses when switching clones mid-rewind', async () => {
    let resolveRewind!: (res: Response) => void
    const rewindPromise = new Promise<Response>((resolve) => {
      resolveRewind = resolve
    })

    request.mockImplementation(async (path: string) => {
      if (path === '/status') return json(200, { engine: { version: 'v5.0.0' }, cloning: { clones: [clone, cloneNoDb] } })
      if (path === '/api/v5/capabilities') return json(200, { zfs: true })
      if (path === '/clone/c1/checkpoints') return json(200, checkpoints)
      if (path === '/clone/c2/checkpoints') return json(200, [{ id: 'c2-a', cloneId: 'c2', label: 'c2-init', createdAt: '2026-11-25T10:00:00Z' }])
      if (path === '/clone/c1/checkpoint/a/rewind') return rewindPromise
      return json(404, {})
    })

    render(
      <MemoryRouter initialEntries={['/studio/checkpoints']}>
        <Studio />
      </MemoryRouter>,
    )

    const cpCard = screen.getByRole('region', { name: 'Checkpoints' })
    await waitFor(() => expect(within(cpCard).getByRole('button', { name: 'Rewind to first' })).toBeInTheDocument())
    fireEvent.click(within(cpCard).getByRole('button', { name: 'Rewind to first' }))
    expect(within(cpCard).getByText('Rewinding…')).toBeInTheDocument()

    // Switch to clone c2 while clone c1's rewind is still in flight.
    fireEvent.change(within(cpCard).getByLabelText('Clone'), { target: { value: 'c2' } })
    await waitFor(() => expect(within(cpCard).getByText('c2-init')).toBeInTheDocument())

    // Now resolve the stale c1 rewind response.
    resolveRewind(json(200, { checkpointId: 'a', dsn: stableDsn(clone), durationMs: 120 }))
    await new Promise((r) => setTimeout(r, 20))

    expect(screen.queryByTestId('rewind-summary')).toBeNull()
    expect(screen.getAllByText('postgresql://agent@db.internal:6002/postgres').length).toBeGreaterThan(0)
  })
})
