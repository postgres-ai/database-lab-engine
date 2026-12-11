export const getCliCreateSnapshotCommand = (
  cloneID: string,
  message: string,
) => {
  return `npx pgai dblab snapshot create --clone ${cloneID || '"<CLONE_ID>"'} --message ${
    message || '"<MESSAGE>"'
  } --project "<PROJECT>"`
}
