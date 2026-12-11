/**
 * Returns true when an engine version string represents DBLab Engine >= 5.0
 * (e.g. "5.0.0", "v5.0.0-alpha.2", "5.1.3+commit").
 * Returns false for engines < 5.0 or unknown/empty version strings.
 */
export const isV5EngineVersion = (version?: string | null): boolean => {
  if (!version) return false
  const match = version.trim().match(/^v?(\d+)/i)
  if (!match) return false
  return Number.parseInt(match[1], 10) >= 5
}
