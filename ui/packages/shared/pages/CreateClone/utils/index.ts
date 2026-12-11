import { FormValues } from '@postgres.ai/shared/pages/CreateClone/useForm'

export type CliCommandOptions = {
  org?: string
  project?: string
}

// escape string for use in single-quoted shell argument
const shellEscape = (str: string): string => {
  // replace single quotes with: end quote, escaped quote, start quote
  return "'" + str.replace(/'/g, "'\\''") + "'"
}

const formatProjectFlag = (project?: string): string =>
  project ? `--project ${shellEscape(project)}` : '--project "<PROJECT>"'

// The pgai CLI takes the clone DB password from the environment, never from argv.
// Placeholder values are quoted so a pasted command parses in POSIX shells.
export const getCliCreateCloneCommand = (
  values: FormValues,
  showPassword?: boolean,
  options?: CliCommandOptions,
) => {
  const {
    dbUser,
    dbPassword,
    snapshotId,
    protectionDurationMinutes,
    cloneId,
    subcloneCount,
  } = values

  const usernameDisplay = dbUser ? shellEscape(dbUser) : `"<DB_USER>"`

  const passwordDisplay = dbPassword
    ? showPassword
      ? shellEscape(dbPassword)
      : dbPassword.replace(/./g, '*')
    : `"<PASSWORD>"`

  const cloneIdDisplay = cloneId ? shellEscape(cloneId) : `"<CLONE_ID>"`

  const projectFlag = formatProjectFlag(options?.project)
  const orgFlag = options?.org ? `--org ${shellEscape(options.org)}` : ''

  const lines = [
    `PGAI_CLONE_DB_PASSWORD=${passwordDisplay} npx pgai dblab clone create`,
    `--db-user ${usernameDisplay}`,
    ...(snapshotId ? [`--snapshot ${shellEscape(snapshotId)}`] : []),
    ...(protectionDurationMinutes !== 'none' ? ['--protected'] : []),
    `--id ${cloneIdDisplay}`,
    projectFlag,
    ...(orgFlag ? [orgFlag] : []),
  ]

  const createCommand = lines.join(' \\\n  ')

  if (typeof subcloneCount === 'number' && subcloneCount > 0) {
    const subcloneParts = [
      `npx pgai dblab subclone create ${cloneIdDisplay}`,
      `--count ${subcloneCount}`,
      projectFlag,
      ...(orgFlag ? [orgFlag] : []),
    ]
    return `${createCommand}\n\n${subcloneParts.join(' ')}`
  }

  return createCommand
}

export const getCliCloneStatus = (
  cloneId: string,
  options?: CliCommandOptions,
) => {
  const cloneIdDisplay = cloneId ? shellEscape(cloneId) : `"<CLONE_ID>"`
  const projectFlag = formatProjectFlag(options?.project)
  const orgFlag = options?.org ? ` --org ${shellEscape(options.org)}` : ''
  return `npx pgai dblab clone status ${cloneIdDisplay} ${projectFlag}${orgFlag}`
}
