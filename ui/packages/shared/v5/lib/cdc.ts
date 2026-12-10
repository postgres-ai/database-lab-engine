export type QuarantinedColumn = {
  table: string
  column: string
  reason: string
}

/**
 * Extracts table/column pairs held for PII review from CDC hold_reasons strings.
 * Matches engine hold reason shapes explicitly:
 * - `new unmapped column <schema>.<table>.<column> ...` / `unreviewed column <schema>.<table>.<column>`
 * - `<schema>.<table>.<column> is held`
 * - `quarantined: <table>.<column>` / `column <table>.<column>`
 * Table-level holds such as `unknown table <schema>.<table> detected under fail_closed policy...`
 * are preserved as generic hold reasons without misparsing `schema.table` as `public.schema.table`.
 */
export const parseHoldReasons = (holdReasons?: string[] | null): QuarantinedColumn[] => {
  if (!Array.isArray(holdReasons) || holdReasons.length === 0) return []
  const seen = new Set<string>()
  const result: QuarantinedColumn[] = []

  holdReasons.forEach((raw) => {
    const text = String(raw || '').trim()
    if (!text) return

    // Table-level fail_closed hold (e.g. "unknown table public.orders detected under fail_closed policy...")
    if (/\bunknown\s+table\b/i.test(text)) {
      if (!seen.has(text)) {
        seen.add(text)
        result.push({ table: '', column: '', reason: text })
      }
      return
    }

    // Match explicit 3-part `schema.table.column`
    const fq = text.match(/\b([a-zA-Z_][\w]*\.[a-zA-Z_][\w]*)\.([a-zA-Z_][\w]*)\b/)
    if (fq) {
      const table = fq[1]
      const column = fq[2]
      const key = `${table}.${column}`
      if (!seen.has(key)) {
        seen.add(key)
        result.push({ table, column, reason: text })
      }
      return
    }

    // Only match 2-part `table.column` when explicitly introduced as a column hold
    const two = text.match(/\b(?:column|quarantined)\s*:?\s*([a-zA-Z_][\w]*)\.([a-zA-Z_][\w]*)\b/i)
    if (two) {
      const table = `public.${two[1]}`
      const column = two[2]
      const key = `${table}.${column}`
      if (!seen.has(key)) {
        seen.add(key)
        result.push({ table, column, reason: text })
      }
      return
    }

    if (!seen.has(text)) {
      seen.add(text)
      result.push({ table: '', column: '', reason: text })
    }
  })

  return result
}

export const DEFAULT_MASKING_YAML = `version: "1"
salt_env: DBLAB_MASKING_SALT
new_column_policy: fail_closed
rules:
  - table: public.users
    column: email
    transform: format_preserving_email
    domain: example.test
  - table: public.users
    column: phone
    transform: format_preserving_phone
  - table: public.users
    column: ssn
    transform: redact
subsetting:
  mode: none
`

export const DEFAULT_SCHEMA_JSON = JSON.stringify(
  {
    tables: [
      {
        schema: 'public',
        name: 'users',
        primary_key: ['id'],
        columns: [
          { name: 'id', data_type: 'bigint', nullable: false },
          { name: 'email', data_type: 'text', nullable: false },
          { name: 'phone', data_type: 'text', nullable: true },
          { name: 'ssn', data_type: 'text', nullable: true },
          { name: 'created_at', data_type: 'timestamptz', nullable: false },
        ],
      },
      {
        schema: 'public',
        name: 'orders',
        primary_key: ['id'],
        columns: [
          { name: 'id', data_type: 'bigint', nullable: false },
          { name: 'user_id', data_type: 'bigint', nullable: false },
          { name: 'total_cents', data_type: 'integer', nullable: false },
          { name: 'created_at', data_type: 'timestamptz', nullable: false },
        ],
        foreign_keys: [
          {
            name: 'orders_user_id_fkey',
            columns: ['user_id'],
            referenced_schema: 'public',
            referenced_table: 'users',
            referenced_columns: ['id'],
          },
        ],
      },
    ],
  },
  null,
  2,
)
