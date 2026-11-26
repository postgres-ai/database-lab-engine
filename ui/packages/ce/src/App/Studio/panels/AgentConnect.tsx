import { useState } from 'react'

import { API_URL_PREFIX } from 'config/env'
import { useStudio } from 'App/Studio/context'
import { apiUrlFromLocation, McpClient, mcpSnippet, quickCommands } from 'App/Studio/lib/mcp'
import { stableDsn } from 'App/Studio/lib/checkpoints'
import { Card, CodeBlock, CopyButton, Pill, Segmented, SourceBadge } from 'App/Studio/components'

import styles from '../styles.module.scss'

const CLIENTS: { value: McpClient; label: string }[] = [
  { value: 'claude', label: 'Claude Code' },
  { value: 'cursor', label: 'Cursor' },
  { value: 'codex', label: 'Codex' },
]

export const AgentConnect = () => {
  const { status, clones } = useStudio()
  const [client, setClient] = useState<McpClient>('claude')
  const apiUrl = apiUrlFromLocation(window.location, API_URL_PREFIX)
  const snippet = mcpSnippet(client, { apiUrl })
  const capabilities = status?.data?.capabilities ?? []

  return (
    <div className={styles.split}>
      <div className={styles.stack}>
        <Card
          eyebrow="E3"
          title="Connect an agent over MCP"
          description="Paste into your agent. The token stays a placeholder: put it in your shell or secret store."
          actions={<Segmented label="MCP client" value={client} options={CLIENTS} onChange={setClient} />}
        >
          <CodeBlock title={`${snippet.title} · ${snippet.file}`} code={snippet.body} />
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
        <Card title="Quick commands" description="npx -y postgresai@latest runs with no install step.">
          <table className={styles.table}>
            <tbody>
              {quickCommands({ apiUrl }).map((c) => (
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
        <Card title="Active clone DSNs" description="Stable across reset and rewind. Agents can keep them.">
          {clones.length === 0 && <div className={styles.notice}>No clones yet. Create one on the Clones page.</div>}
          <table className={styles.table}>
            <tbody>
              {clones.map((c) => (
                <tr key={c.id}>
                  <td>
                    <strong>{c.id}</strong>
                    <div className={styles.muted}>{c.branch ?? '—'}</div>
                  </td>
                  <td>
                    <code className={styles.num}>{stableDsn(c)}</code>
                  </td>
                  <td className={styles.right}>
                    <Pill tone={c.status.code === 'OK' ? 'ok' : 'warn'}>{c.status.code}</Pill>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </Card>
      </div>
    </div>
  )
}
