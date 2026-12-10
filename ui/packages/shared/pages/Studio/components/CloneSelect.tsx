import React from 'react'

import { useStudio } from '../context'
import styles from '../styles.module.scss'

export const CloneSelect = ({ label = 'Clone', inline = false }: { label?: string; inline?: boolean }) => {
  const { clones, cloneId, setCloneId } = useStudio()
  const select = (
    <select
      className={styles.select}
      value={cloneId ?? ''}
      onChange={(e) => setCloneId(e.target.value)}
      disabled={clones.length === 0}
      aria-label={label}
    >
      {clones.length === 0 && <option value="">No clones</option>}
      {clones.map((c) => (
        <option key={c.id} value={c.id}>
          {c.id}
          {c.branch ? ` · ${c.branch}` : ''}
        </option>
      ))}
    </select>
  )

  if (inline) return select
  return (
    <label className={styles.label}>
      {label}
      {select}
    </label>
  )
}
