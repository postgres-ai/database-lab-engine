import { Studio as SharedStudio, StudioProps } from '@postgres.ai/shared/pages/Studio'
import { apiUrlFromLocation } from '@postgres.ai/shared/v5/lib/mcp'

import { ceV5Transport } from 'api/v5/client'
import { API_URL_PREFIX } from 'config/env'
import { ROUTES } from 'config/routes'

export * from '@postgres.ai/shared/pages/Studio'

export const Studio = (props: StudioProps = {}) => (
  <SharedStudio
    transport={ceV5Transport}
    apiUrl={apiUrlFromLocation(window.location, API_URL_PREFIX)}
    basePath={ROUTES.STUDIO.path}
    {...props}
  />
)
