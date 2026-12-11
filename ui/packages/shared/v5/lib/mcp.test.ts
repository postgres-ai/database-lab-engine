import { describe, expect, it } from 'vitest'

import {
  API_KEY_PLACEHOLDER,
  McpClient,
  mcpJson,
  mcpSnippet,
  PROJECT_PLACEHOLDER,
  quickCommands,
  TOKEN_PLACEHOLDER,
  worktreeCommands,
} from './mcp'

describe('mcp helpers (standalone CE mode)', () => {
  const apiUrl = 'https://dblab.example.com/api'
  const input = { apiUrl, surface: 'dblab' as const }

  it('emits DBLAB_ENGINE_URL and DBLAB_TOKEN for all MCP clients', () => {
    const clients: McpClient[] = ['claude', 'cursor', 'codex', 'antigravity']
    for (const client of clients) {
      const snippet = mcpSnippet(client, input)
      expect(snippet.body).toContain('DBLAB_ENGINE_URL')
      expect(snippet.body).toContain(apiUrl)
      expect(snippet.body).toContain('DBLAB_TOKEN')
      expect(snippet.body).not.toContain('PGAI_API_KEY')
      expect(snippet.body).not.toContain('--project')
    }
  })

  it('quotes the bash placeholders so a pasted command parses', () => {
    const claude = mcpSnippet('claude', input)
    expect(claude.body).toContain(`-e DBLAB_TOKEN="${TOKEN_PLACEHOLDER}"`)
    expect(claude.body).not.toContain(`-e DBLAB_TOKEN=${TOKEN_PLACEHOLDER}`)

    const quick = quickCommands(input)
    expect(quick[0].command).toContain(`DBLAB_TOKEN="${TOKEN_PLACEHOLDER}"`)
    expect(quick[0].command).not.toContain(`DBLAB_TOKEN=${TOKEN_PLACEHOLDER}`)
  })

  it('produces valid JSON with direct engine env vars when embedded is false', () => {
    const parsed = JSON.parse(mcpJson({ ...input, embedded: false }))
    expect(parsed.mcpServers.dblab.command).toBe('npx')
    expect(parsed.mcpServers.dblab.args).toEqual(['-y', 'postgresai@latest', 'mcp', 'start', '--surface', 'dblab'])
    expect(parsed.mcpServers.dblab.env).toEqual({
      DBLAB_ENGINE_URL: apiUrl,
      DBLAB_TOKEN: TOKEN_PLACEHOLDER,
    })
  })

  it('targets the engine directly in quick commands', () => {
    const quick = quickCommands(input)
    expect(quick[0].command).toBe(
      `DBLAB_ENGINE_URL=${apiUrl} DBLAB_TOKEN="${TOKEN_PLACEHOLDER}" npx -y postgresai@latest mcp start --surface dblab`,
    )
    expect(quick[1].command).toBe(
      `npx -y postgresai@latest dblab probe "$PGAI_DB_URL" --engine-url "${apiUrl}"`,
    )
    expect(quick[2].command).toBe(
      `npx -y postgresai@latest dblab checkpoint create "<clone-id>" --name before-migration --engine-url "${apiUrl}"`,
    )
    expect(quick[3].command).toBe(
      `npx -y postgresai@latest dblab verify "<clone-id>" --file migration.sql --engine-url "${apiUrl}"`,
    )
    expect(quick.map((c) => c.command).join('\n')).not.toContain('--project')
  })

  it('emits direct-engine worktree commands without auth login or project flags', () => {
    const wt = worktreeCommands('feat/test', 'wt-feat-test', { embedded: false })
    expect(wt).toHaveLength(4)
    expect(wt.map((c) => c.command).join('\n')).not.toContain('auth login')
    expect(wt.map((c) => c.command).join('\n')).not.toContain('--project')
  })
})

describe('mcp helpers (embedded Cloud mode)', () => {
  it('emits PGAI_API_KEY for all MCP clients, with no engine or project env vars', () => {
    const input = {
      apiUrl: 'https://console.postgres.ai/api',
      surface: 'all' as const,
      embedded: true,
      project: 'acme-prod',
    }
    const clients: McpClient[] = ['claude', 'cursor', 'codex', 'antigravity']
    for (const client of clients) {
      const snippet = mcpSnippet(client, input)
      expect(snippet.body).toContain('postgresai@latest')
      expect(snippet.body).toContain('--surface')
      expect(snippet.body).toContain('all')
      expect(snippet.body).toContain('PGAI_API_KEY')
      expect(snippet.body).not.toContain('DBLAB_ENGINE_URL')
      expect(snippet.body).not.toContain('DBLAB_TOKEN')
      expect(snippet.body).not.toContain('PGAI_PROJECT')
    }

    const parsed = JSON.parse(mcpJson(input))
    expect(parsed.mcpServers.dblab.env).toEqual({ PGAI_API_KEY: API_KEY_PLACEHOLDER })
  })

  it('quotes the Cloud key placeholder in the bash snippets', () => {
    const input = { apiUrl: 'https://console.postgres.ai/api', embedded: true }
    const claude = mcpSnippet('claude', input)
    expect(claude.body).toContain(`-e PGAI_API_KEY="${API_KEY_PLACEHOLDER}"`)
    expect(claude.body).not.toContain(`-e PGAI_API_KEY=${API_KEY_PLACEHOLDER}`)
  })

  it('emits auth login and per-call --project flags in quick commands', () => {
    const quick = quickCommands({
      apiUrl: 'https://console.postgres.ai/api',
      surface: 'all',
      embedded: true,
      project: 'acme-prod',
    })
    expect(quick[0].command).toBe('npx -y postgresai@latest auth login')
    expect(quick[1].command).toBe(
      `PGAI_API_KEY="${API_KEY_PLACEHOLDER}" npx -y postgresai@latest mcp start --surface all`,
    )
    expect(quick[2].command).toBe(`npx -y postgresai@latest dblab probe "$PGAI_DB_URL" --project "acme-prod"`)
    expect(quick[3].command).toBe(
      'npx -y postgresai@latest dblab checkpoint create "<clone-id>" --name before-migration --project "acme-prod"',
    )
    expect(quick[4].command).toBe(
      'npx -y postgresai@latest dblab verify "<clone-id>" --file migration.sql --project "acme-prod"',
    )
    expect(quick.map((c) => c.command).join('\n')).not.toContain('DBLAB_ENGINE_URL')
    expect(quick.map((c) => c.command).join('\n')).not.toContain('DBLAB_TOKEN')
  })

  it('falls back to a quoted project placeholder when embedded without project', () => {
    const quick = quickCommands({ apiUrl: 'https://console.postgres.ai/api', embedded: true })
    expect(quick[2].command).toContain(`--project "${PROJECT_PLACEHOLDER}"`)

    const codex = mcpSnippet('codex', { apiUrl: 'https://console.postgres.ai/api', embedded: true })
    expect(codex.body).toContain(`PGAI_API_KEY = "${API_KEY_PLACEHOLDER}"`)
    expect(codex.body).not.toContain('DBLAB_ENGINE_URL')
  })

  it('emits clone commands with --db-user and the real DSN output', () => {
    const wt = worktreeCommands('feat/cdc', 'wt-feat-cdc', { embedded: true, project: 'acme-prod' })
    expect(wt[0].command).toBe('npx -y postgresai@latest auth login')
    expect(wt[1].command).toBe('git worktree add ../wt-feat-cdc -b feat/cdc')
    expect(wt[2].command).toBe(
      'npx -y postgresai@latest dblab branch create feat/cdc --project "acme-prod" && ' +
        'PGAI_CLONE_DB_PASSWORD="<password>" npx -y postgresai@latest dblab clone create --id wt-feat-cdc ' +
        '--branch feat/cdc --db-user "<user>" --project "acme-prod"',
    )
    expect(wt[3].command).toBe(
      `npx -y postgresai@latest dblab clone status wt-feat-cdc --project "acme-prod" --json | jq -r '.db.connStr' > .env.local`,
    )
    expect(wt[4].command).toBe(
      'npx -y postgresai@latest dblab clone destroy wt-feat-cdc --project "acme-prod" && git worktree remove ../wt-feat-cdc',
    )
    expect(wt.map((c) => c.command).join('\n')).not.toContain('--dsn')
    expect(wt.map((c) => c.command).join('\n')).not.toContain('DBLAB_ENGINE_URL')

    const wtDefault = worktreeCommands('feat/cdc', 'wt-feat-cdc', { embedded: true })
    expect(wtDefault[3].command).toContain(`--project "${PROJECT_PLACEHOLDER}"`)
  })
})
