import { FormValues } from '@postgres.ai/shared/pages/CreateClone/useForm'

// escape string for use in single-quoted shell argument
const shellEscape = (str: string): string => {
  // replace single quotes with: end quote, escaped quote, start quote
  return "'" + str.replace(/'/g, "'\\''") + "'"
}

// The pgai CLI takes the clone DB password from the environment, never from argv.
// Placeholder values are quoted so a pasted command parses in POSIX shells.
const PROJECT_FLAG = '--project "<PROJECT>"'

export const getCliCreateCloneCommand = (values: FormValues, showPassword?: boolean) => {
  const { dbUser, dbPassword, snapshotId, protectionDurationMinutes, cloneId } = values

  const usernameDisplay = dbUser ? shellEscape(dbUser) : `"<DB_USER>"`

  const passwordDisplay = dbPassword
    ? (showPassword ? shellEscape(dbPassword) : dbPassword.replace(/./g, '*'))
    : `"<PASSWORD>"`

  const cloneIdDisplay = cloneId ? shellEscape(cloneId) : `"<CLONE_ID>"`

  const protectedFlag = protectionDurationMinutes !== 'none' ? `--protected` : ''

  return `PGAI_CLONE_DB_PASSWORD=${passwordDisplay} npx pgai dblab clone create \

  --db-user ${usernameDisplay} \

  ${snapshotId ? `--snapshot ${shellEscape(snapshotId)}` : ``} \

  ${protectedFlag} \

  --id ${cloneIdDisplay} \

  ${PROJECT_FLAG}`
}

export const getCliCloneStatus = (cloneId: string) => {
  const cloneIdDisplay = cloneId ? shellEscape(cloneId) : `"<CLONE_ID>"`
  return `npx pgai dblab clone status ${cloneIdDisplay} ${PROJECT_FLAG}`
}
