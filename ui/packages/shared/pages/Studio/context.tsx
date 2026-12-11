import React, { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react'

import { createV5Client, V5Client } from '@postgres.ai/shared/v5/client'
import { getDefaultV5Transport, V5ApiTransport } from '@postgres.ai/shared/v5/transport'
import type { Result, StudioStatus } from '@postgres.ai/shared/v5/types'

export type StudioContextValue = {
  client: V5Client
  apiUrl: string
  embedded: boolean
  org?: string
  project?: string
  status: Result<StudioStatus> | null
  cloneId: string | null
  setCloneId: (id: string) => void
  demoMode: boolean
  setDemoMode: (enabled: boolean) => void
  reload: () => void
}

const fallbackClient = createV5Client(() => getDefaultV5Transport())

const StudioContext = createContext<StudioContextValue>({
  client: fallbackClient,
  apiUrl: '/api',
  embedded: false,
  org: undefined,
  project: undefined,
  status: null,
  cloneId: null,
  setCloneId: () => undefined,
  demoMode: false,
  setDemoMode: () => undefined,
  reload: () => undefined,
})

export type StudioProviderProps = {
  children: React.ReactNode
  transport?: V5ApiTransport
  apiUrl?: string
  embedded?: boolean
  org?: string
  project?: string
  initialDemoMode?: boolean
  initialCloneId?: string
}

export const StudioProvider = ({
  children,
  transport,
  apiUrl,
  embedded = false,
  org,
  project,
  initialDemoMode = false,
  initialCloneId,
}: StudioProviderProps) => {
  const client = useMemo(
    () => (transport ? createV5Client(transport) : createV5Client(() => getDefaultV5Transport())),
    [transport],
  )

  const resolvedApiUrl = useMemo(() => {
    if (apiUrl) return apiUrl
    if (typeof window !== 'undefined' && window.location?.origin) {
      return `${window.location.origin}/api`
    }
    return 'http://localhost:2345'
  }, [apiUrl])

  const [status, setStatus] = useState<Result<StudioStatus> | null>(null)
  const [cloneId, setCloneId] = useState<string | null>(initialCloneId ?? null)
  const [demoMode, setDemoMode] = useState(initialDemoMode)
  const generationRef = useRef(0)

  useEffect(() => {
    if (initialCloneId) {
      setCloneId(initialCloneId)
    }
  }, [initialCloneId])

  const reload = useCallback(() => {
    const gen = generationRef.current + 1
    generationRef.current = gen
    client.getStudioStatus({ demo: demoMode }).then((result) => {
      if (generationRef.current !== gen) return
      setStatus(result)
      const clones = result.data?.clones ?? []
      const first = clones[0]?.id ?? null
      setCloneId((current) => {
        if (initialCloneId && clones.some((c) => c.id === initialCloneId)) {
          return initialCloneId
        }
        return current && clones.some((c) => c.id === current) ? current : first
      })
    })
  }, [client, demoMode, initialCloneId])

  useEffect(reload, [reload])

  return (
    <StudioContext.Provider
      value={{
        client,
        apiUrl: resolvedApiUrl,
        embedded,
        org,
        project,
        status,
        cloneId,
        setCloneId,
        demoMode,
        setDemoMode,
        reload,
      }}
    >
      {children}
    </StudioContext.Provider>
  )
}

const EMPTY_CLONES: StudioStatus['clones'] = []

export const useStudio = () => {
  const ctx = useContext(StudioContext)
  const clones = ctx.status?.data?.clones ?? EMPTY_CLONES
  const clone = clones.find((c) => c.id === ctx.cloneId) ?? null
  return { ...ctx, clones, clone }
}
