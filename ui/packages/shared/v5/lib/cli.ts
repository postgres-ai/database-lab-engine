import type { Clone } from '@postgres.ai/shared/types/api/entities/clone'
import type { Instance } from '@postgres.ai/shared/types/api/entities/instance'
import type { FormValues } from '@postgres.ai/shared/pages/CreateClone/useForm'
import { DEFAULT_DATABASE, stableDsn } from './checkpoints'

export type CliTargetOptions = {
  embedded?: boolean
  org?: string
  project?: string
  apiUrl?: string
}

// Single-quoted POSIX shell escape so IDs, usernames, and context flags paste safely.
export const shellEscape = (str: string): string => `'${str.replace(/'/g, "'\\''")}'`

export const formatCommand = (lines: Array<string | false | null | undefined>): string =>
  lines.filter((line): line is string => Boolean(line)).join(' \\\n  ')

const targetFlags = (target?: CliTargetOptions): string[] => {
  if (target?.embedded) {
    const orgVal = target.org?.trim() ? shellEscape(target.org.trim()) : '"<ORG>"'
    const projectVal = target.project?.trim() ? shellEscape(target.project.trim()) : '"<PROJECT>"'
    return [`--org ${orgVal}`, `--project ${projectVal}`]
  }
  const flags: string[] = []
  if (target?.apiUrl?.trim()) {
    flags.push(`--engine-url ${shellEscape(target.apiUrl.trim())}`)
  }
  return flags
}

const cloneArg = (cloneId?: string): string =>
  cloneId?.trim() ? shellEscape(cloneId.trim()) : '"<CLONE_ID>"'

const branchArg = (branchName?: string): string =>
  branchName?.trim() ? shellEscape(branchName.trim()) : '"<BRANCH_NAME>"'

const snapshotArg = (snapshotId?: string): string =>
  snapshotId?.trim() ? shellEscape(snapshotId.trim()) : '"<SNAPSHOT_ID>"'

export const v5CloneCreateCommand = (
  values: FormValues,
  showPassword?: boolean,
  target?: CliTargetOptions,
): { display: string; copy: string } => {
  const usernameDisplay = values.dbUser ? shellEscape(values.dbUser) : '"<DB_USER>"'
  const cloneIdDisplay = cloneArg(values.cloneId)

  const passwordDisplay = values.dbPassword
    ? showPassword
      ? shellEscape(values.dbPassword)
      : "'••••••••'"
    : '"<PASSWORD>"'

  const passwordCopy = values.dbPassword ? shellEscape(values.dbPassword) : '"<PASSWORD>"'

  const sharedFlags = [
    `--db-user ${usernameDisplay}`,
    values.snapshotId ? `--snapshot ${shellEscape(values.snapshotId)}` : null,
    values.protectionDurationMinutes !== 'none' ? '--protected' : null,
    `--id ${cloneIdDisplay}`,
    ...targetFlags(target),
  ]

  return {
    display: formatCommand([
      `PGAI_CLONE_DB_PASSWORD=${passwordDisplay} npx pgai dblab clone create`,
      ...sharedFlags,
    ]),
    copy: formatCommand([
      `PGAI_CLONE_DB_PASSWORD=${passwordCopy} npx pgai dblab clone create`,
      ...sharedFlags,
    ]),
  }
}

export const v5SubcloneCreateCommand = (
  cloneId: string,
  count: number,
  target?: CliTargetOptions,
): string =>
  formatCommand([
    `npx pgai dblab subclone create ${cloneArg(cloneId)}`,
    `--count ${count}`,
    ...targetFlags(target),
  ])

export const v5CloneStatusCommand = (
  cloneId: string,
  target?: CliTargetOptions,
): string =>
  formatCommand([
    `npx pgai dblab clone status ${cloneArg(cloneId)}`,
    ...targetFlags(target),
  ])

export const v5CloneResetCommand = (
  cloneId: string,
  target?: CliTargetOptions,
): string =>
  formatCommand([
    `npx pgai dblab clone reset ${cloneArg(cloneId)}`,
    ...targetFlags(target),
  ])

export const v5CloneDestroyCommand = (
  cloneId: string,
  target?: CliTargetOptions,
): string =>
  formatCommand([
    `npx pgai dblab clone destroy ${cloneArg(cloneId)}`,
    ...targetFlags(target),
  ])

export const v5CloneProtectCommand = (
  cloneId: string,
  enabled: boolean,
  target?: CliTargetOptions,
): string =>
  formatCommand([
    `npx pgai dblab clone protect ${cloneArg(cloneId)}`,
    enabled ? null : '--unprotect',
    ...targetFlags(target),
  ])

export const v5SnapshotCreateCommand = (
  cloneId: string,
  target?: CliTargetOptions,
  message?: string,
): string =>
  formatCommand([
    'npx pgai dblab snapshot create',
    `--clone ${cloneArg(cloneId)}`,
    message !== undefined
      ? `--message ${message.trim() ? shellEscape(message.trim()) : '"<MESSAGE>"'}`
      : null,
    ...targetFlags(target),
  ])

export const v5SnapshotDestroyCommand = (
  snapshotId: string,
  target?: CliTargetOptions,
): string =>
  formatCommand([
    `npx pgai dblab snapshot destroy ${snapshotArg(snapshotId)}`,
    ...targetFlags(target),
  ])

export const v5SnapshotListCommand = (
  branchName?: string,
  target?: CliTargetOptions,
): string =>
  formatCommand([
    'npx pgai dblab snapshot list',
    branchName?.trim() ? `--branch ${shellEscape(branchName.trim())}` : null,
    ...targetFlags(target),
  ])

export const v5BranchCreateCommand = (
  branchName: string,
  baseBranch?: string,
  target?: CliTargetOptions,
  snapshotId?: string,
): string =>
  formatCommand([
    `npx pgai dblab branch create ${branchArg(branchName)}`,
    baseBranch?.trim() && baseBranch.trim() !== 'main'
      ? `--base-branch ${shellEscape(baseBranch.trim())}`
      : null,
    snapshotId?.trim() ? `--snapshot ${shellEscape(snapshotId.trim())}` : null,
    ...targetFlags(target),
  ])

export const v5BranchDeleteCommand = (
  branchName: string,
  target?: CliTargetOptions,
): string =>
  formatCommand([
    `npx pgai dblab branch delete ${branchArg(branchName)}`,
    ...targetFlags(target),
  ])

export const v5BranchListCommand = (target?: CliTargetOptions): string =>
  formatCommand(['npx pgai dblab branch list', ...targetFlags(target)])

export const v5SavepointCreateCommand = (
  cloneId: string,
  name = 'before-migration',
  target?: CliTargetOptions,
): string =>
  formatCommand([
    `npx pgai dblab savepoint create ${cloneArg(cloneId)}`,
    `--name ${shellEscape(name)}`,
    ...targetFlags(target),
  ])

export const v5SavepointRewindCommand = (
  cloneId: string,
  name = 'before-migration',
  target?: CliTargetOptions,
): string =>
  formatCommand([
    `npx pgai dblab savepoint rewind ${cloneArg(cloneId)}`,
    `--name ${shellEscape(name)}`,
    ...targetFlags(target),
  ])

export const v5CloneDsn = (clone: Clone): string | null => {
  if (!clone.db?.host || !clone.db?.port || !clone.db?.username) return null
  const dbName = (clone.db as { dbName?: string }).dbName
  return stableDsn({
    id: clone.id,
    status: { code: clone.status?.code ?? 'OK', message: clone.status?.message },
    db: {
      host: clone.db.host,
      port: clone.db.port,
      username: clone.db.username,
      dbName,
    },
  })
}

export const v5PsqlCommand = (clone: Clone): string | null => {
  const dsn = v5CloneDsn(clone)
  if (!dsn) return null
  return `psql ${shellEscape(dsn)}`
}

const extractSshHost = (raw?: string | null): string => {
  if (!raw) return ''
  const trimmed = raw.trim()
  if (!trimmed) return ''
  const withoutScheme = trimmed.replace(/^ssh:\/\//i, '').replace(/^https?:\/\//i, '')
  const afterAt = withoutScheme.includes('@')
    ? withoutScheme.slice(withoutScheme.lastIndexOf('@') + 1)
    : withoutScheme
  return afterAt.split('/')[0].split(':')[0]
}

export const v5SshTunnelCommands = (
  instance: Instance,
  clone: Clone,
): { tunnel: string; psql: string } | null => {
  const port = clone.db?.port?.trim()
  const username = clone.db?.username?.trim()
  if (!port || !username) return null

  const host = extractSshHost(instance.sshServerUrl) || extractSshHost(clone.db?.host)
  if (!host) return null

  const rawDbName = (clone.db as { dbName?: string } | undefined)?.dbName
  const dbName = encodeURIComponent(rawDbName?.trim() || DEFAULT_DATABASE)
  const userEncoded = encodeURIComponent(username)

  return {
    tunnel: formatCommand([
      `ssh -N -L ${port}:127.0.0.1:${port}`,
      `dblab-tunnel@${host}`,
    ]),
    psql: `psql ${shellEscape(`postgresql://${userEncoded}@127.0.0.1:${port}/${dbName}`)}`,
  }
}

export const v5AgentPrompt = ({
  cloneId,
  dsn,
  target,
}: {
  cloneId: string
  dsn: string | null
  target?: CliTargetOptions
}): string => {
  const savepointCreate = v5SavepointCreateCommand(cloneId, 'before-change', target)
  const savepointRewind = v5SavepointRewindCommand(cloneId, 'before-change', target)
  const lines = [
    `Use DBLab clone "${cloneId}" as an isolated PostgreSQL sandbox.`,
    dsn ? `Connection DSN (password from PGPASSWORD env): ${dsn}` : null,
    '',
    'Before running risky DDL/DML or migrations, create a savepoint:',
    savepointCreate,
    '',
    'To rewind the clone in-place under the same DSN:',
    savepointRewind,
  ]
  return lines.filter((line): line is string => line !== null).join('\n')
}
