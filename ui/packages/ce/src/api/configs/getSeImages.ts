import { request } from 'helpers/request'

export const getSeImages = async ({
  packageGroup,
  platformUrl,
}: {
  packageGroup: string
  platformUrl?: string
}) => {
  // Never send the DBLab engine Verification-Token to the external platform image catalog.
  const response = await request(
    `/dblab_se_images?package_group=eq.${encodeURIComponent(packageGroup)}`,
    { omitAuth: true },
    platformUrl,
  )

  return {
    response: response.ok ? await response.json() : null,
    error: response.ok ? null : response,
  }
}
