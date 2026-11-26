import { useStudio } from 'App/Studio/context'

import styles from '../styles.module.scss'

export const CloneSelect = ({ label = 'Clone' }: { label?: string }) => {
  const { clones, cloneId, setCloneId } = useStudio()

  return (
    <label className={styles.label}>
      {label}
      <select
        className={styles.select}
        value={cloneId ?? ''}
        onChange={(e) => setCloneId(e.target.value)}
        disabled={clones.length === 0}
      >
        {clones.length === 0 && <option value="">No clones yet</option>}
        {clones.map((c) => (
          <option key={c.id} value={c.id}>
            {c.id}
            {c.branch ? ` · ${c.branch}` : ''}
          </option>
        ))}
      </select>
    </label>
  )
}
