import { request } from 'helpers/request'
import { createRequestTransport, setDefaultV5Transport } from '@postgres.ai/shared/v5/transport'

export const ceV5Transport = createRequestTransport(request)

// Register CE's direct HTTP transport as the default transport for top-level v5 client calls.
setDefaultV5Transport(ceV5Transport)

export * from '@postgres.ai/shared/v5/client'
