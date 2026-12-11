export const getCliCreateSnapshotCommand = (
  cloneID: string,
  message: string,
) => {
  return `npx pgai dblab snapshot create --clone-id ${cloneID || '<CLONE_ID>'} --message ${
    message || '<MESSAGE>'
  }`
}
