export const getCliCreateBranchCommand = (
  branchName: string,
  parentBranchName: string,
) => {
  const branchArg = branchName || `<BRANCH_NAME>`;
  const parentBranchArg =
    parentBranchName && parentBranchName !== `main`
      ? `--parent-branch ${parentBranchName}`
      : ``;

  return `npx pgai dblab branch create ${branchArg} ${parentBranchArg}`.trim();
};



export const getCliBranchListCommand = () => {
  return `npx pgai dblab branch list`
}
