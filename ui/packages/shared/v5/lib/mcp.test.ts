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
  const input = { apiUrl: 'https://dblab.example.com/api', surface: 'dblab' as const }

  it('emits DBLAB_ENGINE_URL and DBLAB_TOKEN for all MCP clients', () => {
    const clients: McpClient[] = ['claude', 'cursor', 'codex', 'antigravity']
    for (const client of clients) {
      const snippet = mcpSnippet(client, input)
      expect(snippet.body).toContain('DBLAB_ENGINE_URL')
      expect(snippet.body).toContain('https://dblab.example.com/api')
      expect(snippet.body).toContain(TOKEN_PLACEHOLDER)
      expect(snippet.body).not.toContain('POSTGRESAI_API_KEY')
      expect(snippet.body).not.toContain('PGAI_PROJECT')
    }
  })

  it('produces valid JSON with direct engine env vars when embedded is false', () => {
    const parsed = JSON.parse(mcpJson({ ...input, embedded: false }))
    expect(parsed.mcpServers.dblab.command).toBe('npx')
    expect(parsed.mcpServers.dblab.args).toEqual(['-y', 'postgresai@latest', 'mcp', 'start', '--surface', 'dblab'])
    expect(parsed.mcpServers.dblab.env).toEqual({
      DBLAB_ENGINE_URL: 'https://dblab.example.com/api',
      DBLAB_TOKEN: TOKEN_PLACEHOLDER,
    })
  })

  it('emits direct-engine quickCommands and worktreeCommands', () => {
    const quick = quickCommands(input)
    expect(quick[0].command).toContain('DBLAB_ENGINE_URL=https://dblab.example.com/api')
    expect(quick[0].command).toContain(`DBLAB_TOKEN=${TOKEN_PLACEHOLDER}`)
    expect(quick.map((c) => c.command).join('\n')).not.toContain('--project')

    const wt = worktreeCommands('feat/test', 'wt-feat-test', { embedded: false })
    expect(wt).toHaveLength(4)
    expect(wt.map((c) => c.command).join('\n')).not.toContain('auth login')
    expect(wt.map((c) => c.command).join('\n')).not.toContain('--project')
  })
})

describe('mcp helpers (embedded Cloud mode)', () => {
  it('emits Cloud-native POSTGRESAI_API_KEY and PGAI_PROJECT with explicit project', () => {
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
      expect(snippet.body).toContain('POSTGRESAI_API_KEY')
      expect(snippet.body).toContain(API_KEY_PLACEHOLDER)
      expect(snippet.body).toContain('PGAI_PROJECT')
      expect(snippet.body).toContain('acme-prod')
      expect(snippet.body).not.toContain('DBLAB_ENGINE_URL')
      expect(snippet.body).not.toContain('DBLAB_TOKEN')
    }

    const parsed = JSON.parse(mcpJson(input))
    expect(parsed.mcpServers.dblab.env).toEqual({
      POSTGRESAI_API_KEY: API_KEY_PLACEHOLDER,
      PGAI_PROJECT: 'acme-prod',
    })
  })

  it('falls back to <your-project> placeholder when embedded without project', () => {
    const input = {
      apiUrl: 'https://console.postgres.ai/api',
      surface: 'dblab' as const,
      embedded: true,
    }
    const parsed = JSON.parse(mcpJson(input))
    expect(parsed.mcpServers.dblab.env).toEqual({
      POSTGRESAI_API_KEY: API_KEY_PLACEHOLDER,
      PGAI_PROJECT: PROJECT_PLACEHOLDER,
    })

    const codex = mcpSnippet('codex', input)
    expect(codex.body).toContain(`POSTGRESAI_API_KEY = "${API_KEY_PLACEHOLDER}"`)
    expect(codex.body).toContain(`PGAI_PROJECT = "${PROJECT_PLACEHOLDER}"`)
    expect(codex.body).not.toContain('DBLAB_ENGINE_URL')
    expect(codex.body).not.toContain('DBLAB_TOKEN')

    const claude = mcpSnippet('claude', input)
    expect(claude.body).toContain(`-e POSTGRESAI_API_KEY=${API_KEY_PLACEHOLDER}`)
    expect(claude.body).toContain(`-e PGAI_PROJECT=${PROJECT_PLACEHOLDER}`)
    expect(claude.body).not.toContain('DBLAB_ENGINE_URL')
  })

  it('emits auth login and --project flags in quickCommands and worktreeCommands', () => {
    const quick = quickCommands({
      apiUrl: 'https://console.postgres.ai/api',
      surface: 'all',
      embedded: true,
      project: 'acme-prod',
    })
    expect(quick[0].command).toBe('npx -y postgresai@latest auth login')
    expect(quick[1].command).toContain(`POSTGRESAI_API_KEY=${API_KEY_PLACEHOLDER}`)
    expect(quick[1].command).toContain('PGAI_PROJECT=acme-prod')
    expect(quick[1].command).toContain('npx -y postgresai@latest mcp start --surface all')
    expect(quick[2].command).toBe('npx -y postgresai@latest dblab probe --project acme-prod')
    expect(quick[3].command).toContain('--project acme-prod')
    expect(quick[4].command).toContain('--project acme-prod')
    expect(quick.map((c) => c.command).join('\n')).not.toContain('DBLAB_ENGINE_URL')
    expect(quick.map((c) => c.command).join('\n')).not.toContain('DBLAB_TOKEN')

    const wt = worktreeCommands('feat/cdc', 'wt-feat-cdc', { embedded: true, project: 'acme-prod' })
    expect(wt[0].command).toBe('npx -y postgresai@latest auth login')
    expect(wt[2].command).toContain('npx -y postgresai@latest dblab branch create feat/cdc --project acme-prod')
    expect(wt[2].command).toContain('npx -y postgresai@latest dblab clone create --id wt-feat-cdc --branch feat/cdc --project acme-prod')
    expect(wt[3].command).toBe('npx -y postgresai@latest dblab clone status wt-feat-cdc --dsn --project acme-prod > .env.local')
    expect(wt[4].command).toContain('npx -y postgresai@latest dblab clone destroy wt-feat-cdc --project acme-prod')

    const wtDefault = worktreeCommands('feat/cdc', 'wt-feat-cdc', { embedded: true })
    expect(wtDefault[3].command).toContain(`--project ${PROJECT_PLACEHOLDER}`)
  })
})
