import { createContext, useCallback, useContext, useEffect, useRef, useState } from 'react'

import { getStudioStatus, Result, StudioStatus } from 'api/v5/client'

type StudioContextValue = {
  status: Result<StudioStatus> | null
  cloneId: string | null
  setCloneId: (id: string) => void
  demoMode: boolean
  setDemoMode: (enabled: boolean) => void
  reload: () => void
}

const StudioContext = createContext<StudioContextValue>({
  status: null,
  cloneId: null,
  setCloneId: () => undefined,
  demoMode: false,
  setDemoMode: () => undefined,
  reload: () => undefined,
})

export const StudioProvider = ({ children }: { children: React.ReactNode }) => {
  const [status, setStatus] = useState<Result<StudioStatus> | null>(null)
  const [cloneId, setCloneId] = useState<string | null>(null)
  const [demoMode, setDemoMode] = useState(false)
  const generationRef = useRef(0)

  const reload = useCallback(() => {
    const gen = generationRef.current + 1
    generationRef.current = gen
    getStudioStatus({ demo: demoMode }).then((result) => {
      if (generationRef.current !== gen) return
      setStatus(result)
      const clones = result.data?.clones ?? []
      const first = clones[0]?.id ?? null
      setCloneId((current) => (current && clones.some((c) => c.id === current) ? current : first))
    })
  }, [demoMode])

  useEffect(reload, [reload])

  return (
    <StudioContext.Provider value={{ status, cloneId, setCloneId, demoMode, setDemoMode, reload }}>
      {children}
    </StudioContext.Provider>
  )
}

export const useStudio = () => {
  const ctx = useContext(StudioContext)
  const clones = ctx.status?.data?.clones ?? []
  const clone = clones.find((c) => c.id === ctx.cloneId) ?? null
  return { ...ctx, clones, clone }
}
