export type V5HttpMethod = 'GET' | 'POST' | 'PATCH' | 'PUT' | 'DELETE'

/**
 * Host-agnostic HTTP transport for the DBLab v5 API client.
 *
 * Standalone CE binds this to `helpers/request` (direct engine HTTP + Verification-Token).
 * Platform Console binds this to `dblabApiCall` (PostgREST RPC proxy + async job channel).
 */
export type V5ApiTransport = {
  request: (method: V5HttpMethod, path: string, body?: unknown) => Promise<Response>
}

export type V5Transport = V5ApiTransport

export type LegacyRequestFn = (path: string, init?: RequestInit) => Promise<Response>

/**
 * Wrap a fetch-style `(path, init?) => Promise<Response>` function as a `V5ApiTransport`.
 * Preserves the exact call shape (`request(path, undefined)` for GET) expected by existing tests.
 */
export const createRequestTransport = (requestFn: LegacyRequestFn): V5ApiTransport => ({
  request: (method, path, body) => {
    if (method === 'GET') {
      return requestFn(path, undefined)
    }
    const init: RequestInit = { method }
    if (body !== undefined) {
      init.body = typeof body === 'string' ? body : JSON.stringify(body)
    }
    return requestFn(path, init)
  },
})

const defaultFetchTransport: V5ApiTransport = {
  request: async (method, path, body) => {
    const init: RequestInit = {
      method,
      headers: { 'Content-Type': 'application/json' },
    }
    if (method !== 'GET' && body !== undefined) {
      init.body = typeof body === 'string' ? body : JSON.stringify(body)
    }
    return window.fetch(path, init)
  },
}

let activeDefaultTransport: V5ApiTransport = defaultFetchTransport

export const setDefaultV5Transport = (transport: V5ApiTransport) => {
  activeDefaultTransport = transport
}

export const getDefaultV5Transport = (): V5ApiTransport => activeDefaultTransport
