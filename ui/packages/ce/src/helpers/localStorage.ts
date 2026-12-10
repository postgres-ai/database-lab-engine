import { LocalStorage as LocalStorageShared } from '@postgres.ai/shared/helpers/localStorage'

const AUTH_TOKEN_KEY = 'token'

const purgeLegacyLocalToken = () => {
  try {
    window.localStorage.removeItem(AUTH_TOKEN_KEY)
  } catch {
    // Ignore storage errors in restricted environments.
  }
}

export class LocalStorage extends LocalStorageShared {
  // Keep an in-memory copy as fallback when sessionStorage is unavailable.
  private memoryToken: string | null = null

  // CE keeps the verification token in sessionStorage (never localStorage) so it is
  // scoped to this browser tab and does not persist across restarts.
  getAuthToken = (): string | null => {
    purgeLegacyLocalToken()
    try {
      const stored = window.sessionStorage.getItem(AUTH_TOKEN_KEY)
      if (stored !== null) {
        this.memoryToken = stored
        return stored
      }
    } catch {
      // Fallback to in-memory token.
    }
    return this.memoryToken
  }

  setAuthToken = (value: string) => {
    this.memoryToken = value
    purgeLegacyLocalToken()
    try {
      window.sessionStorage.setItem(AUTH_TOKEN_KEY, value)
    } catch {
      // Fallback to in-memory token only.
    }
  }

  removeAuthToken = () => {
    this.memoryToken = null
    purgeLegacyLocalToken()
    try {
      window.sessionStorage.removeItem(AUTH_TOKEN_KEY)
    } catch {
      // Ignore storage errors in restricted environments.
    }
  }
}

export const localStorage = new LocalStorage()
