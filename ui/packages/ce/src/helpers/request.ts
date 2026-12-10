import {
  request as requestCore,
  RequestOptions as CoreRequestOptions,
} from '@postgres.ai/shared/helpers/request'

import { localStorage } from 'helpers/localStorage'
import { appStore } from 'stores/app'
import { API_URL_PREFIX } from 'config/env'

export type RequestOptions = CoreRequestOptions & {
  /** Explicitly suppress attaching the engine Verification-Token header. */
  omitAuth?: boolean
}

const sanitizePrefix = (prefix?: string) => (prefix ? prefix.replace(/"/g, '') : '')

const getBaseHref = () => {
  if (typeof window !== 'undefined' && window.location?.href) {
    return window.location.href
  }
  return 'http://localhost/'
}

const resolveUrl = (input: string, baseHref: string): URL | null => {
  try {
    return new URL(input, baseHref)
  } catch {
    return null
  }
}

/**
 * Returns true only when `targetUrl` resolves to the exact same origin as the
 * configured DBLab engine (`enginePrefix`). Prevents leaking Verification-Token
 * to external URLs (e.g., platform.url image catalog, protocol-relative paths,
 * or full cross-origin URLs).
 */
export const isSameEngineOrigin = (
  targetUrl: string,
  enginePrefix: string = API_URL_PREFIX,
  baseHref: string = getBaseHref(),
): boolean => {
  const engineBase = resolveUrl(sanitizePrefix(enginePrefix) || '/', baseHref)
  const resolved = resolveUrl(targetUrl, baseHref)
  if (!engineBase || !resolved) return false
  if (resolved.protocol !== 'http:' && resolved.protocol !== 'https:') return false
  return resolved.origin === engineBase.origin
}

const ADMIN_ONLY_PREFIXES = ['/admin/', '/pull/']

const ADMIN_ONLY_EXACT_PATHS = new Set([
  '/cdc/start',
  '/cdc/stop',
  '/cdc/check',
  '/cdc/approve-column',
  '/governance/policy',
])

export const isAdminOnlyPath = (rawPath: string): boolean => {
  const pathname = rawPath.split('?')[0].replace(/^\/api\/v5(?=\/)/, '')
  if (ADMIN_ONLY_PREFIXES.some((prefix) => pathname.startsWith(prefix))) return true
  return ADMIN_ONLY_EXACT_PATHS.has(pathname)
}

export const request = async (
  path: string,
  options?: RequestOptions,
  customPrefix?: string,
) => {
  const { omitAuth = false, ...coreOptions } = options ?? {}
  const prefix = customPrefix ? sanitizePrefix(customPrefix) : sanitizePrefix(API_URL_PREFIX)
  const fullUrl = `${prefix}${path}`

  const authToken = localStorage.getAuthToken()
  const sameOrigin = isSameEngineOrigin(fullUrl, API_URL_PREFIX)
  const attachAuth = Boolean(authToken) && !omitAuth && sameOrigin

  const response = await requestCore(fullUrl, {
    ...coreOptions,
    ...(attachAuth ? { redirect: 'error' as RequestRedirect } : {}),
    headers: {
      ...(attachAuth && authToken ? { 'Verification-Token': authToken } : {}),
      ...coreOptions.headers,
    },
  })

  // Only engine-origin requests govern the engine auth session.
  if (!sameOrigin || omitAuth) return response

  // Admin-only routes accept only the instance verification token, so a 401 there does not
  // invalidate a personal token that the rest of the API accepts.
  if (response.status === 401 && isAdminOnlyPath(path)) return response

  if (response.status === 401) {
    appStore.setIsInvalidAuthToken()
    localStorage.removeAuthToken()
  } else {
    appStore.setIsValidAuthToken()
  }

  return response
}
