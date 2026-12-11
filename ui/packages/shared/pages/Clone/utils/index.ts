export const getCliResetCloneCommand = (cloneId: string) => {
  return `npx pgai dblab clone reset ${cloneId ? cloneId : `"<CLONE_ID>"`} --project "<PROJECT>"`
}

export const getCliDestroyCloneCommand = (cloneId: string) => {
  return `npx pgai dblab clone destroy ${cloneId ? cloneId : `"<CLONE_ID>"`} --project "<PROJECT>"`
}

// The pgai CLI takes the clone ID as a positional argument and clears protection
// with --unprotect; there is no --protected=false option.
export const getCliProtectedCloneCommand = (cloneId: string, enabled: boolean) => {
  return `npx pgai dblab clone protect ${cloneId ? cloneId : `"<CLONE_ID>"`}${
    enabled ? `` : ` --unprotect`
  } --project "<PROJECT>"`
}

export const getCreateSnapshotCommand = (cloneId: string) => {
  return `npx pgai dblab snapshot create --clone ${cloneId || '"<CLONE_ID>"'} --project "<PROJECT>"`
}
