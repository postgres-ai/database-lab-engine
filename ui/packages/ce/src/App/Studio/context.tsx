import { createContext, useCallback, useContext, useEffect, useState } from 'react'

import { getStudioStatus, Result, StudioStatus } from 'api/v5/client'

type StudioContextValue = {
  status: Result<StudioStatus> | null
  cloneId: string | null
  setCloneId: (id: string) => void
  reload: () => void
}

const StudioContext = createContext<StudioContextValue>({
  status: null,
  cloneId: null,
  setCloneId: () => undefined,
  reload: () => undefined,
})

export const StudioProvider = ({ children }: { children: React.ReactNode }) => {
  const [status, setStatus] = useState<Result<StudioStatus> | null>(null)
  const [cloneId, setCloneId] = useState<string | null>(null)

  const reload = useCallback(() => {
    getStudioStatus().then((result) => {
      setStatus(result)
      const first = result.data?.clones[0]?.id ?? null
      setCloneId((current) => current ?? first)
    })
  }, [])

  useEffect(reload, [reload])

  return <StudioContext.Provider value={{ status, cloneId, setCloneId, reload }}>{children}</StudioContext.Provider>
}

export const useStudio = () => {
  const ctx = useContext(StudioContext)
  const clones = ctx.status?.data?.clones ?? []
  const clone = clones.find((c) => c.id === ctx.cloneId) ?? null
  return { ...ctx, clones, clone }
}
