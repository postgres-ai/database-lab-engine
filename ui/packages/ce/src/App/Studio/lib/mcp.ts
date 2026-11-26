export type McpClient = 'claude' | 'cursor' | 'codex'

export type McpInput = { apiUrl: string; serverName?: string }

export const TOKEN_PLACEHOLDER = '<DBLAB_TOKEN>'

export const DEFAULT_SERVER_NAME = 'dblab'

const PACKAGE = 'postgresai@latest'

export const MCP_ARGS = ['-y', PACKAGE, 'mcp', 'start', '--surface', 'dblab']

// the token stays a placeholder on purpose: snippets get pasted into repos, chats and tickets.
const env = (input: McpInput) => ({ DBLAB_ENGINE_URL: input.apiUrl, DBLAB_TOKEN: TOKEN_PLACEHOLDER })

export const mcpJson = (input: McpInput) =>
  JSON.stringify(
    { mcpServers: { [input.serverName ?? DEFAULT_SERVER_NAME]: { command: 'npx', args: MCP_ARGS, env: env(input) } } },
    null,
    2,
  )

const codexToml = (input: McpInput) => {
  const name = input.serverName ?? DEFAULT_SERVER_NAME
  const vars = env(input)
  return [
    `[mcp_servers.${name}]`,
    'command = "npx"',
    `args = [${MCP_ARGS.map((a) => `"${a}"`).join(', ')}]`,
    `env = { DBLAB_ENGINE_URL = "${vars.DBLAB_ENGINE_URL}", DBLAB_TOKEN = "${vars.DBLAB_TOKEN}" }`,
  ].join('\n')
}

const claudeCommand = (input: McpInput) =>
  [
    `claude mcp add ${input.serverName ?? DEFAULT_SERVER_NAME}`,
    `-e DBLAB_ENGINE_URL=${input.apiUrl}`,
    `-e DBLAB_TOKEN=${TOKEN_PLACEHOLDER}`,
    `-- npx ${MCP_ARGS.join(' ')}`,
  ].join(' \\\n  ')

export type McpSnippet = { client: McpClient; title: string; file: string; language: 'json' | 'toml' | 'bash'; body: string }

export const mcpSnippet = (client: McpClient, input: McpInput): McpSnippet => {
  switch (client) {
    case 'claude':
      return { client, title: 'Claude Code', file: 'terminal', language: 'bash', body: claudeCommand(input) }
    case 'cursor':
      return { client, title: 'Cursor', file: '.cursor/mcp.json', language: 'json', body: mcpJson(input) }
    case 'codex':
      return { client, title: 'Codex', file: '~/.codex/config.toml', language: 'toml', body: codexToml(input) }
  }
}

export const quickCommands = (input: McpInput) => [
  {
    label: 'Start the MCP server',
    command: `DBLAB_ENGINE_URL=${input.apiUrl} DBLAB_TOKEN=${TOKEN_PLACEHOLDER} npx -y ${PACKAGE} mcp start --surface dblab`,
  },
  { label: 'Probe engine and source', command: `npx -y ${PACKAGE} dblab probe` },
  {
    label: 'Checkpoint before a risky step',
    command: `npx -y ${PACKAGE} dblab checkpoint create <clone-id> --name before-migration`,
  },
  { label: 'Verify a migration', command: `npx -y ${PACKAGE} dblab verify <clone-id> --file migration.sql` },
]

export const apiUrlFromLocation = (location: Pick<Location, 'origin'>, prefix: string) =>
  `${location.origin}${prefix.replace(/"/g, '') || '/api'}`
