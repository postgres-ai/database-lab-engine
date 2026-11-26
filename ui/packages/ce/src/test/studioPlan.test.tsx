import { describe, it, expect, vi, beforeEach } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'

const { copyMock, request } = vi.hoisted(() => ({ copyMock: vi.fn(), request: vi.fn() }))

vi.mock('copy-to-clipboard', () => ({ default: copyMock }))
vi.mock('helpers/request', () => ({ request }))

import {
  buildFlamegraph,
  buildPgprismPayload,
  classifyHotspot,
  exclusiveBreakdown,
  formatBlocks,
  ioBlocks,
  parsePlan,
  PGPRISM_URL,
  planToText,
  RawExplain,
  touchedBlocks,
} from 'App/Studio/lib/plan'
import { Breakdown, Flamegraph, PlanTotals, PlanTree } from 'App/Studio/panels/Plan/PlanViews'
import { Studio } from 'App/Studio'
import { explain } from 'api/v5/demo'

const PLAN: RawExplain = {
  'Planning Time': 0.2,
  'Execution Time': 30,
  Plan: {
    'Node Type': 'Nested Loop',
    'Join Type': 'Inner',
    'Actual Total Time': 30,
    'Actual Loops': 1,
    'Actual Rows': 10,
    'Shared Hit Blocks': 1000,
    'Shared Read Blocks': 200,
    'Shared Dirtied Blocks': 4,
    Plans: [
      { 'Node Type': 'Seq Scan', 'Relation Name': 'a', 'Actual Total Time': 5, 'Actual Loops': 1, 'Shared Hit Blocks': 100, 'Shared Read Blocks': 200 },
      {
        'Node Type': 'Index Scan', 'Relation Name': 'b', 'Index Name': 'b_pkey', 'Index Cond': '(id = a.b_id)',
        'Actual Total Time': 2, 'Actual Loops': 10, 'Shared Hit Blocks': 850, 'Shared Dirtied Blocks': 4,
      },
    ],
  },
}

describe('parsePlan', () => {
  const summary = parsePlan([PLAN])
  const [root, scan, index] = summary.nodes

  it('multiplies per-loop time by loops and derives exclusive time', () => {
    expect(index.totalTimeMs).toBe(20)
    expect(scan.exclusiveTimeMs).toBe(5)
    expect(root.exclusiveTimeMs).toBe(5)
  })

  it('derives exclusive buffers by subtracting children', () => {
    expect(root.exclusiveBuffers).toEqual({ sharedHit: 50, sharedRead: 0, sharedDirtied: 0, sharedWritten: 0, tempRead: 0, tempWritten: 0 })
    expect(scan.exclusiveBuffers.sharedRead).toBe(200)
  })

  it('clamps exclusive values at zero when children report more than the parent', () => {
    const odd = parsePlan({ Plan: { 'Node Type': 'Gather', 'Actual Total Time': 1, 'Shared Hit Blocks': 1, Plans: [PLAN.Plan] } })
    expect(odd.root.exclusiveTimeMs).toBe(0)
    expect(odd.root.exclusiveBuffers.sharedHit).toBe(0)
  })

  it('flags buffer hotspots by share of touched pages', () => {
    expect(index.hotspot).toBe('critical')
    expect(scan.hotspot).toBe('warm')
    expect(root.hotspot).toBeNull()
  })

  it('builds readable labels and keeps the condition as detail', () => {
    expect(root.label).toBe('Nested Loop')
    expect(index.label).toBe('Index Scan using b_pkey on b')
    expect(index.detail).toBe('(id = a.b_id)')
  })

  it.each([
    ['Hash Join', 'Left', 'Hash Left Join'],
    ['Nested Loop', 'Anti', 'Nested Loop Anti Join'],
    ['Merge Join', 'Inner', 'Merge Join'],
  ])('labels %s with join type %s as %s', (nodeType, joinType, label) => {
    expect(parsePlan({ Plan: { 'Node Type': nodeType, 'Join Type': joinType } }).root.label).toBe(label)
  })

  it('rejects input without a Plan object', () => {
    expect(() => parsePlan([] as unknown as RawExplain[])).toThrow(/Plan/)
  })
})

describe('buffer helpers', () => {
  it.each([
    [0, '0 B'],
    [1, '8.0 KiB'],
    [128, '1.0 MiB'],
    [131072, '1.0 GiB'],
  ])('formats %i blocks as %s', (blocks, text) => expect(formatBlocks(blocks)).toBe(text))

  it('separates touched pages from io pages', () => {
    const b = { sharedHit: 10, sharedRead: 5, sharedDirtied: 1, sharedWritten: 0, tempRead: 2, tempWritten: 3 }
    expect(touchedBlocks(b)).toBe(20)
    expect(ioBlocks(b)).toBe(10)
  })

  it('returns no hotspot for a plan that touched nothing', () => {
    const zero = { sharedHit: 0, sharedRead: 0, sharedDirtied: 0, sharedWritten: 0, tempRead: 0, tempWritten: 0 }
    expect(classifyHotspot(zero, zero)).toBeNull()
  })
})

describe('buildFlamegraph', () => {
  const summary = parsePlan(PLAN)

  it('spans the root over the full width and splits children by buffers', () => {
    const bars = buildFlamegraph(summary.root, 'buffers')
    expect(bars[0]).toMatchObject({ start: 0, width: 1, depth: 0 })
    expect(bars[1].width).toBeCloseTo(300 / 1200)
    expect(bars[2].start).toBeCloseTo(300 / 1200)
    expect(bars[2].width).toBeCloseTo(850 / 1200)
  })

  it('scales children down when their time exceeds the parent', () => {
    const bars = buildFlamegraph(parsePlan({ Plan: { 'Node Type': 'Gather', 'Actual Total Time': 1, Plans: [PLAN.Plan] } }).root, 'time')
    const child = bars.find((b) => b.depth === 1)
    expect(child?.width).toBe(1)
  })

  it('splits by time when asked', () => {
    const bars = buildFlamegraph(summary.root, 'time')
    expect(bars[1].width).toBeCloseTo(5 / 30)
    expect(bars[2].width).toBeCloseTo(20 / 30)
  })
})

describe('exclusiveBreakdown and planToText', () => {
  const summary = parsePlan(PLAN)

  it('ranks nodes by exclusive buffers first', () => {
    const rows = exclusiveBreakdown(summary)
    expect(rows.map((r) => r.node.nodeType)).toEqual(['Index Scan', 'Seq Scan', 'Nested Loop'])
    expect(rows.reduce((acc, r) => acc + r.bufferShare, 0)).toBeCloseTo(1)
  })

  it('renders an EXPLAIN-like text plan with buffers', () => {
    const text = planToText(summary)
    expect(text).toContain('Nested Loop (total time=30.000 ms rows=10 loops=1)')
    expect(text).toContain('\n  ->  Index Scan using b_pkey on b')
    expect(text).toContain('\n        Cond/Filter: (id = a.b_id)')
    expect(text).toContain('Buffers: shared hit=1000 read=200 dirtied=4')
    expect(text).toMatch(/Execution Time: 30\.000 ms$/)
  })
})

describe('plan views', () => {
  const summary = parsePlan(PLAN)

  it('renders the tree with hotspot pills and buffer columns', () => {
    render(<PlanTree summary={summary} selectedId={null} onSelect={() => undefined} />)
    expect(screen.getByTestId('hotspot-0.1')).toHaveTextContent('critical')
    expect(screen.getByTestId('hotspot-0.0')).toHaveTextContent('warm')
    expect(within(screen.getByTestId('plan-node-0.0')).getByText('200')).toBeInTheDocument()
  })

  it('switches the flamegraph metric', () => {
    render(<Flamegraph summary={summary} onSelect={() => undefined} />)
    expect(screen.getByRole('img', { name: 'flamegraph by buffers' })).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Time' }))
    expect(screen.getByRole('img', { name: 'flamegraph by time' })).toBeInTheDocument()
    expect(screen.getByTestId('flame-0.1').style.width).toBe(`${(20 / 30) * 100}%`)
  })

  it('shows breakdown rows and io totals', () => {
    render(
      <>
        <Breakdown summary={summary} />
        <PlanTotals summary={summary} />
      </>,
    )
    expect(screen.getByTestId('breakdown-0.1')).toHaveTextContent('6.6 MiB')
    expect(screen.getByTestId('io-total')).toHaveTextContent('1.6 MiB')
  })

  it('shows reads on the cold demo pass and only hits on the warm one', () => {
    const [cold, warm] = explain('both').passes.map((p) => parsePlan(p.plan))
    expect(cold.totalBuffers.sharedRead).toBeGreaterThan(0)
    expect(warm.totalBuffers.sharedRead).toBe(0)
    expect(warm.executionTimeMs).toBeLessThan(cold.executionTimeMs)
  })
})

describe('pgprism.dev handoff', () => {
  beforeEach(() => {
    copyMock.mockReset()
    request.mockReset()
  })

  it('builds a pgprism.dev payload with formatted EXPLAIN JSON', () => {
    const payload = buildPgprismPayload([PLAN], '  select 1;  ')
    expect(payload.url).toBe(PGPRISM_URL)
    expect(payload.url).toBe('https://pgprism.dev')
    expect(payload.query).toBe('select 1;')
    expect(JSON.parse(payload.planJson)).toEqual([PLAN])
  })

  it('renders an Open in pgprism.dev link with Console subtitle and copies EXPLAIN JSON on click', async () => {
    request.mockImplementation((path: string) => {
      if (path === '/status') return Promise.resolve(new Response(null, { status: 501 }))
      return Promise.resolve(new Response(null, { status: 501 }))
    })

    render(
      <MemoryRouter initialEntries={['/studio/plan']}>
        <Studio />
      </MemoryRouter>,
    )

    // Switch to Demo Mode so Explain runs locally against the demo buffers-first plan.
    fireEvent.click(await screen.findByRole('button', { name: /demo mode/i }))
    fireEvent.click(screen.getByRole('button', { name: /^explain$/i }))

    const planCard = await screen.findByRole('region', { name: 'Plan' })
    const link = within(planCard).getByTestId('open-pgprism-link')
    expect(link).toHaveAttribute('href', 'https://pgprism.dev')
    expect(link).toHaveAttribute('target', '_blank')
    expect(link).toHaveAttribute('rel', 'noopener noreferrer')
    expect(link).toHaveTextContent(/Open in pgprism\.dev/i)
    expect(within(planCard).getByText(/Console \/ pgprism\.dev/i)).toBeInTheDocument()

    // Local offline plan tree + flamegraph remain rendered alongside the pgprism.dev handoff.
    expect(screen.getByRole('table', { name: 'plan tree' })).toBeInTheDocument()
    expect(screen.getByRole('img', { name: 'flamegraph by buffers' })).toBeInTheDocument()

    fireEvent.click(link)
    await waitFor(() => expect(copyMock).toHaveBeenCalledTimes(1))
    const copied = JSON.parse(copyMock.mock.calls[0][0] as string)
    expect(Array.isArray(copied)).toBe(true)
    expect(copied[0]).toHaveProperty('Plan')
    expect(link).toHaveTextContent(/Copied · pgprism\.dev/i)
  })
})
