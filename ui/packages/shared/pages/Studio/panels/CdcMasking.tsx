import React, { useCallback, useEffect, useRef, useState } from 'react'
import cn from 'classnames'
import { isMap, isSeq, parseDocument } from 'yaml'

import type {
  CDCPreflightReport,
  CDCStatus,
  MaskingDiscoverFinding,
  MaskingDiscoverResponse,
  MaskingSubsetPlanResponse,
  MaskingValidateResponse,
  Source,
} from '@postgres.ai/shared/v5/types'
import { DEFAULT_MASKING_YAML, DEFAULT_SCHEMA_JSON, parseHoldReasons } from '@postgres.ai/shared/v5/lib/cdc'
import { relativeTime } from '@postgres.ai/shared/v5/lib/checkpoints'
import { formatBytes } from '@postgres.ai/shared/v5/lib/plan'

import { btn, Card, CodeBlock, ErrorNotice, Meter, Pill, SourceBadge, StatCard } from '../components'
import { useStudio } from '../context'
import styles from '../styles.module.scss'

const MASKING_TRANSFORMS = [
  'format_preserving_email',
  'format_preserving_phone',
  'format_preserving_ssn',
  'format_preserving_name',
  'salted_hash',
  'redact',
  'nullify',
  'auto_obfuscate',
]

const formatCdcState = (state?: string, running?: boolean): string => {
  const normalized = (state || '').trim().toLowerCase()
  if (normalized === 'streaming') return 'replicating'
  if (normalized) return normalized
  return running ? 'replicating' : 'idle'
}

const formatTimeLag = (cdc: CDCStatus): string | null => {
  const lastEventMs = cdc.last_event_at ? Date.parse(cdc.last_event_at) : NaN
  if (Number.isNaN(lastEventMs)) return null
  const refMs = cdc.last_sample_at ? Date.parse(cdc.last_sample_at) : Date.now()
  const diffSec = Math.max(0, Math.round((refMs - lastEventMs) / 1000))
  if (diffSec < 1) return '< 1s'
  if (diffSec < 60) return `${diffSec}s`
  const mins = Math.floor(diffSec / 60)
  const secs = diffSec % 60
  if (mins < 60) return secs > 0 ? `${mins}m ${secs}s` : `${mins}m`
  const hrs = Math.floor(mins / 60)
  const remMins = mins % 60
  return remMins > 0 ? `${hrs}h ${remMins}m` : `${hrs}h`
}

export const CdcMasking = () => {
  const { client, demoMode, setDemoMode, status } = useStudio()

  // Live CDC telemetry & controls
  const [cdc, setCdc] = useState<CDCStatus | null>(null)
  const [cdcSource, setCdcSource] = useState<Source | null>(null)
  const [cdcError, setCdcError] = useState<string | null>(null)
  const [cdcBusy, setCdcBusy] = useState(false)
  const [autoRefresh, setAutoRefresh] = useState(true)
  const [refreshing, setRefreshing] = useState(false)
  const [lastUpdatedAt, setLastUpdatedAt] = useState<Date | null>(null)

  // Start / Preflight form
  const [sourceDsn, setSourceDsn] = useState('postgresql://repl@prod-primary:5432/app?sslmode=require')
  const [targetDsn, setTargetDsn] = useState('postgresql://postgres@localhost:5432/app')
  const [selectedPool, setSelectedPool] = useState('')
  const pools = status?.source === (demoMode ? 'demo' : 'live') ? status.data?.pools ?? [] : []
  const pool = pools.includes(selectedPool) ? selectedPool : pools.length === 1 ? pools[0] : ''
  const [slotName, setSlotName] = useState('dblab_cdc_slot')
  const [publicationName, setPublicationName] = useState('dblab_pub')
  const [preflight, setPreflight] = useState<CDCPreflightReport | null>(null)

  // Quarantine approval queue
  const [approveTable, setApproveTable] = useState('')
  const [approveColumn, setApproveColumn] = useState('')
  const [ruleChoices, setRuleChoices] = useState<Record<string, string>>({})
  const [passThroughWarningKey, setPassThroughWarningKey] = useState<string | null>(null)
  const [quarantineNote, setQuarantineNote] = useState<string | null>(null)

  // Masking YAML validator / PII discovery / subset planner
  const [maskingYaml, setMaskingYaml] = useState(DEFAULT_MASKING_YAML)
  const [schemaJson, setSchemaJson] = useState(DEFAULT_SCHEMA_JSON)
  const [maskingBusy, setMaskingBusy] = useState(false)
  const [maskingError, setMaskingError] = useState<string | null>(null)
  const [validateResult, setValidateResult] = useState<MaskingValidateResponse | null>(null)
  const [discoverResult, setDiscoverResult] = useState<MaskingDiscoverResponse | null>(null)
  const [subsetResult, setSubsetResult] = useState<MaskingSubsetPlanResponse | null>(null)

  const cdcGenRef = useRef(0)

  const tryDemo = !demoMode ? () => setDemoMode(true) : undefined

  const loadCdc = useCallback(
    (silent = false) => {
      const gen = cdcGenRef.current + 1
      cdcGenRef.current = gen
      if (!silent) setRefreshing(true)
      client.getCDCStatus({ demo: demoMode }).then((r) => {
        if (cdcGenRef.current !== gen) return
        setRefreshing(false)
        setCdcSource(r.source)
        setCdcError(r.error)
        setCdc(r.data)
        if (r.data) {
          setLastUpdatedAt(new Date())
          if (r.data.slot_name) setSlotName((prev) => (prev === 'dblab_cdc_slot' ? r.data!.slot_name! : prev))
          if (r.data.publication) setPublicationName((prev) => (prev === 'dblab_pub' ? r.data!.publication! : prev))
        }
      })
    },
    [client, demoMode],
  )

  useEffect(() => {
    cdcGenRef.current += 1
    setCdc(null)
    setCdcSource(null)
    setCdcError(null)
    setPreflight(null)
    setQuarantineNote(null)
    setPassThroughWarningKey(null)
    setMaskingError(null)
    setValidateResult(null)
    setDiscoverResult(null)
    setSubsetResult(null)
    loadCdc(false)
  }, [loadCdc])

  useEffect(() => {
    if (!autoRefresh || !cdc?.running || demoMode) return undefined
    const timer = window.setInterval(() => {
      loadCdc(true)
    }, 5000)
    return () => window.clearInterval(timer)
  }, [autoRefresh, cdc?.running, demoMode, loadCdc])

  const parseSchemaInput = (): { schema?: unknown; error: string | null } => {
    if (!schemaJson.trim()) return { error: null }
    try {
      return { schema: JSON.parse(schemaJson), error: null }
    } catch {
      return { error: 'Schema JSON is not valid JSON' }
    }
  }

  const onCheckPreflight = async () => {
    setCdcBusy(true)
    setCdcError(null)
    const r = await client.checkCDC(
      {
        pool,
        source_dsn: sourceDsn,
        target_dsn: targetDsn,
        slot_name: slotName,
        publication_name: publicationName,
        masking_config_yaml: maskingYaml,
      },
      { demo: demoMode },
    )
    setCdcBusy(false)
    setCdcSource(r.source)
    if (r.error) setCdcError(r.error)
    else setPreflight(r.data)
  }

  const onStartCdc = async () => {
    setCdcBusy(true)
    setCdcError(null)
    const r = await client.startCDC(
      {
        pool,
        source_dsn: sourceDsn,
        target_dsn: targetDsn,
        slot_name: slotName,
        publication_name: publicationName,
        create_publication: true,
        create_slot: true,
        run_initial_copy: true,
        masking_config_yaml: maskingYaml,
      },
      { demo: demoMode },
    )
    setCdcBusy(false)
    setCdcSource(r.source)
    if (r.error) setCdcError(r.error)
    else if (r.data) setCdc(r.data)
  }

  const onStopCdc = async () => {
    setCdcBusy(true)
    setCdcError(null)
    const r = await client.stopCDC({ drop_slot: false, drop_publication: false }, { demo: demoMode })
    setCdcBusy(false)
    setCdcSource(r.source)
    if (r.error) setCdcError(r.error)
    else if (r.data) setCdc(r.data)
  }

  const onApproveColumn = async (table: string, column: string, mode: 'rule' | 'passthrough') => {
    const trimmedTable = table.trim()
    const trimmedColumn = column.trim()
    if (!trimmedTable || !trimmedColumn || cdcBusy) return
    const key = `${trimmedTable}.${trimmedColumn}`
    const transform = ruleChoices[key] || 'redact'
    let updatedDraft: string | undefined
    if (mode === 'rule') {
      const draft = parseDocument(maskingYaml)
      const rules = draft.get('rules', true)
      if (draft.errors.length || !isMap(draft.contents) || (rules != null && !isSeq(rules))) {
        setCdcError('Correct the masking YAML before adding an approval rule.')
        return
      }

      const rule = { table: trimmedTable, column: trimmedColumn, transform }
      if (isSeq(rules)) rules.add(draft.createNode(rule))
      else draft.set('rules', [rule])
      updatedDraft = draft.toString()
    }
    setPassThroughWarningKey(null)
    setCdcBusy(true)
    setCdcError(null)
    const r = await client.approveCDCColumn(trimmedTable, trimmedColumn, {
      demo: demoMode,
      ...(mode === 'rule' ? { rule: transform } : { allowUnmasked: true }),
      resume: true,
    })
    setCdcBusy(false)
    setCdcSource(r.source)
    if (r.error) {
      setCdcError(r.error)
      return
    }
    if (updatedDraft !== undefined) {
      setMaskingYaml(updatedDraft)
      setQuarantineNote(`Added ${transform} rule for ${key} to YAML draft and approved column to resume promotion.`)
    } else {
      setQuarantineNote(`Approved pass-through for ${key} (unmasked). Verify this column contains no PII.`)
    }
    if (r.data) setCdc(r.data)
  }

  const onValidateMasking = async () => {
    const parsed = parseSchemaInput()
    if (parsed.error) {
      setMaskingError(parsed.error)
      return
    }
    setMaskingBusy(true)
    setMaskingError(null)
    const r = await client.validateMasking(maskingYaml, parsed.schema, { demo: demoMode })
    setMaskingBusy(false)
    if (r.error) setMaskingError(r.error)
    else setValidateResult(r.data)
  }

  const onDiscoverPii = async () => {
    const parsed = parseSchemaInput()
    if (parsed.error || !parsed.schema) {
      setMaskingError(parsed.error ?? 'Provide a JSON schema to run PII discovery')
      return
    }
    setMaskingBusy(true)
    setMaskingError(null)
    const r = await client.discoverMaskingPII(parsed.schema, maskingYaml, { demo: demoMode })
    setMaskingBusy(false)
    if (r.error) setMaskingError(r.error)
    else setDiscoverResult(r.data)
  }

  const onPlanSubset = async () => {
    const parsed = parseSchemaInput()
    if (parsed.error || !parsed.schema) {
      setMaskingError(parsed.error ?? 'Provide a JSON schema to compute a subset plan')
      return
    }
    setMaskingBusy(true)
    setMaskingError(null)
    const r = await client.planMaskingSubset(maskingYaml, parsed.schema, { demo: demoMode })
    setMaskingBusy(false)
    if (r.error) setMaskingError(r.error)
    else setSubsetResult(r.data)
  }

  const heldColumns = parseHoldReasons(cdc?.hold_reasons)
  const validationSHA = validateResult?.provenance?.masking_policy_sha ?? validateResult?.masking_policy_sha ?? validateResult?.policy_sha
  const walLimit = cdc?.max_slot_wal_keep_bytes ?? 0
  const lagPct = cdc?.lag_percent ?? 0
  const lagTone = cdc?.slot_lost || lagPct >= 80 ? 'bad' : lagPct >= 50 ? 'warn' : 'ok'
  const timeLag = cdc ? formatTimeLag(cdc) : null
  const discoveries: MaskingDiscoverFinding[] =
    discoverResult?.findings ?? discoverResult?.candidates ?? discoverResult?.columns ?? []

  return (
    <div className={styles.stack}>
      <Card
        title="Logical replication & slot health"
        description="Monitor replication lag, slot guard, DDL capture, and masking provenance."
        actions={
          <div className={styles.row}>
            {cdc?.running && !demoMode && (
              <button
                type="button"
                className={btn(undefined, 'small')}
                onClick={() => setAutoRefresh((prev) => !prev)}
                aria-pressed={autoRefresh}
              >
                <span
                  className={cn(styles.statusDot, autoRefresh ? styles.statusDotOn : styles.statusDotOff)}
                  aria-hidden="true"
                />
                {autoRefresh ? 'Auto-refresh: 5s' : 'Auto-refresh: off'}
              </button>
            )}
            <button
              type="button"
              className={btn(undefined, 'small')}
              onClick={() => loadCdc(false)}
              disabled={refreshing || cdcBusy}
            >
              {refreshing ? 'Refreshing…' : 'Refresh'}
            </button>
            {cdcSource && <SourceBadge source={cdcSource} />}
          </div>
        }
      >
        <ErrorNotice error={cdcError} onTryDemo={tryDemo} />
        {cdc === null && !cdcError && (
          <div
            className={styles.stack}
            data-testid="cdc-loading-skeleton"
            aria-busy="true"
            aria-label="Loading replication status"
          >
            <div className={styles.statsGrid}>
              {[0, 1, 2, 3].map((idx) => (
                <div key={idx} className={styles.statCard} aria-hidden="true">
                  <span className={styles.skeletonBar} style={{ width: '56%', height: 12, margin: '2px 0' }} />
                  <span className={styles.skeletonBar} style={{ width: '72%', height: 22, margin: '4px 0' }} />
                  <span className={styles.skeletonBar} style={{ width: '64%', height: 13, margin: '2.5px 0' }} />
                </div>
              ))}
            </div>
            <div className={styles.row} aria-hidden="true">
              <span className={styles.skeletonPill} style={{ width: 92 }} />
              <span className={styles.skeletonPill} style={{ width: 104 }} />
              <span className={styles.skeletonPill} style={{ width: 132 }} />
            </div>
          </div>
        )}
        {cdc && (
          <>
            <div className={styles.statsGrid}>
              <StatCard
                label="Replication State"
                value={formatCdcState(cdc.state, cdc.running)}
                sub={cdc.running ? `slot ${cdc.slot_name || '—'}` : 'Consumer stopped'}
                testId="cdc-state"
              />
              <StatCard
                label="Replication Lag"
                value={timeLag ? `${timeLag} · ${formatBytes(cdc.lag_bytes)}` : formatBytes(cdc.lag_bytes)}
                sub={walLimit > 0 ? `${lagPct.toFixed(1)}% of ${formatBytes(walLimit)} WAL limit` : 'No WAL limit configured'}
              />
              <StatCard
                label="Events Applied"
                value={(cdc.events_applied ?? 0).toLocaleString()}
                sub={`DDL seen: ${cdc.ddl_events_seen ?? 0} (${cdc.ddl_capture_mode || 'event_trigger'})`}
              />
              <StatCard
                label="Applied LSN"
                value={cdc.applied_lsn || '—'}
                sub={
                  cdc.last_event_at
                    ? `last event ${relativeTime(cdc.last_event_at)}${lastUpdatedAt ? ` · polled ${lastUpdatedAt.toLocaleTimeString()}` : ''}`
                    : 'No events yet'
                }
              />
            </div>

            <div className={styles.stack}>
              <div className={styles.row}>
                <Pill tone={cdc.running ? 'ok' : 'neutral'}>{cdc.running ? 'replicating' : 'stopped'}</Pill>
                <Pill tone={cdc.slot_lost ? 'bad' : 'ok'}>{cdc.slot_lost ? 'slot lost' : 'slot healthy'}</Pill>
                {cdc.held_promotion && (
                  <Pill tone="warn" testId="cdc-held-badge">
                    snapshot promotion held ({heldColumns.length})
                  </Pill>
                )}
                {cdc.provenance?.masking_policy_sha && (
                  <Pill tone="info" plain title={cdc.provenance.masking_policy_sha}>
                    policy_sha {cdc.provenance.masking_policy_sha.slice(0, 12)}
                  </Pill>
                )}
              </div>
              {walLimit > 0 && <Meter ratio={Math.min(1, lagPct / 100)} tone={lagTone} label="CDC slot WAL lag percentage" />}
            </div>
          </>
        )}

        <hr className={styles.divider} />

        <div className={styles.splitEven}>
          <label className={styles.label}>
            Source DSN
            <input
              className={styles.input}
              aria-label="CDC source DSN"
              value={sourceDsn}
              onChange={(e) => setSourceDsn(e.target.value)}
            />
          </label>
          <label className={styles.label}>
            Target DSN
            <input
              className={styles.input}
              aria-label="CDC target DSN"
              value={targetDsn}
              onChange={(e) => setTargetDsn(e.target.value)}
            />
          </label>
        </div>
        <div className={styles.row}>
          <label className={styles.label}>
            Slot name
            <input className={styles.input} aria-label="CDC slot name" value={slotName} onChange={(e) => setSlotName(e.target.value)} />
          </label>
          <label className={styles.label}>
            Publication
            <input
              className={styles.input}
              aria-label="CDC publication name"
              value={publicationName}
              onChange={(e) => setPublicationName(e.target.value)}
            />
          </label>
          <label className={styles.label}>
            Pool
            <select className={styles.input} value={pool} onChange={(event) => setSelectedPool(event.target.value)}>
              <option value="">Select a pool</option>
              {pools.map((name) => <option key={name} value={name}>{name}</option>)}
            </select>
          </label>
          <span className={styles.spacer} />
          <div className={styles.row} style={{ alignSelf: 'flex-end' }}>
            <button
              type="button"
              className={btn()}
              onClick={onCheckPreflight}
              disabled={cdcBusy || !pool}
              title="Tests connectivity using the Source DSN and Target DSN entered above"
            >
              Preflight check
            </button>
            {cdc?.running ? (
              <button type="button" className={btn('danger')} onClick={onStopCdc} disabled={cdcBusy}>
                Stop CDC
              </button>
            ) : (
              <button type="button" className={btn('primary')} onClick={onStartCdc} disabled={cdcBusy || !pool}>
                Start CDC
              </button>
            )}
          </div>
        </div>
        <span className={styles.muted}>
          Preflight check tests the Source DSN and Target DSN entered above (replace the example hostnames with your real endpoints).
        </span>

        {preflight && (
          <div className={styles.subPanel} data-testid="cdc-preflight">
            <div className={styles.row}>
              <strong>Preflight report</strong>
              <Pill tone={preflight.ready || preflight.ok ? 'ok' : 'warn'}>
                {preflight.ready || preflight.ok ? 'ready' : 'issues found'}
              </Pill>
            </div>
            {(preflight.checks ?? []).map((chk, idx) => (
              <div key={`${chk.name || chk.check || idx}`} className={styles.row}>
                <Pill tone={chk.status === 'pass' ? 'ok' : chk.status === 'warn' ? 'warn' : 'bad'} plain>
                  {chk.name || chk.check || `check ${idx + 1}`}
                </Pill>
                <span className={styles.muted}>{chk.message || chk.detail || chk.status}</span>
              </div>
            ))}
          </div>
        )}
      </Card>

      <Card
        eyebrow="PII Quarantine Approval Queue"
        title="Held columns awaiting review"
        description="Under fail_closed drift policy, newly added columns hold snapshot promotion until you attach a masking rule or explicitly approve pass-through."
      >
        {quarantineNote && (
          <div className={cn(styles.notice, styles.okNotice)} role="status">
            {quarantineNote}
          </div>
        )}

        {heldColumns.length === 0 ? (
          <div className={styles.notice} data-testid="quarantine-empty">
            No columns held in PII quarantine. Snapshot promotion is clear.
          </div>
        ) : (
          <div className={styles.stack} data-testid="quarantine-queue">
            {heldColumns.map((item) => {
              const key = item.table && item.column ? `${item.table}.${item.column}` : item.reason
              const chosenRule = ruleChoices[key] || 'redact'
              const confirmingPass = passThroughWarningKey === key
              return (
                <div key={key} className={styles.subPanel} data-testid={`quarantine-item-${key}`}>
                  <div className={styles.row}>
                    <Pill tone="warn">held</Pill>
                    {item.table && item.column ? (
                      <code className={styles.num}>
                        {item.table}.{item.column}
                      </code>
                    ) : null}
                    <span className={styles.muted}>{item.reason}</span>
                  </div>
                  {item.table && item.column && (
                    <div className={styles.row}>
                      <select
                        className={styles.select}
                        aria-label={`Masking rule for ${key}`}
                        value={chosenRule}
                        onChange={(e) => setRuleChoices((prev) => ({ ...prev, [key]: e.target.value }))}
                      >
                        {MASKING_TRANSFORMS.map((t) => (
                          <option key={t} value={t}>
                            {t}
                          </option>
                        ))}
                      </select>
                      <button
                        type="button"
                        className={btn('primary', 'small')}
                        disabled={cdcBusy}
                        onClick={() => onApproveColumn(item.table, item.column, 'rule')}
                      >
                        Approve with rule & resume
                      </button>
                      {!confirmingPass ? (
                        <button
                          type="button"
                          className={btn('danger', 'small')}
                          disabled={cdcBusy}
                          onClick={() => setPassThroughWarningKey(key)}
                        >
                          Pass-through (unmasked)
                        </button>
                      ) : (
                        <div className={cn(styles.notice, styles.warnNotice)}>
                          <span>Warning: raw values will be copied unmasked into snapshots.</span>
                          <button
                            type="button"
                            className={btn('danger', 'small')}
                            disabled={cdcBusy}
                            onClick={() => onApproveColumn(item.table, item.column, 'passthrough')}
                          >
                            Confirm pass-through & resume
                          </button>
                          <button
                            type="button"
                            className={btn(undefined, 'small')}
                            onClick={() => setPassThroughWarningKey(null)}
                          >
                            Cancel
                          </button>
                        </div>
                      )}
                    </div>
                  )}
                </div>
              )
            })}
          </div>
        )}

        <form
          className={styles.row}
          onSubmit={(e) => {
            e.preventDefault()
            onApproveColumn(approveTable, approveColumn, 'rule')
          }}
        >
          <input
            className={styles.input}
            aria-label="Manual approve table"
            placeholder="Manual table (e.g. public.users)"
            value={approveTable}
            onChange={(e) => setApproveTable(e.target.value)}
          />
          <input
            className={styles.input}
            aria-label="Manual approve column"
            placeholder="Column name"
            value={approveColumn}
            onChange={(e) => setApproveColumn(e.target.value)}
          />
          <select
            className={styles.select}
            aria-label="Manual masking rule"
            value={ruleChoices[`${approveTable.trim()}.${approveColumn.trim()}`] || 'redact'}
            onChange={(e) => {
              const key = `${approveTable.trim()}.${approveColumn.trim()}`
              setRuleChoices((prev) => ({ ...prev, [key]: e.target.value }))
            }}
          >
            {MASKING_TRANSFORMS.map((transform) => (
              <option key={transform} value={transform}>
                {transform}
              </option>
            ))}
          </select>
          <button
            type="submit"
            className={btn(undefined, 'small')}
            disabled={cdcBusy || !approveTable.trim() || !approveColumn.trim()}
          >
            Approve with masking rule & resume
          </button>
        </form>
      </Card>

      <Card
        eyebrow="Unified PII Masking & Subsetting"
        title="Masking YAML validator, PII discovery & subset planner"
        description="Validate GitOps masking YAML, auto-discover unmasked PII columns, and compute FK-closed subsetting plans."
      >
        <div className={styles.splitEven}>
          <label className={styles.label}>
            Masking YAML
            <textarea
              className={styles.textarea}
              aria-label="Masking YAML"
              spellCheck={false}
              value={maskingYaml}
              onChange={(e) => setMaskingYaml(e.target.value)}
            />
          </label>
          <label className={styles.label}>
            Schema JSON (sample — paste your introspected schema)
            <textarea
              className={styles.textarea}
              aria-label="Schema JSON"
              spellCheck={false}
              value={schemaJson}
              onChange={(e) => setSchemaJson(e.target.value)}
            />
          </label>
        </div>
        <div className={styles.row}>
          <button type="button" className={btn('primary')} onClick={onValidateMasking} disabled={maskingBusy}>
            Validate YAML
          </button>
          <button type="button" className={btn()} onClick={onDiscoverPii} disabled={maskingBusy}>
            Discover PII columns
          </button>
          <button type="button" className={btn()} onClick={onPlanSubset} disabled={maskingBusy}>
            Plan FK subset
          </button>
        </div>
        <ErrorNotice error={maskingError} onTryDemo={tryDemo} />

        {validateResult && (
          <div className={styles.subPanel} data-testid="masking-validate-result">
            <div className={styles.row}>
              <Pill tone={validateResult.valid !== false && !(validateResult.errors?.length) ? 'ok' : 'bad'}>
                {validateResult.valid !== false && !(validateResult.errors?.length) ? 'valid YAML' : 'invalid YAML'}
              </Pill>
              {validationSHA && (
                <Pill tone="info" plain>
                  sha {validationSHA.slice(0, 16)}
                </Pill>
              )}
            </div>
            <CodeBlock title="POST /masking/validate" code={JSON.stringify(validateResult, null, 2)} />
          </div>
        )}

        {discoverResult && (
          <div className={styles.subPanel} data-testid="masking-discover-result">
            <span className={styles.eyebrow}>
              Discovered PII candidates ({discoveries.length}) · evaluated against the Schema JSON above via POST /masking/discover
            </span>
            {discoveries.length > 0 ? (
              <table className={styles.table}>
                <thead>
                  <tr>
                    <th>Column</th>
                    <th>Category</th>
                    <th>Recommended transform</th>
                    <th>Coverage</th>
                  </tr>
                </thead>
                <tbody>
                  {discoveries.map((f, idx) => (
                    <tr key={`${f.table}.${f.column}-${idx}`}>
                      <td>
                        <code className={styles.num}>
                          {f.table ? `${f.table}.` : ''}
                          {f.column}
                        </code>
                      </td>
                      <td>{f.category || f.pii_type || 'pii'}</td>
                      <td>
                        <code className={styles.num}>{f.recommended_transform || f.transform || 'redact'}</code>
                      </td>
                      <td>
                        {f.covered === undefined ? '—' : <Pill tone={f.covered ? 'ok' : 'warn'}>{f.covered ? 'covered' : 'uncovered'}</Pill>}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            ) : (
              <CodeBlock title="POST /masking/discover" code={JSON.stringify(discoverResult, null, 2)} />
            )}
          </div>
        )}

        {subsetResult && (
          <div className={styles.subPanel} data-testid="masking-subset-result">
            <span className={styles.eyebrow}>Subset plan</span>
            <CodeBlock title="POST /masking/subset-plan" code={JSON.stringify(subsetResult, null, 2)} />
          </div>
        )}
      </Card>
    </div>
  )
}
