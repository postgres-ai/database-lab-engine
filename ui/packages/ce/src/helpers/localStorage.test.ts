import { describe, it, expect, beforeEach } from 'vitest'

import { LocalStorage } from './localStorage'

describe('CE LocalStorage auth token security', () => {
  beforeEach(() => {
    window.sessionStorage.clear()
    window.localStorage.clear()
  })

  it('stores auth token in sessionStorage and never in localStorage', () => {
    const store = new LocalStorage()
    store.setAuthToken('my-secret-token')

    expect(window.sessionStorage.getItem('token')).toBe('my-secret-token')
    expect(window.localStorage.getItem('token')).toBeNull()
    expect(store.getAuthToken()).toBe('my-secret-token')
  })

  it('purges any legacy localStorage token on read, write, and remove', () => {
    const store = new LocalStorage()
    window.localStorage.setItem('token', 'legacy-persisted-token')

    expect(store.getAuthToken()).toBeNull()
    expect(window.localStorage.getItem('token')).toBeNull()

    store.setAuthToken('session-token')
    expect(window.sessionStorage.getItem('token')).toBe('session-token')
    expect(window.localStorage.getItem('token')).toBeNull()

    window.localStorage.setItem('token', 'legacy-again')
    store.removeAuthToken()
    expect(window.sessionStorage.getItem('token')).toBeNull()
    expect(window.localStorage.getItem('token')).toBeNull()
    expect(store.getAuthToken()).toBeNull()
  })
})
