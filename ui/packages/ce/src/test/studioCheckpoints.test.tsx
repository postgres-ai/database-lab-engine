import { describe, it, expect, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'

import { latencyPill, normalizeLabel, relativeTime, sortTimeline, stableDsn } from 'App/Studio/lib/checkpoints'
import { CheckpointTimeline, RewindSummary } from 'App/Studio/panels/Checkpoints'

const clone = { id: 'c1', status: { code: 'OK' }, db: { username: 'agent', host: 'db.internal', port: '6001' } }

const checkpoints = [
  { id: 'b', cloneId: 'c1', label: 'second', createdAt: '2026-11-25T10:05:00Z' },
  { id: 'a', cloneId: 'c1', label: 'first', createdAt: '2026-11-25T10:00:00Z' },
]

describe('stableDsn', () => {
  it('builds a password-free DSN from the clone endpoint', () => {
    expect(stableDsn(clone)).toBe('postgresql://agent@db.internal:6001/postgres')
  })

  it('falls back to localhost and encodes the user', () => {
    expect(stableDsn({ ...clone, db: { username: 'a@b', host: '', port: '6000' } }, 'app')).toBe('postgresql://a%40b@localhost:6000/app')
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

  it('calls out a changed DSN and shows the new one', () => {
    const moved = 'postgresql://agent@db.internal:6009/postgres'
    render(<RewindSummary result={{ checkpointId: 'a', dsn: moved, durationMs: 200 }} expectedDsn={dsn} />)
    expect(screen.getByTestId('rewind-dsn')).toHaveTextContent('DSN changed')
    expect(screen.getByText(moved)).toBeInTheDocument()
  })
})
