import { describe, it, expect, beforeEach } from 'vitest'

import { LocalStorage } from './localStorage'

describe('Shared LocalStorage backward compatibility', () => {
  beforeEach(() => {
    window.sessionStorage.clear()
    window.localStorage.clear()
  })

  it('reads, writes, and removes auth token in localStorage for Platform Console compatibility', () => {
    const store = new LocalStorage()
    store.setAuthToken('platform-token')

    expect(window.localStorage.getItem('token')).toBe('platform-token')
    expect(window.sessionStorage.getItem('token')).toBeNull()
    expect(store.getAuthToken()).toBe('platform-token')

    store.removeAuthToken()
    expect(window.localStorage.getItem('token')).toBeNull()
    expect(store.getAuthToken()).toBeNull()
  })

  it('preserves pre-existing localStorage tokens on read', () => {
    const store = new LocalStorage()
    window.localStorage.setItem('token', 'existing-console-token')

    expect(store.getAuthToken()).toBe('existing-console-token')
    expect(window.localStorage.getItem('token')).toBe('existing-console-token')
  })
})
