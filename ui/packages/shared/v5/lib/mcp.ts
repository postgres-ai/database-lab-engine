export type McpClient = 'claude' | 'cursor' | 'codex' | 'antigravity'

export type McpSurface = 'dblab' | 'all'

export type McpInput = {
  apiUrl: string
  serverName?: string
  surface?: McpSurface
  embedded?: boolean
  project?: string
}

export type WorktreeOptions = {
  embedded?: boolean
  project?: string
}

export const TOKEN_PLACEHOLDER = '<DBLAB_TOKEN>'
export const API_KEY_PLACEHOLDER = '<PGAI_API_KEY>'
export const PROJECT_PLACEHOLDER = '<your-project>'

export const DEFAULT_SERVER_NAME = 'dblab'

const PACKAGE = 'postgresai@latest'

export const MCP_ARGS = ['-y', PACKAGE, 'mcp', 'start', '--surface', 'dblab']

export const mcpArgs = (surface: McpSurface = 'dblab') => ['-y', PACKAGE, 'mcp', 'start', '--surface', surface]

const resolveProject = (project?: string) => project?.trim() || PROJECT_PLACEHOLDER

// Placeholder values are quoted everywhere a snippet lands in a shell: an unquoted
// <placeholder> is parsed as an input redirection and the pasted line never runs.
const quoted = (value: string) => `"${value}"`

// The pgai CLI reads PGAI_API_KEY (or the key stored by `pgai auth login`) in Cloud mode,
// and DBLAB_ENGINE_URL + DBLAB_TOKEN for a direct engine. No project env var exists:
// the project travels as a per-call argument, so it appears on the CLI commands only.
// Tokens stay placeholders on purpose: snippets get pasted into repos, chats and tickets.
const env = (input: McpInput): Record<string, string> => {
  if (input.embedded) {
    return { PGAI_API_KEY: API_KEY_PLACEHOLDER }
  }
  return { DBLAB_ENGINE_URL: input.apiUrl, DBLAB_TOKEN: TOKEN_PLACEHOLDER }
}

export const mcpJson = (input: McpInput) =>
  JSON.stringify(
    {
      mcpServers: {
        [input.serverName ?? DEFAULT_SERVER_NAME]: {
          command: 'npx',
          args: mcpArgs(input.surface ?? 'dblab'),
          env: env(input),
        },
      },
    },
    null,
    2,
  )

const codexToml = (input: McpInput) => {
  const name = input.serverName ?? DEFAULT_SERVER_NAME
  const vars = env(input)
  const args = mcpArgs(input.surface ?? 'dblab')
  const envEntries = Object.entries(vars)
    .map(([k, v]) => `${k} = "${v}"`)
    .join(', ')
  return [
    `[mcp_servers.${name}]`,
    'command = "npx"',
    `args = [${args.map((a) => `"${a}"`).join(', ')}]`,
    `env = { ${envEntries} }`,
  ].join('\n')
}

const claudeCommand = (input: McpInput) => {
  const args = mcpArgs(input.surface ?? 'dblab')
  const envFlags = Object.entries(env(input)).map(([k, v]) => `-e ${k}=${quoted(v)}`)
  return [
    `claude mcp add ${input.serverName ?? DEFAULT_SERVER_NAME}`,
    ...envFlags,
    `-- npx ${args.join(' ')}`,
  ].join(' \\\n  ')
}

export type McpSnippet = {
  client: McpClient
  title: string
  file: string
  language: 'json' | 'toml' | 'bash'
  body: string
}

export const mcpSnippet = (client: McpClient, input: McpInput): McpSnippet => {
  switch (client) {
    case 'claude':
      return { client, title: 'Claude Code', file: 'terminal', language: 'bash', body: claudeCommand(input) }
    case 'cursor':
      return { client, title: 'Cursor', file: '.cursor/mcp.json', language: 'json', body: mcpJson(input) }
    case 'codex':
      return { client, title: 'Codex', file: '~/.codex/config.toml', language: 'toml', body: codexToml(input) }
    case 'antigravity':
      return {
        client,
        title: 'Antigravity',
        file: '~/.gemini/antigravity/mcp_config.json',
        language: 'json',
        body: mcpJson(input),
      }
  }
}

export const quickCommands = (input: McpInput) => {
  const surface = input.surface ?? 'dblab'
  if (input.embedded) {
    const project = quoted(resolveProject(input.project))
    return [
      { label: 'Log in to PostgresAI', command: `npx -y ${PACKAGE} auth login` },
      {
        label: 'Start the MCP server',
        command: `PGAI_API_KEY=${quoted(API_KEY_PLACEHOLDER)} npx -y ${PACKAGE} mcp start --surface ${surface}`,
      },
      {
        label: 'Probe engine and source',
        command: `npx -y ${PACKAGE} dblab probe "$PGAI_DB_URL" --project ${project}`,
      },
      {
        label: 'Checkpoint before a risky step',
        command: `npx -y ${PACKAGE} dblab checkpoint create "<clone-id>" --name before-migration --project ${project}`,
      },
      {
        label: 'Verify a migration',
        command: `npx -y ${PACKAGE} dblab verify "<clone-id>" --file migration.sql --project ${project}`,
      },
    ]
  }
  const engineUrl = quoted(input.apiUrl)
  return [
    {
      label: 'Start the MCP server',
      command: `DBLAB_ENGINE_URL=${input.apiUrl} DBLAB_TOKEN=${quoted(TOKEN_PLACEHOLDER)} npx -y ${PACKAGE} mcp start --surface ${surface}`,
    },
    {
      label: 'Probe engine and source',
      command: `npx -y ${PACKAGE} dblab probe "$PGAI_DB_URL" --engine-url ${engineUrl}`,
    },
    {
      label: 'Checkpoint before a risky step',
      command: `npx -y ${PACKAGE} dblab checkpoint create "<clone-id>" --name before-migration --engine-url ${engineUrl}`,
    },
    {
      label: 'Verify a migration',
      command: `npx -y ${PACKAGE} dblab verify "<clone-id>" --file migration.sql --engine-url ${engineUrl}`,
    },
  ]
}

export const worktreeCommands = (
  branch = 'feat/my-task',
  cloneId = 'wt-feat-my-task',
  options?: WorktreeOptions,
) => {
  const safeBranch = branch.replace(/[^a-zA-Z0-9_-]/g, '-')
  if (options?.embedded) {
    const project = quoted(resolveProject(options.project))
    const projectFlag = ` --project ${project}`
    return [
      { label: 'Log in to PostgresAI', command: `npx -y ${PACKAGE} auth login` },
      {
        label: 'Create git worktree',
        command: `git worktree add ../wt-${safeBranch} -b ${branch}`,
      },
      {
        // clone create needs --db-user plus PGAI_CLONE_DB_PASSWORD, or the CLI refuses.
        label: 'Create matching DBLab branch & clone',
        command: `npx -y ${PACKAGE} dblab branch create ${branch}${projectFlag} && PGAI_CLONE_DB_PASSWORD=${quoted('<password>')} npx -y ${PACKAGE} dblab clone create --id ${cloneId} --branch ${branch} --db-user ${quoted('<user>')}${projectFlag}`,
      },
      {
        // clone status has no --dsn flag; the DSN is db.connStr in its JSON output.
        label: 'Write clone DSN into worktree .env.local',
        command: `npx -y ${PACKAGE} dblab clone status ${cloneId}${projectFlag} --json | jq -r '.db.connStr' > .env.local`,
      },
      {
        label: 'Clean up worktree + clone together',
        command: `npx -y ${PACKAGE} dblab clone destroy ${cloneId}${projectFlag} && git worktree remove ../wt-${safeBranch}`,
      },
    ]
  }
  return [
    {
      label: 'Create git worktree',
      command: `git worktree add ../wt-${safeBranch} -b ${branch}`,
    },
    {
      label: 'Create matching DBLab branch & clone',
      command: `npx -y ${PACKAGE} dblab branch create ${branch} && npx -y ${PACKAGE} dblab clone create --id ${cloneId} --branch ${branch}`,
    },
    {
      label: 'Write clone DSN into worktree .env.local',
      command: `npx -y ${PACKAGE} dblab clone status ${cloneId} --dsn > .env.local`,
    },
    {
      label: 'Clean up worktree + clone together',
      command: `npx -y ${PACKAGE} dblab clone destroy ${cloneId} && git worktree remove ../wt-${safeBranch}`,
    },
  ]
}

export const apiUrlFromLocation = (location: Pick<Location, 'origin'>, prefix: string) =>
  `${location.origin}${prefix.replace(/"/g, '') || '/api'}`
