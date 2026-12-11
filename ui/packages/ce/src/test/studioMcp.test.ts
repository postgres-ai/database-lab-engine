import { describe, it, expect } from 'vitest'

import { apiUrlFromLocation, mcpJson, mcpSnippet, quickCommands, TOKEN_PLACEHOLDER } from 'App/Studio/lib/mcp'

const input = { apiUrl: 'https://dblab.example.com/api' }

describe('mcp snippets', () => {
  it('builds an mcpServers JSON config that runs postgresai via npx with dblab surface', () => {
    expect(JSON.parse(mcpJson(input))).toEqual({
      mcpServers: {
        dblab: {
          command: 'npx',
          args: ['-y', 'postgresai@latest', 'mcp', 'start', '--surface', 'dblab'],
          env: { DBLAB_ENGINE_URL: 'https://dblab.example.com/api', DBLAB_TOKEN: TOKEN_PLACEHOLDER },
        },
      },
    })
  })

  it('honors a custom server name', () => {
    expect(Object.keys(JSON.parse(mcpJson({ ...input, serverName: 'staging' })).mcpServers)).toEqual(['staging'])
  })

  it.each([
    ['claude', 'bash', 'terminal', 'claude mcp add dblab'],
    ['cursor', 'json', '.cursor/mcp.json', '"mcpServers"'],
    ['codex', 'toml', '~/.codex/config.toml', '[mcp_servers.dblab]'],
  ] as const)('renders the %s snippet', (client, language, file, marker) => {
    const s = mcpSnippet(client, input)
    expect(s).toMatchObject({ client, language, file })
    expect(s.body).toContain(marker)
    expect(s.body).toContain('postgresai@latest')
    expect(s.body).toContain('DBLAB_ENGINE_URL')
    expect(s.body).toContain('--surface')
    expect(s.body).toContain(TOKEN_PLACEHOLDER)
  })

  it('renders codex args as a toml array', () => {
    expect(mcpSnippet('codex', input).body).toContain(
      'args = ["-y", "postgresai@latest", "mcp", "start", "--surface", "dblab"]',
    )
  })

  it('never embeds a real token', () => {
    const all = (['claude', 'cursor', 'codex'] as const).map((c) => mcpSnippet(c, input).body).join('\n')
    const commands = quickCommands(input).map((c) => c.command).join('\n')
    expect(`${all}\n${commands}`).not.toMatch(/DBLAB_TOKEN[=:]\s*"?(?!<DBLAB_TOKEN>)[A-Za-z0-9]/)
  })

  it('offers copy-ready v5 npx -y postgresai@latest dblab commands', () => {
    const commands = quickCommands(input).map((c) => c.command)
    expect(commands.some((c) => c.includes('DBLAB_ENGINE_URL=') && c.includes('npx -y postgresai@latest mcp start --surface dblab'))).toBe(true)
    expect(commands).toContain('npx -y postgresai@latest dblab probe "$PGAI_DB_URL" --engine-url "https://dblab.example.com/api"')
    expect(commands).toContain('npx -y postgresai@latest dblab checkpoint create "<clone-id>" --name before-migration --engine-url "https://dblab.example.com/api"')
    expect(commands).toContain('npx -y postgresai@latest dblab verify "<clone-id>" --file migration.sql --engine-url "https://dblab.example.com/api"')
  })

  it.each([
    ['', 'https://dblab.example.com/api'],
    ['/api', 'https://dblab.example.com/api'],
    ['"/custom"', 'https://dblab.example.com/custom'],
  ])('derives the api url from prefix %j', (prefix, url) => {
    expect(apiUrlFromLocation({ origin: 'https://dblab.example.com' }, prefix)).toBe(url)
  })
})
