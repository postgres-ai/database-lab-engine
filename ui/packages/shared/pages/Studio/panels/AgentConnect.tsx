import React, { useState } from 'react'

import { stableDsn } from '@postgres.ai/shared/v5/lib/checkpoints'
import {
  McpClient,
  mcpSnippet,
  McpSurface,
  quickCommands,
  worktreeCommands,
} from '@postgres.ai/shared/v5/lib/mcp'

import { Card, CodeBlock, CopyButton, Pill, Segmented, SourceBadge } from '../components'
import { useStudio } from '../context'
import styles from '../styles.module.scss'

const CLIENTS: { value: McpClient; label: string }[] = [
  { value: 'claude', label: 'Claude Code' },
  { value: 'cursor', label: 'Cursor' },
  { value: 'codex', label: 'Codex' },
  { value: 'antigravity', label: 'Antigravity' },
]

const SURFACES: { value: McpSurface; label: string }[] = [
  { value: 'all', label: '--surface all' },
  { value: 'dblab', label: '--surface dblab' },
]

export const AgentConnect = () => {
  const { status, clones, apiUrl, embedded, project } = useStudio()
  const [client, setClient] = useState<McpClient>('claude')
  const [surface, setSurface] = useState<McpSurface>('all')
  const [wtBranch, setWtBranch] = useState('feat/my-task')
  const [wtCloneId, setWtCloneId] = useState('wt-feat-my-task')

  const snippet = mcpSnippet(client, { apiUrl, surface, embedded, project })
  const capabilities = status?.data?.capabilities ?? []

  return (
    <div className={styles.split}>
      <div className={styles.stack}>
        <Card
          eyebrow="Agent Connect · MCP"
          title="Connect an agent over MCP"
          description="Paste into your agent config. The token stays a placeholder: keep secrets in your shell or secret store."
          actions={<Segmented label="MCP surface" value={surface} options={SURFACES} onChange={setSurface} />}
        >
          <div className={styles.row}>
            <Segmented label="MCP client" value={client} options={CLIENTS} onChange={setClient} />
          </div>
          <CodeBlock title={`${snippet.title} · ${snippet.file}`} code={snippet.body} />
        </Card>

        <Card
          eyebrow="Git Worktree Binding"
          title="Bind a git worktree to an isolated clone"
          description="Give every parallel coding agent its own git worktree and thin Postgres clone."
        >
          <div className={styles.row}>
            <label className={styles.label} style={{ flex: 1 }}>
              Branch name
              <input
                className={styles.input}
                aria-label="Worktree branch name"
                value={wtBranch}
                onChange={(e) => setWtBranch(e.target.value)}
                placeholder="feat/my-task"
              />
            </label>
            <label className={styles.label} style={{ flex: 1 }}>
              Clone ID
              <input
                className={styles.input}
                aria-label="Worktree clone ID"
                value={wtCloneId}
                onChange={(e) => setWtCloneId(e.target.value)}
                placeholder="wt-feat-my-task"
              />
            </label>
          </div>
          <table className={styles.table}>
            <tbody>
              {worktreeCommands(wtBranch || 'feat/my-task', wtCloneId || 'wt-feat-my-task', { embedded, project }).map((c) => (
                <tr key={c.label}>
                  <td className={styles.muted}>{c.label}</td>
                  <td>
                    <code className={styles.num}>{c.command}</code>
                  </td>
                  <td className={styles.right}>
                    <span className={styles.copyGroup}>
                      <CopyButton text={c.command} />
                    </span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </Card>

        <Card title="Capabilities" actions={status && <SourceBadge source={status.source} />}>
          <div className={styles.row} aria-label="capabilities">
            {capabilities.map((c) => (
              <Pill key={c.key} tone={c.enabled ? 'ok' : 'neutral'} title={c.detail}>
                {c.label}
                <span className={styles.muted}>{c.enabled ? 'on' : 'off'}</span>
              </Pill>
            ))}
          </div>
        </Card>
      </div>

      <div className={styles.stack}>
        <Card title="Quick commands" description="npx -y postgresai@latest runs with zero install step.">
          <table className={styles.table}>
            <tbody>
              {quickCommands({ apiUrl, surface, embedded, project }).map((c) => (
                <tr key={c.label}>
                  <td className={styles.muted}>{c.label}</td>
                  <td>
                    <code className={styles.num}>{c.command}</code>
                  </td>
                  <td className={styles.right}>
                    <span className={styles.copyGroup}>
                      <CopyButton text={c.command} />
                    </span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </Card>

        <Card title="Active clone DSNs" description="Stable across reset and rewind. Agents can keep them in .env.local.">
          {clones.length === 0 && (
            <div className={styles.notice}>No clones yet. Create one from Branches & Clones or via pgai CLI.</div>
          )}
          {clones.length > 0 && (
            <table className={styles.table}>
              <tbody>
                {clones.map((c) => {
                  const dsn = stableDsn(c)
                  return (
                    <tr key={c.id}>
                      <td>
                        <strong>{c.id}</strong>
                        <div className={styles.muted}>{c.branch ?? '—'}</div>
                      </td>
                      <td>
                        <code className={styles.num}>{dsn}</code>
                      </td>
                      <td className={styles.right}>
                        <div className={styles.row} style={{ justifyContent: 'flex-end' }}>
                          <Pill tone={c.status.code === 'OK' ? 'ok' : 'warn'}>{c.status.code}</Pill>
                          <span className={styles.copyGroup}>
                            <CopyButton text={dsn} label="Copy DSN" />
                          </span>
                        </div>
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          )}
        </Card>
      </div>
    </div>
  )
}
