export const getCliCreateBranchCommand = (
  branchName: string,
  parentBranchName: string,
) => {
  const branchArg = branchName || `"<BRANCH_NAME>"`;
  const parentBranchArg =
    parentBranchName && parentBranchName !== `main`
      ? `--base-branch ${parentBranchName}`
      : ``;

  return `npx pgai dblab branch create ${branchArg} ${parentBranchArg} --project "<PROJECT>"`.trim();
};



export const getCliBranchListCommand = () => {
  return `npx pgai dblab branch list --project "<PROJECT>"`
}
