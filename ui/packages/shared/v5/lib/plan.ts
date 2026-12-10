// buffers-first model of a postgres EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) plan.
// postgres reports per-loop timings and buffers that already include every child, so
// exclusive values are derived here by subtracting the children.

export type RawPlanNode = {
  'Node Type': string
  'Relation Name'?: string
  'Index Name'?: string
  'Join Type'?: string
  'Actual Total Time'?: number
  'Actual Loops'?: number
  'Actual Rows'?: number
  'Plan Rows'?: number
  'Shared Hit Blocks'?: number
  'Shared Read Blocks'?: number
  'Shared Dirtied Blocks'?: number
  'Shared Written Blocks'?: number
  'Temp Read Blocks'?: number
  'Temp Written Blocks'?: number
  Filter?: string
  'Index Cond'?: string
  'Hash Cond'?: string
  Plans?: RawPlanNode[]
}

export type RawExplain = { Plan: RawPlanNode; 'Planning Time'?: number; 'Execution Time'?: number }

export type Buffers = {
  sharedHit: number
  sharedRead: number
  sharedDirtied: number
  sharedWritten: number
  tempRead: number
  tempWritten: number
}

export type Hotspot = 'critical' | 'warm' | null

export type PlanNode = {
  id: string
  depth: number
  nodeType: string
  label: string
  detail: string | null
  loops: number
  rows: number
  planRows: number
  totalTimeMs: number
  exclusiveTimeMs: number
  buffers: Buffers
  exclusiveBuffers: Buffers
  hotspot: Hotspot
  children: PlanNode[]
}

export type PlanSummary = {
  root: PlanNode
  nodes: PlanNode[]
  planningTimeMs: number
  executionTimeMs: number
  totalBuffers: Buffers
}

export const BLOCK_SIZE_BYTES = 8192

export const PGPRISM_URL = 'https://pgprism.dev'

export type PgprismPayload = {
  query: string
  planJson: string
  url: string
}

// buildPgprismPayload prepares EXPLAIN JSON and SQL text for handoff to pgprism.dev.
export const buildPgprismPayload = (plan: RawExplain | RawExplain[], query = ''): PgprismPayload => ({
  query: query.trim(),
  planJson: JSON.stringify(plan, null, 2),
  url: PGPRISM_URL,
})

const CRITICAL_SHARE = 0.5
const WARM_SHARE = 0.2

const emptyBuffers = (): Buffers => ({
  sharedHit: 0,
  sharedRead: 0,
  sharedDirtied: 0,
  sharedWritten: 0,
  tempRead: 0,
  tempWritten: 0,
})

const readBuffers = (raw: RawPlanNode): Buffers => ({
  sharedHit: raw['Shared Hit Blocks'] ?? 0,
  sharedRead: raw['Shared Read Blocks'] ?? 0,
  sharedDirtied: raw['Shared Dirtied Blocks'] ?? 0,
  sharedWritten: raw['Shared Written Blocks'] ?? 0,
  tempRead: raw['Temp Read Blocks'] ?? 0,
  tempWritten: raw['Temp Written Blocks'] ?? 0,
})

const BUFFER_KEYS = Object.keys(emptyBuffers()) as (keyof Buffers)[]

export const subtractBuffers = (total: Buffers, parts: Buffers[]): Buffers => {
  const result = { ...total }
  BUFFER_KEYS.forEach((key) => {
    const sum = parts.reduce((acc, part) => acc + part[key], 0)
    result[key] = Math.max(0, total[key] - sum)
  })
  return result
}

// touchedBlocks is the buffers-first weight of a node: every page it had to look at.
export const touchedBlocks = (b: Buffers) => b.sharedHit + b.sharedRead + b.tempRead + b.tempWritten

// ioBlocks is the expensive subset: pages that missed the buffer pool or spilled to disk.
export const ioBlocks = (b: Buffers) => b.sharedRead + b.tempRead + b.tempWritten

export const formatBlocks = (blocks: number) => {
  const bytes = blocks * BLOCK_SIZE_BYTES
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let value = bytes
  let unit = 0
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024
    unit++
  }
  const digits = value >= 100 || unit === 0 ? 0 : 1
  return `${value.toFixed(digits)} ${units[unit]}`
}

export const formatBytes = (bytes: number) => {
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let value = Math.max(0, bytes)
  let unit = 0
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024
    unit++
  }
  const digits = value >= 100 || unit === 0 ? 0 : 1
  return `${value.toFixed(digits)} ${units[unit]}`
}

export const formatMs = (ms: number) => {
  if (ms >= 1000) return `${(ms / 1000).toFixed(2)} s`
  if (ms >= 10) return `${ms.toFixed(1)} ms`
  return `${ms.toFixed(3)} ms`
}

// joinName follows EXPLAIN's text format: inner joins stay bare, others read "Hash Left Join".
const joinName = (nodeType: string, joinType?: string) => {
  if (!joinType || joinType === 'Inner') return nodeType
  if (nodeType.endsWith(' Join')) return nodeType.replace(/ Join$/, ` ${joinType} Join`)
  return `${nodeType} ${joinType} Join`
}

const nodeLabel = (raw: RawPlanNode) => {
  const parts = [joinName(raw['Node Type'], raw['Join Type'])]
  if (raw['Index Name']) parts.push(`using ${raw['Index Name']}`)
  if (raw['Relation Name']) parts.push(`on ${raw['Relation Name']}`)
  return parts.join(' ')
}

const nodeDetail = (raw: RawPlanNode) => raw['Index Cond'] ?? raw['Hash Cond'] ?? raw.Filter ?? null

const buildNode = (raw: RawPlanNode, depth: number, path: string): PlanNode => {
  const loops = raw['Actual Loops'] ?? 1
  const children = (raw.Plans ?? []).map((child, i) => buildNode(child, depth + 1, `${path}.${i}`))
  const totalTimeMs = (raw['Actual Total Time'] ?? 0) * loops
  const childTime = children.reduce((acc, child) => acc + child.totalTimeMs, 0)
  const buffers = readBuffers(raw)

  return {
    id: path,
    depth,
    nodeType: raw['Node Type'],
    label: nodeLabel(raw),
    detail: nodeDetail(raw),
    loops,
    rows: raw['Actual Rows'] ?? 0,
    planRows: raw['Plan Rows'] ?? 0,
    totalTimeMs,
    exclusiveTimeMs: Math.max(0, totalTimeMs - childTime),
    buffers,
    exclusiveBuffers: subtractBuffers(buffers, children.map((c) => c.buffers)),
    hotspot: null,
    children,
  }
}

export const flattenPlan = (root: PlanNode): PlanNode[] => [root, ...root.children.flatMap(flattenPlan)]

export const classifyHotspot = (exclusive: Buffers, total: Buffers): Hotspot => {
  const totalWeight = touchedBlocks(total)
  if (totalWeight === 0) return null
  const share = touchedBlocks(exclusive) / totalWeight
  if (share >= CRITICAL_SHARE) return 'critical'
  if (share >= WARM_SHARE) return 'warm'
  return null
}

export const parsePlan = (input: RawExplain | RawExplain[]): PlanSummary => {
  const explain = Array.isArray(input) ? input[0] : input
  if (!explain?.Plan) throw new Error('plan JSON must contain a "Plan" object')

  const root = buildNode(explain.Plan, 0, '0')
  const nodes = flattenPlan(root)
  nodes.forEach((node) => {
    node.hotspot = classifyHotspot(node.exclusiveBuffers, root.buffers)
  })

  return {
    root,
    nodes,
    planningTimeMs: explain['Planning Time'] ?? 0,
    executionTimeMs: explain['Execution Time'] ?? root.totalTimeMs,
    totalBuffers: root.buffers,
  }
}

export type FlameMetric = 'time' | 'buffers'

export type FlameBar = { node: PlanNode; depth: number; start: number; width: number }

const metricValue = (node: PlanNode, metric: FlameMetric) =>
  metric === 'time' ? node.totalTimeMs : touchedBlocks(node.buffers)

// buildFlamegraph lays the plan out as an icicle chart: every bar spans [start, start+width) in 0..1.
export const buildFlamegraph = (root: PlanNode, metric: FlameMetric): FlameBar[] => {
  const bars: FlameBar[] = []

  const place = (node: PlanNode, start: number, width: number) => {
    bars.push({ node, depth: node.depth, start, width })
    const own = metricValue(node, metric)
    const childSum = node.children.reduce((acc, child) => acc + metricValue(child, metric), 0)
    if (childSum === 0) return
    const scale = width / Math.max(own, childSum)
    let cursor = start
    node.children.forEach((child) => {
      const childWidth = metricValue(child, metric) * scale
      place(child, cursor, childWidth)
      cursor += childWidth
    })
  }

  place(root, 0, metricValue(root, metric) > 0 ? 1 : 0)
  return bars
}

export type BreakdownRow = { node: PlanNode; timeShare: number; bufferShare: number }

export const exclusiveBreakdown = (summary: PlanSummary, limit = 8): BreakdownRow[] => {
  const totalTime = summary.nodes.reduce((acc, n) => acc + n.exclusiveTimeMs, 0)
  const totalBlocks = summary.nodes.reduce((acc, n) => acc + touchedBlocks(n.exclusiveBuffers), 0)
  return summary.nodes
    .map((node) => ({
      node,
      timeShare: totalTime ? node.exclusiveTimeMs / totalTime : 0,
      bufferShare: totalBlocks ? touchedBlocks(node.exclusiveBuffers) / totalBlocks : 0,
    }))
    .sort((a, b) => b.bufferShare - a.bufferShare || b.timeShare - a.timeShare)
    .slice(0, limit)
}

const bufferLine = (b: Buffers) => {
  const shared = [
    b.sharedHit && `hit=${b.sharedHit}`,
    b.sharedRead && `read=${b.sharedRead}`,
    b.sharedDirtied && `dirtied=${b.sharedDirtied}`,
    b.sharedWritten && `written=${b.sharedWritten}`,
  ].filter(Boolean)
  const temp = [b.tempRead && `read=${b.tempRead}`, b.tempWritten && `written=${b.tempWritten}`].filter(Boolean)
  const parts = [shared.length && `shared ${shared.join(' ')}`, temp.length && `temp ${temp.join(' ')}`].filter(Boolean)
  return parts.length ? `Buffers: ${parts.join(', ')}` : null
}

const INDENT = 6

// planToText renders the tree in the shape of EXPLAIN's text format so it can be pasted anywhere.
export const planToText = (summary: PlanSummary) => {
  const lines: string[] = []
  const walk = (node: PlanNode) => {
    const pad = node.depth === 0 ? '' : `${' '.repeat(INDENT * (node.depth - 1))}  ->  `
    const body = ' '.repeat(INDENT * node.depth + 2)
    lines.push(`${pad}${node.label} (total time=${node.totalTimeMs.toFixed(3)} ms rows=${node.rows} loops=${node.loops})`)
    if (node.detail) lines.push(`${body}Cond/Filter: ${node.detail}`)
    const buffers = bufferLine(node.buffers)
    if (buffers) lines.push(`${body}${buffers}`)
    node.children.forEach(walk)
  }
  walk(summary.root)
  lines.push(`Planning Time: ${summary.planningTimeMs.toFixed(3)} ms`)
  lines.push(`Execution Time: ${summary.executionTimeMs.toFixed(3)} ms`)
  return lines.join('\n')
}
