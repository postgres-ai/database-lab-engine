import { describe, it, expect, vi, beforeEach } from 'vitest'

const { requestCore, removeAuthToken, setIsInvalidAuthToken, setIsValidAuthToken } = vi.hoisted(() => ({
  requestCore: vi.fn(),
  removeAuthToken: vi.fn(),
  setIsInvalidAuthToken: vi.fn(),
  setIsValidAuthToken: vi.fn(),
}))

vi.mock('@postgres.ai/shared/helpers/request', () => ({ request: requestCore }))
vi.mock('helpers/localStorage', () => ({ localStorage: { getAuthToken: () => 'secret-token', removeAuthToken } }))
vi.mock('stores/app', () => ({ appStore: { setIsInvalidAuthToken, setIsValidAuthToken } }))
vi.mock('config/env', () => ({ API_URL_PREFIX: '' }))

import { isSameEngineOrigin, request } from 'helpers/request'
import { getSeImages } from 'api/configs/getSeImages'

describe('request', () => {
  beforeEach(() => vi.clearAllMocks())

  const cases: { name: string; path: string; status: number; wantLogout: boolean }[] = [
    { name: '401 on a regular route invalidates the session', path: '/status', status: 401, wantLogout: true },
    { name: '401 on /cdc/status invalidates the session', path: '/cdc/status', status: 401, wantLogout: true },
    { name: '401 on an admin route keeps the session', path: '/admin/config', status: 401, wantLogout: false },
    { name: '401 on /pull/remotes keeps the session', path: '/pull/remotes', status: 401, wantLogout: false },
    { name: '401 on /pull/manifest/main keeps the session', path: '/pull/manifest/main', status: 401, wantLogout: false },
    { name: '401 on /api/v5/pull/sync keeps the session', path: '/api/v5/pull/sync', status: 401, wantLogout: false },
    { name: '401 on /cdc/start keeps the session', path: '/cdc/start', status: 401, wantLogout: false },
    { name: '401 on /cdc/stop keeps the session', path: '/cdc/stop', status: 401, wantLogout: false },
    { name: '401 on /cdc/check keeps the session', path: '/cdc/check', status: 401, wantLogout: false },
    { name: '401 on /cdc/approve-column keeps the session', path: '/cdc/approve-column', status: 401, wantLogout: false },
    { name: '401 on /governance/policy keeps the session', path: '/governance/policy', status: 401, wantLogout: false },
    { name: '200 on an admin route keeps the session', path: '/admin/config', status: 200, wantLogout: false },
  ]

  cases.forEach((tc) => {
    it(tc.name, async () => {
      requestCore.mockResolvedValue({ status: tc.status })

      const response = await request(tc.path)

      expect(response.status).toBe(tc.status)
      expect(removeAuthToken).toHaveBeenCalledTimes(tc.wantLogout ? 1 : 0)
      expect(setIsInvalidAuthToken).toHaveBeenCalledTimes(tc.wantLogout ? 1 : 0)
    })
  })

  it('attaches Verification-Token and redirect: error for same-origin engine requests', async () => {
    requestCore.mockResolvedValue({ status: 200 })

    await request('/status')

    expect(requestCore).toHaveBeenCalledWith(
      '/status',
      expect.objectContaining({
        redirect: 'error',
        headers: expect.objectContaining({
          'Verification-Token': 'secret-token',
        }),
      }),
    )
  })

  it('never sends Verification-Token to cross-origin customPrefix and does not log out on 401', async () => {
    requestCore.mockResolvedValue({ status: 401 })

    await request('/dblab_se_images', {}, 'https://postgres.ai/api/general')

    const [url, opts] = requestCore.mock.calls[0]
    expect(url).toBe('https://postgres.ai/api/general/dblab_se_images')
    expect(opts.headers['Verification-Token']).toBeUndefined()
    expect(opts.redirect).toBeUndefined()
    expect(removeAuthToken).not.toHaveBeenCalled()
    expect(setIsInvalidAuthToken).not.toHaveBeenCalled()
  })

  it('never sends Verification-Token to protocol-relative or absolute cross-origin paths', async () => {
    requestCore.mockResolvedValue({ status: 200 })

    await request('//evil.example/steal')
    expect(requestCore.mock.calls[0][1].headers['Verification-Token']).toBeUndefined()

    await request('https://evil.example/steal')
    expect(requestCore.mock.calls[1][1].headers['Verification-Token']).toBeUndefined()
  })

  it('getSeImages never sends Verification-Token to platformUrl or same-origin catalog', async () => {
    requestCore.mockResolvedValue({ ok: true, status: 200, json: async () => [] })

    await getSeImages({ packageGroup: 'pg18', platformUrl: 'https://postgres.ai/api/general' })
    expect(requestCore.mock.calls[0][0]).toBe('https://postgres.ai/api/general/dblab_se_images?package_group=eq.pg18')
    expect(requestCore.mock.calls[0][1].headers['Verification-Token']).toBeUndefined()

    await getSeImages({ packageGroup: 'pg18' })
    expect(requestCore.mock.calls[1][1].headers['Verification-Token']).toBeUndefined()
  })

  it('compares origins accurately across configured engine prefixes', () => {
    expect(isSameEngineOrigin('/status', '/api', 'https://dblab.local:2345/studio')).toBe(true)
    expect(isSameEngineOrigin('https://dblab.local:2345/api/status', '/api', 'https://dblab.local:2345/studio')).toBe(true)
    expect(isSameEngineOrigin('https://engine.internal:2345/status', 'https://engine.internal:2345', 'https://ui.local')).toBe(true)
    expect(isSameEngineOrigin('https://postgres.ai/api/general/images', 'https://engine.internal:2345', 'https://ui.local')).toBe(false)
    expect(isSameEngineOrigin('javascript:alert(1)', '/api', 'https://dblab.local:2345/studio')).toBe(false)
  })
})
