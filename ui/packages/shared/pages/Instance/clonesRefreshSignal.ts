const dirtyInstances = new Set<string>()

export const markInstanceClonesDirty = (instanceId: string) => {
  dirtyInstances.add(instanceId)
}

export const consumeInstanceClonesDirty = (instanceId: string): boolean => {
  if (!dirtyInstances.has(instanceId)) return false
  dirtyInstances.delete(instanceId)
  return true
}

export const hasInstanceClonesDirty = (instanceId: string): boolean =>
  dirtyInstances.has(instanceId)
