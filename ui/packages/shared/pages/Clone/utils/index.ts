export const getCliResetCloneCommand = (cloneId: string) => {
  return `npx pgai dblab clone reset ${cloneId ? cloneId : `<CLONE_ID>`}`
}

export const getCliDestroyCloneCommand = (cloneId: string) => {
  return `npx pgai dblab clone destroy ${cloneId ? cloneId : `<CLONE_ID>`}`
}

export const getCliProtectedCloneCommand = (enabled: boolean) => {
  return `npx pgai dblab clone protect ${enabled ? '' : '--protected=false'}`.trim()
}

export const getCreateSnapshotCommand = (cloneId: string) => {
  return `npx pgai dblab snapshot create --clone-id ${cloneId}`
}
