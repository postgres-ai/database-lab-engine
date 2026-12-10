import React, { useState } from 'react'
import cn from 'classnames'

import {
  buildFlamegraph,
  exclusiveBreakdown,
  FlameMetric,
  formatBlocks,
  formatMs,
  ioBlocks,
  PlanNode,
  PlanSummary,
  touchedBlocks,
} from '@postgres.ai/shared/v5/lib/plan'

import { Pill, Segmented } from '../../components'
import styles from '../../styles.module.scss'
import local from './Plan.module.scss'

const BufferCells = ({ node }: { node: PlanNode }) => {
  const b = node.buffers
  return (
    <>
      <td className={cn(styles.num, styles.right)}>{b.sharedHit.toLocaleString()}</td>
      <td className={cn(styles.num, styles.right, b.sharedRead > 0 && local.read)}>{b.sharedRead.toLocaleString()}</td>
      <td className={cn(styles.num, styles.right, b.sharedDirtied > 0 && local.dirtied)}>{b.sharedDirtied.toLocaleString()}</td>
      <td className={cn(styles.num, styles.right, b.tempRead + b.tempWritten > 0 && local.temp)}>
        {(b.tempRead + b.tempWritten).toLocaleString()}
      </td>
    </>
  )
}

const HotspotPill = ({ node }: { node: PlanNode }) => {
  if (!node.hotspot) return null
  const share = formatBlocks(touchedBlocks(node.exclusiveBuffers))
  return (
    <Pill tone={node.hotspot === 'critical' ? 'bad' : 'warn'} testId={`hotspot-${node.id}`}>
      {node.hotspot} · {share}
    </Pill>
  )
}

const rowEstimateOff = (node: PlanNode) =>
  node.planRows > 0 && (node.rows / node.planRows > 10 || node.planRows / Math.max(1, node.rows) > 10)

export const PlanTree = ({
  summary,
  selectedId,
  onSelect,
}: {
  summary: PlanSummary
  selectedId: string | null
  onSelect: (id: string) => void
}) => (
  <div className={local.treeWrap}>
    <table className={cn(styles.table, local.tree)} aria-label="plan tree">
      <thead>
        <tr>
          <th>Node</th>
          <th className={styles.right}>Hit</th>
          <th className={styles.right}>Read</th>
          <th className={styles.right}>Dirtied</th>
          <th className={styles.right}>Temp</th>
          <th className={styles.right}>Self time</th>
          <th className={styles.right}>Rows</th>
        </tr>
      </thead>
      <tbody>
        {summary.nodes.map((node) => (
          <tr
            key={node.id}
            className={cn(node.id === selectedId && local.selected, node.hotspot && local[node.hotspot])}
            onClick={() => onSelect(node.id)}
            data-testid={`plan-node-${node.id}`}
          >
            <td>
              <div className={local.nodeCell} style={{ paddingLeft: node.depth * 16 }}>
                {node.depth > 0 && <span className={local.arrow}>↳</span>}
                <span className={local.nodeLabel}>{node.label}</span>
                <HotspotPill node={node} />
              </div>
              {node.detail && (
                <div className={cn(styles.muted, styles.num, local.detail)} style={{ paddingLeft: node.depth * 16 + 18 }}>
                  {node.detail}
                </div>
              )}
            </td>
            <BufferCells node={node} />
            <td className={cn(styles.num, styles.right)}>{formatMs(node.exclusiveTimeMs)}</td>
            <td className={cn(styles.num, styles.right, rowEstimateOff(node) && local.estimateOff)} title={`planned ${node.planRows}`}>
              {node.rows.toLocaleString()}
              {node.loops > 1 && <span className={styles.muted}> ×{node.loops.toLocaleString()}</span>}
            </td>
          </tr>
        ))}
      </tbody>
    </table>
  </div>
)

const METRICS: { value: FlameMetric; label: string }[] = [
  { value: 'buffers', label: 'Buffers' },
  { value: 'time', label: 'Time' },
]

export const Flamegraph = ({ summary, onSelect }: { summary: PlanSummary; onSelect: (id: string) => void }) => {
  const [metric, setMetric] = useState<FlameMetric>('buffers')
  const bars = buildFlamegraph(summary.root, metric)
  const depth = Math.max(...bars.map((b) => b.depth)) + 1

  return (
    <div className={styles.stack}>
      <div className={styles.row}>
        <span className={styles.eyebrow}>Flamegraph · inclusive {metric}</span>
        <div className={styles.spacer} />
        <Segmented label="Flamegraph metric" value={metric} options={METRICS} onChange={setMetric} />
      </div>
      <div className={local.flame} style={{ height: depth * 26 }} role="img" aria-label={`flamegraph by ${metric}`}>
        {bars.map((bar) => (
          <button
            type="button"
            key={bar.node.id}
            className={cn(local.flameBar, bar.node.hotspot && local[bar.node.hotspot])}
            style={{ left: `${bar.start * 100}%`, width: `${bar.width * 100}%`, top: bar.depth * 26 }}
            title={`${bar.node.label}: ${metric === 'time' ? formatMs(bar.node.totalTimeMs) : formatBlocks(touchedBlocks(bar.node.buffers))}`}
            onClick={() => onSelect(bar.node.id)}
            data-testid={`flame-${bar.node.id}`}
          >
            {bar.width > 0.08 ? bar.node.nodeType : ''}
          </button>
        ))}
      </div>
    </div>
  )
}

export const Breakdown = ({ summary }: { summary: PlanSummary }) => (
  <div className={styles.stack}>
    <span className={styles.eyebrow}>Exclusive breakdown</span>
    {exclusiveBreakdown(summary).map(({ node, bufferShare, timeShare }) => (
      <div key={node.id} className={local.breakdownRow} data-testid={`breakdown-${node.id}`}>
        <span className={local.breakdownLabel} title={node.label}>
          {node.label}
        </span>
        <div className={local.bars}>
          <span className={local.bufferBar} style={{ width: `${bufferShare * 100}%` }} />
          <span className={local.timeBar} style={{ width: `${timeShare * 100}%` }} />
        </div>
        <span className={cn(styles.num, styles.right)}>{formatBlocks(touchedBlocks(node.exclusiveBuffers))}</span>
        <span className={cn(styles.num, styles.right, styles.muted)}>{formatMs(node.exclusiveTimeMs)}</span>
      </div>
    ))}
    <div className={cn(styles.row, styles.muted)}>
      <span className={local.legendBuffer} /> buffers <span className={local.legendTime} /> time
    </div>
  </div>
)

export const PlanTotals = ({ summary }: { summary: PlanSummary }) => {
  const t = summary.totalBuffers
  return (
    <div className={styles.row} aria-label="plan totals">
      <Pill tone="neutral" plain>
        exec <span className={styles.num}>{formatMs(summary.executionTimeMs)}</span>
      </Pill>
      <Pill tone="neutral" plain>
        touched <span className={styles.num}>{formatBlocks(touchedBlocks(t))}</span>
      </Pill>
      <Pill tone={ioBlocks(t) > 0 ? 'warn' : 'ok'} plain testId="io-total">
        io <span className={styles.num}>{formatBlocks(ioBlocks(t))}</span>
      </Pill>
      {t.sharedDirtied > 0 && (
        <Pill tone="warn" plain>
          dirtied <span className={styles.num}>{formatBlocks(t.sharedDirtied)}</span>
        </Pill>
      )}
      {t.tempRead + t.tempWritten > 0 && (
        <Pill tone="bad" plain>
          temp spill <span className={styles.num}>{formatBlocks(t.tempRead + t.tempWritten)}</span>
        </Pill>
      )}
    </div>
  )
}
