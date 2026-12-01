/*
2026 © Postgres.ai
*/

package masking

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultMaskEmailDomain = "example.invalid"
	defaultRedactedValue   = "[REDACTED]"

	emailMACBytes        = 6
	uniqueEmailMACBytes  = 8
	uniqueHexMACBytes    = 12
	fkHexMACBytes        = 16
	autoObfHexMACBytes   = 12
	uint32Bytes          = 4
	uint64Bytes          = 8
	uuidByteLen          = 16
	uuidVersionByteIdx   = 6
	uuidVariantByteIdx   = 8
	uuidLowNibbleMask    = 0x0f
	uuidVersion5Bits     = 0x50
	uuidVariantClearMask = 0x3f
	uuidVariantRFC4122   = 0x80
	uuidPart1End         = 4
	uuidPart2End         = 6
	uuidPart3End         = 8
	uuidPart4End         = 10

	phoneMidMod          = 1000
	phoneLastMod         = 10000
	ssnLast4Mod          = 10000
	autoObfFloatMod      = 100000
	autoObfFloatDiv      = 100.0
	autoObfDateDaysMod   = 3650
	autoObfBaseYear      = 2000
	autoObfSecondsInDay  = 86400
	autoObfByteaHexBytes = 8
	autoObfIPv4HostMod   = 254
	autoObfNumericMaxInt = 1000000000
	autoObfDecimalBase   = 10
	autoObfMinPrefixLen  = 5
	macByteIdx2          = 2
	numericScaleIdx      = 2
	float64ExactIntLimit = 1 << 53
	float32BitSize       = 32
	float64BitSize       = 64
	decimalBase          = 10
	int64BitSize         = 64
)

var (
	uuidRe           = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	numericPrecRe    = regexp.MustCompile(`(?i)(?:numeric|decimal)\s*\(\s*(\d+)(?:\s*,\s*(\d+))?\s*\)`)
	numericMatchFull = 3
)

var syntheticFirstNames = []string{
	"Alex", "Jordan", "Morgan", "Taylor", "Casey", "Riley", "Avery", "Quinn",
	"Parker", "Rowan", "Sage", "Skyler", "Devon", "Cameron", "Ellis", "Harper",
}

var syntheticLastNames = []string{
	"Alder", "Birch", "Cedar", "Elm", "Hazel", "Linden", "Maple", "Oakley",
	"Pine", "Rowan", "Spruce", "Willow", "Ashford", "Brook", "Cliff", "Dale",
}

// Engine applies deterministic production-boundary masking transforms shared by both
// initial copy and continuous logical CDC. It is safe for concurrent use.
type Engine struct {
	cfg            *models.MaskingConfig
	salt           []byte
	excludedTables map[string]bool
	rulesByTable   map[string]map[string]models.MaskingRule

	schemaMu    sync.RWMutex
	columnTypes map[string]map[string]columnType
	// hashScopes names, by table and column, the column a renamed one keys its values on.
	hashScopes map[string]map[string]ColumnScope
	// ancestors lists, nearest first, every table above a partition or inheritance child.
	ancestors map[string][]string
	// partitionRoots maps a partition to its top partitioned table.
	partitionRoots map[string]string
}

// NewEngine creates a deterministic masking Engine using an explicit salt string.
func NewEngine(cfg *models.MaskingConfig, salt string) (*Engine, error) {
	if err := ValidateConfigStructure(cfg); err != nil {
		return nil, err
	}

	if strings.TrimSpace(salt) == "" {
		return nil, fmt.Errorf("masking salt must not be empty")
	}

	e := &Engine{
		cfg:            cfg,
		salt:           []byte(salt),
		excludedTables: make(map[string]bool),
		rulesByTable:   make(map[string]map[string]models.MaskingRule),
		columnTypes:    make(map[string]map[string]columnType),
		ancestors:      make(map[string][]string),
		partitionRoots: make(map[string]string),
	}

	for _, rule := range cfg.Rules {
		qn := models.NormalizeTableName("", rule.Table)

		if rule.Transform == models.TransformExcludeTable {
			e.excludedTables[qn] = true
			continue
		}

		col := strings.ToLower(strings.TrimSpace(rule.Column))

		if e.rulesByTable[qn] == nil {
			e.rulesByTable[qn] = make(map[string]models.MaskingRule)
		}

		rc := rule
		rc.Table = qn
		rc.Column = col
		e.rulesByTable[qn][col] = rc
	}

	return e, nil
}

// NewEngineFromEnv resolves cfg.SaltEnv from the process environment and builds an Engine.
func NewEngineFromEnv(cfg *models.MaskingConfig) (*Engine, error) {
	if cfg == nil {
		return nil, fmt.Errorf("masking config is nil")
	}

	salt := os.Getenv(cfg.SaltEnv)
	if strings.TrimSpace(salt) == "" {
		return nil, fmt.Errorf("environment variable %q for masking salt is not set or empty", cfg.SaltEnv)
	}

	return NewEngine(cfg, salt)
}

// SetSchema registers introspected column SQL data types and the partition and inheritance
// hierarchy on the engine so rules and exclusions of a table apply to everything below it.
func (e *Engine) SetSchema(schema *models.DatabaseSchema) {
	e.schemaMu.Lock()
	defer e.schemaMu.Unlock()

	types := make(map[string]map[string]columnType)
	parents := make(map[string][]string)
	roots := make(map[string]string)

	if schema != nil {
		for _, tbl := range schema.Tables {
			qn := tbl.QualifiedName()
			cols := make(map[string]columnType, len(tbl.Columns))

			for _, col := range tbl.Columns {
				cols[strings.ToLower(strings.TrimSpace(col.Name))] = columnTypeOf(col)
			}

			types[qn] = cols

			if direct := directParents(tbl); len(direct) > 0 {
				parents[qn] = direct
			}

			if tbl.IsPartition && strings.TrimSpace(tbl.ParentTable) != "" {
				roots[qn] = models.NormalizeTableName("", tbl.ParentTable)
			}
		}
	}

	ancestors := make(map[string][]string, len(parents))
	for qn := range parents {
		ancestors[qn] = collectAncestors(parents, qn)
	}

	e.columnTypes = types
	e.ancestors = ancestors
	e.partitionRoots = roots
}

// directParents returns the parents of tbl: InheritsFrom, or ParentTable of a schema without it.
func directParents(tbl models.TableSchema) []string {
	names := tbl.InheritsFrom
	if len(names) == 0 {
		names = []string{tbl.ParentTable}
	}

	out := make([]string, 0, len(names))

	for _, name := range names {
		if strings.TrimSpace(name) != "" {
			out = append(out, models.NormalizeTableName("", name))
		}
	}

	return out
}

// collectAncestors walks parents breadth first from table, listing each ancestor once.
func collectAncestors(parents map[string][]string, table string) []string {
	seen := map[string]bool{table: true}
	queue := []string{table}

	var out []string

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		for _, parent := range parents[current] {
			if seen[parent] {
				continue
			}

			seen[parent] = true

			out = append(out, parent)
			queue = append(queue, parent)
		}
	}

	return out
}

// Ancestors returns every table above table in its partition or inheritance hierarchy, nearest first.
func (e *Engine) Ancestors(table string) []string {
	qn := models.NormalizeTableName("", table)

	e.schemaMu.RLock()
	defer e.schemaMu.RUnlock()

	return e.ancestors[qn]
}

// ResolveRootTable returns the top partitioned table of a partition, otherwise the normalized table
// name itself: a classic inheritance child is a table of its own.
func (e *Engine) ResolveRootTable(table string) string {
	qn := models.NormalizeTableName("", table)

	e.schemaMu.RLock()
	defer e.schemaMu.RUnlock()

	if root, ok := e.partitionRoots[qn]; ok {
		return root
	}

	return qn
}

// columnTypeFor returns the lowercase SQL type of a column, of a domain the type under it.
func (e *Engine) columnTypeFor(table, column string) string {
	return e.columnInfoFor(table, column).dataType
}

func (e *Engine) columnInfoFor(table, column string) columnType {
	qn := models.NormalizeTableName("", table)
	col := strings.ToLower(strings.TrimSpace(column))

	e.schemaMu.RLock()
	defer e.schemaMu.RUnlock()

	for _, name := range append([]string{qn}, e.ancestors[qn]...) {
		if info := e.columnTypes[name][col]; info.dataType != "" {
			return info
		}
	}

	return columnType{}
}

// Config returns the underlying MaskingConfig.
func (e *Engine) Config() *models.MaskingConfig {
	return e.cfg
}

// IsTableExcluded returns true if the table or any table above it is excluded.
func (e *Engine) IsTableExcluded(table string) bool {
	qn := models.NormalizeTableName("", table)

	return e.excludedTables[qn] || e.IsExcludedByAncestor(qn)
}

// IsExcludedByAncestor returns true if a table above table is excluded.
func (e *Engine) IsExcludedByAncestor(table string) bool {
	return slices.ContainsFunc(e.Ancestors(table), func(name string) bool { return e.excludedTables[name] })
}

// HasOwnRules reports whether the config names table itself, with column rules or exclude_table.
func (e *Engine) HasOwnRules(table string) bool {
	qn := models.NormalizeTableName("", table)

	return e.excludedTables[qn] || len(e.rulesByTable[qn]) > 0
}

// ExcludedTables returns a copy of the excluded table set, including every table below an
// excluded one.
func (e *Engine) ExcludedTables() map[string]bool {
	out := make(map[string]bool, len(e.excludedTables))
	for k, v := range e.excludedTables {
		out[k] = v
	}

	e.schemaMu.RLock()
	defer e.schemaMu.RUnlock()

	for child, above := range e.ancestors {
		if slices.ContainsFunc(above, func(name string) bool { return e.excludedTables[name] }) {
			out[child] = true
		}
	}

	return out
}

// RuleFor returns the masking rule of (table, column): the rule of the table itself, otherwise the
// rule of the nearest table above it that has one. See ConflictingRuleTables for the case of
// several such tables.
func (e *Engine) RuleFor(table, column string) (models.MaskingRule, bool) {
	qn := models.NormalizeTableName("", table)
	col := strings.ToLower(strings.TrimSpace(column))

	if rule, exists := e.rulesByTable[qn][col]; exists {
		return rule, true
	}

	if from := e.inheritedRuleTables(qn, col); len(from) > 0 {
		return e.rulesByTable[from[0]][col], true
	}

	return models.MaskingRule{}, false
}

// ConflictingRuleTables returns the tables above table that give column different rules none of
// which overrides another: no one of them is above another, and table has no rule of its own.
// It returns nil when at most one rule applies.
func (e *Engine) ConflictingRuleTables(table, column string) []string {
	qn := models.NormalizeTableName("", table)
	col := strings.ToLower(strings.TrimSpace(column))

	if _, own := e.rulesByTable[qn][col]; own {
		return nil
	}

	if from := e.inheritedRuleTables(qn, col); len(from) > 1 {
		return from
	}

	return nil
}

// inheritedRuleTables returns the tables above qn that have a rule for col, without those that
// are above another one of them, nearest first.
func (e *Engine) inheritedRuleTables(qn, col string) []string {
	var withRule []string

	for _, name := range e.Ancestors(qn) {
		if _, exists := e.rulesByTable[name][col]; exists {
			withRule = append(withRule, name)
		}
	}

	if len(withRule) <= 1 {
		return withRule
	}

	overridden := make(map[string]bool)

	for _, name := range withRule {
		for _, above := range e.Ancestors(name) {
			overridden[above] = true
		}
	}

	return slices.DeleteFunc(withRule, func(name string) bool { return overridden[name] })
}

// IsColumnDropped reports whether (table, column) is configured with transform drop_column.
func (e *Engine) IsColumnDropped(table, column string) bool {
	rule, ok := e.RuleFor(table, column)

	return ok && rule.Transform == models.TransformDropColumn
}

// DroppedColumns returns the lowercase column names a drop_column rule removes from table.
func (e *Engine) DroppedColumns(table string) map[string]bool {
	qn := models.NormalizeTableName("", table)
	dropped := make(map[string]bool)

	for _, name := range append([]string{qn}, e.Ancestors(qn)...) {
		for col := range e.rulesByTable[name] {
			if e.IsColumnDropped(qn, col) {
				dropped[col] = true
			}
		}
	}

	return dropped
}

// FilterActiveColumns returns the subset of cols not dropped by a drop_column rule for table,
// preserving original column order for initial snapshot extraction and schema projection.
func (e *Engine) FilterActiveColumns(table string, cols []models.ColumnSchema) []models.ColumnSchema {
	dropped := e.DroppedColumns(table)
	if len(dropped) == 0 {
		out := make([]models.ColumnSchema, len(cols))
		copy(out, cols)

		return out
	}

	out := make([]models.ColumnSchema, 0, len(cols))

	for _, col := range cols {
		if dropped[strings.ToLower(strings.TrimSpace(col.Name))] {
			continue
		}

		out = append(out, col)
	}

	return out
}

// TransformRow applies all configured rules for table (inheriting the rules and exclusions of the
// tables above it) to row and returns a new masked map without mutating the input map.
// Columns configured with drop_column are omitted from the output map so raw values never pass through.
// If the table is excluded, returns (nil, true, nil).
func (e *Engine) TransformRow(table string, row map[string]any) (map[string]any, bool, error) {
	qn := models.NormalizeTableName("", table)
	if e.IsTableExcluded(qn) {
		return nil, true, nil
	}

	out := make(map[string]any, len(row))

	for col, val := range row {
		rule, ok := e.RuleFor(qn, col)
		if !ok {
			out[col] = val
			continue
		}

		if rule.Transform == models.TransformDropColumn {
			continue
		}

		masked, err := e.TransformValue(rule, val)
		if err != nil {
			return nil, false, fmt.Errorf("mask %s.%s (%s): %w", qn, col, rule.Transform, err)
		}

		out[col] = masked
	}

	return out, false, nil
}

// TransformValue applies a single deterministic rule to a value.
func (e *Engine) TransformValue(rule models.MaskingRule, val any) (any, error) {
	if rule.Transform == models.TransformDropColumn || rule.Transform == models.TransformNullify || val == nil {
		return nil, nil
	}

	raw := canonicalString(val)

	switch rule.Transform {
	case models.TransformDeterministicFKHash:
		return e.applyDeterministicFKHash(rule, val), nil

	case models.TransformFormatPreservingEmail:
		mac := e.columnMAC("email", rule.Table, rule.Column, raw)
		domain := strings.TrimSpace(rule.Domain)

		if domain == "" {
			domain = defaultMaskEmailDomain
		}

		return fmt.Sprintf("user_%s@%s", hex.EncodeToString(mac[:emailMACBytes]), domain), nil

	case models.TransformFormatPreservingPhone:
		mac := e.columnMAC("phone", rule.Table, rule.Column, raw)
		n := binary.BigEndian.Uint64(mac[:uint64Bytes])
		mid := n % phoneMidMod
		last := (n / phoneMidMod) % phoneLastMod

		return fmt.Sprintf("+1-555-%03d-%04d", mid, last), nil

	case models.TransformFormatPreservingSSN:
		mac := e.columnMAC("ssn", rule.Table, rule.Column, raw)
		last4 := binary.BigEndian.Uint32(mac[:uint32Bytes]) % ssnLast4Mod

		return fmt.Sprintf("000-00-%04d", last4), nil

	case models.TransformFormatPreservingName:
		mac := e.columnMAC("name", rule.Table, rule.Column, raw)
		first := syntheticFirstNames[int(mac[0])%len(syntheticFirstNames)]
		last := syntheticLastNames[int(mac[1])%len(syntheticLastNames)]

		return first + " " + last, nil

	case models.TransformSaltedHash:
		mac := e.columnMAC("hash", rule.Table, rule.Column, raw)
		out := hex.EncodeToString(mac)

		if rule.MaxLength > 0 && rule.MaxLength < len(out) {
			out = out[:rule.MaxLength]
		}

		return out, nil

	case models.TransformRedact:
		rep := defaultRedactedValue
		if rule.Params != nil && rule.Params["replacement"] != "" {
			rep = rule.Params["replacement"]
		}

		if rule.MaxLength > 0 && rule.MaxLength < len(rep) {
			rep = rep[:rule.MaxLength]
		}

		return rep, nil

	case models.TransformUniqueGenerator:
		return e.applyUniqueGenerator(rule, val, raw), nil

	case models.TransformCheckPreserving:
		return e.applyCheckPreserving(rule, raw)

	case models.TransformAutoObfuscate:
		info := e.columnInfoFor(rule.Table, rule.Column)
		if info.dataType == "" && rule.Params != nil {
			info.dataType = rule.Params["data_type"]
		}

		return e.obfuscateColumn(rule.Table, rule.Column, info, val), nil

	default:
		return nil, fmt.Errorf("unsupported transform %q", rule.Transform)
	}
}

// AutoObfuscateTypedValue deterministically obfuscates val for a column whose PostgreSQL SQL
// type is dataType, returning a value that PostgreSQL accepts without type conversion errors.
func (e *Engine) AutoObfuscateTypedValue(table, column, dataType string, val any) any {
	if val == nil {
		return nil
	}

	dt := strings.ToLower(strings.TrimSpace(dataType))
	mac := e.columnMAC("auto_obfuscate", table, column, canonicalString(val))

	switch {
	case dt == "":
		return e.AutoObfuscateValue(table, column, val)
	// an array type contains the name of its element type, so it is told apart first.
	case strings.HasSuffix(dt, "[]"):
		return "{}"
	case dt == "smallint" || dt == "int2":
		return boundedPositiveInt(mac, uint64(math.MaxInt16))
	case dt == "integer" || dt == "int" || dt == "int4":
		return boundedPositiveInt(mac, uint64(math.MaxInt32))
	case dt == "bigint" || dt == "int8":
		return boundedPositiveInt(mac, uint64(math.MaxInt64))
	case dt == "boolean" || dt == "bool":
		return (mac[0] & 1) == 1
	case strings.HasPrefix(dt, "numeric") || strings.HasPrefix(dt, "decimal"):
		return formatObfuscatedNumeric(mac, dt)
	case dt == "real" || dt == "float4" || dt == "double precision" || dt == "float8":
		n := binary.BigEndian.Uint32(mac[:uint32Bytes]) % autoObfFloatMod

		return float64(n) / autoObfFloatDiv
	case dt == "uuid":
		return formatUUIDFromBytes(mac[:uuidByteLen])
	case dt == "inet":
		return fmt.Sprintf("198.51.100.%d", int(mac[0])%autoObfIPv4HostMod+1)
	case dt == "cidr":
		return fmt.Sprintf("198.51.100.%d/32", int(mac[0])%autoObfIPv4HostMod+1)
	case dt == "macaddr":
		return fmt.Sprintf("02:00:00:%02x:%02x:%02x", mac[0], mac[1], mac[macByteIdx2])
	case dt == "macaddr8":
		return fmt.Sprintf("02:00:00:ff:fe:%02x:%02x:%02x", mac[0], mac[1], mac[macByteIdx2])
	case dt == "date":
		days := int(binary.BigEndian.Uint32(mac[:uint32Bytes]) % autoObfDateDaysMod)

		return formatObfuscatedDate(days)
	case strings.HasPrefix(dt, "timestamp"):
		days := int(binary.BigEndian.Uint32(mac[:uint32Bytes]) % autoObfDateDaysMod)
		secs := int(binary.BigEndian.Uint32(mac[uint32Bytes:uint64Bytes]) % autoObfSecondsInDay)

		return formatObfuscatedTimestamp(days, secs)
	case strings.HasPrefix(dt, "time"):
		secs := int(binary.BigEndian.Uint32(mac[:uint32Bytes]) % autoObfSecondsInDay)

		return formatObfuscatedTime(secs)
	case dt == "json" || dt == "jsonb":
		return fmt.Sprintf(`{"obfuscated":"%s"}`, hex.EncodeToString(mac[:autoObfHexMACBytes]))
	case dt == "bytea":
		out := make([]byte, autoObfByteaHexBytes)
		copy(out, mac[:autoObfByteaHexBytes])

		return out
	case isTextType(dt):
		return formatObfuscatedText(mac, dt)
	default:
		return obfuscatedOtherValue(mac, dt)
	}
}

// isCitext reports whether dt names the citext extension type. format_type qualifies it with its
// schema when that schema is not on the search_path of the session that read the column.
func isCitext(dt string) bool {
	return dt == "citext" || strings.HasSuffix(dt, ".citext")
}

func formatObfuscatedText(mac []byte, dt string) string {
	hexPart := hex.EncodeToString(mac[:autoObfHexMACBytes])
	out := "obf_" + hexPart

	maxLen := columnEffectiveMaxLength(models.ColumnSchema{DataType: dt})
	if maxLen > 0 && maxLen < len(out) {
		if maxLen < autoObfMinPrefixLen {
			return hexPart[:maxLen]
		}

		return out[:maxLen]
	}

	return out
}

// ValidateDataType rejects a numeric data type whose precision or scale is above
// MaxNumericTypeDigits.
func ValidateDataType(dataType string) error {
	m := numericPrecRe.FindStringSubmatch(dataType)
	if len(m) != numericMatchFull {
		return nil
	}

	for _, digits := range m[1:] {
		if digits == "" {
			continue
		}

		if n, err := strconv.Atoi(digits); err != nil || n > MaxNumericTypeDigits {
			return fmt.Errorf("numeric precision and scale must not exceed %d", MaxNumericTypeDigits)
		}
	}

	return nil
}

func formatObfuscatedNumeric(mac []byte, dt string) any {
	m := numericPrecRe.FindStringSubmatch(dt)
	if len(m) != numericMatchFull || ValidateDataType(dt) != nil {
		n := binary.BigEndian.Uint32(mac[:uint32Bytes]) % autoObfFloatMod

		return float64(n) / autoObfFloatDiv
	}

	prec, pErr := strconv.Atoi(m[1])
	if pErr != nil || prec <= 0 {
		n := binary.BigEndian.Uint32(mac[:uint32Bytes]) % autoObfFloatMod

		return float64(n) / autoObfFloatDiv
	}

	scale := 0

	if m[numericScaleIdx] != "" {
		if s, sErr := strconv.Atoi(m[numericScaleIdx]); sErr == nil && s >= 0 {
			scale = s
		}
	}

	intDigits := prec - scale
	if intDigits < 0 {
		intDigits = 0
	}

	intBound := uint64(1)
	for i := 0; i < intDigits && intBound < autoObfNumericMaxInt; i++ {
		intBound *= autoObfDecimalBase
	}

	whole := uint64(0)
	if intBound > 1 {
		whole = binary.BigEndian.Uint64(mac[:uint64Bytes]) % intBound
	}

	if scale == 0 {
		return strconv.FormatUint(whole, decimalBase)
	}

	fracBound := uint64(1)
	for i := 0; i < scale && fracBound < autoObfNumericMaxInt; i++ {
		fracBound *= autoObfDecimalBase
	}

	frac := binary.BigEndian.Uint64(mac[uint64Bytes:uuidByteLen]) % fracBound
	fracStr := strconv.FormatUint(frac, decimalBase)

	if len(fracStr) < scale {
		fracStr = strings.Repeat("0", scale-len(fracStr)) + fracStr
	}

	if len(fracStr) > scale {
		fracStr = fracStr[:scale]
	}

	return fmt.Sprintf("%d.%s", whole, fracStr)
}

func formatObfuscatedDate(days int) string {
	base := time.Date(autoObfBaseYear, time.January, 1, 0, 0, 0, 0, time.UTC)

	return base.AddDate(0, 0, days).Format("2006-01-02")
}

func formatObfuscatedTimestamp(days, secs int) string {
	base := time.Date(autoObfBaseYear, time.January, 1, 0, 0, 0, 0, time.UTC)

	return base.AddDate(0, 0, days).Add(time.Duration(secs) * time.Second).Format(time.RFC3339)
}

func formatObfuscatedTime(secs int) string {
	base := time.Date(autoObfBaseYear, time.January, 1, 0, 0, 0, 0, time.UTC)

	return base.Add(time.Duration(secs) * time.Second).Format("15:04:05")
}

// AutoObfuscateValue deterministically obfuscates a value for an unmapped newly drifted column
// while preserving its Go/SQL type family so inserts/updates do not fail type checks.
func (e *Engine) AutoObfuscateValue(table, column string, val any) any {
	if val == nil {
		return nil
	}

	raw := canonicalString(val)
	mac := e.columnMAC("auto_obfuscate", table, column, raw)

	switch val.(type) {
	case int8, int16, uint8:
		return boundedPositiveInt(mac, uint64(math.MaxInt16))
	case int32, uint16:
		return boundedPositiveInt(mac, uint64(math.MaxInt32))
	case int, int64, uint, uint32, uint64:
		return boundedPositiveInt(mac, uint64(math.MaxInt64))
	case float32, float64:
		n := binary.BigEndian.Uint32(mac[:uint32Bytes]) % autoObfFloatMod

		return float64(n) / autoObfFloatDiv
	case bool:
		return (mac[0] & 1) == 1
	default:
		if uuidRe.MatchString(raw) {
			return formatUUIDFromBytes(mac[:uuidByteLen])
		}

		return "obf_" + hex.EncodeToString(mac[:autoObfHexMACBytes])
	}
}

func (e *Engine) applyDeterministicFKHash(rule models.MaskingRule, val any) any {
	// Key ONLY on fk_group (default "fk"), never on table/column name, so parent PK and child FK
	// produce the exact same masked value and preserve referential integrity.
	scope := strings.TrimSpace(rule.FKGroup)
	if scope == "" {
		scope = "fk"
	}

	canonical, isInt := canonicalizeFKValue(val)
	mac := e.hmacBytes("fk:"+scope, canonical)
	outType := e.resolveFKOutputType(rule)

	if maxInt, useInt := fkIntegerUpperBound(outType, isInt); useInt {
		return boundedPositiveInt(mac, maxInt)
	}

	if outType == typeFamilyUUID || (outType == "" && uuidRe.MatchString(canonical)) {
		return formatUUIDFromBytes(mac[:uuidByteLen])
	}

	out := rule.Prefix + hex.EncodeToString(mac[:fkHexMACBytes])
	if rule.MaxLength > 0 && rule.MaxLength < len(out) {
		out = out[:rule.MaxLength]
	}

	return out
}

func (e *Engine) resolveFKOutputType(rule models.MaskingRule) string {
	if rule.Params != nil {
		for _, key := range []string{"output_type", "data_type", "column_type"} {
			if v := strings.ToLower(strings.TrimSpace(rule.Params[key])); v != "" {
				return v
			}
		}
	}

	return e.columnTypeFor(rule.Table, rule.Column)
}

func fkIntegerUpperBound(outType string, isInt bool) (uint64, bool) {
	switch {
	case outType == "smallint" || outType == "int2" || outType == "int16" || outType == "smallserial":
		return uint64(math.MaxInt16), true

	case outType == typeFamilyInteger || outType == "int" || outType == "int4" ||
		outType == "int32" || outType == "serial":
		return uint64(math.MaxInt32), true

	case outType == "bigint" || outType == "int8" || outType == "int64" || outType == "bigserial":
		return uint64(math.MaxInt64), true

	case outType != "":
		return 0, false

	case isInt:
		return uint64(math.MaxInt64), true

	default:
		return 0, false
	}
}

func boundedPositiveInt(mac []byte, maxInclusive uint64) int64 {
	// Map uniformly into [1, maxInclusive] so masked IDs are always strictly positive
	// and never overflow smallint (32767), integer (2147483647), or bigint (MaxInt64).
	return int64(binary.BigEndian.Uint64(mac[:uint64Bytes])%maxInclusive) + 1
}

func (e *Engine) applyUniqueGenerator(rule models.MaskingRule, val any, raw string) any {
	mac := e.columnMAC("uniq", rule.Table, rule.Column, raw)
	info := e.columnInfoFor(rule.Table, rule.Column)

	format := ""
	if rule.Params != nil {
		format = strings.ToLower(strings.TrimSpace(rule.Params["format"]))
	}

	if format == "email" {
		domain := strings.TrimSpace(rule.Domain)
		if domain == "" {
			domain = defaultMaskEmailDomain
		}

		return fmt.Sprintf("u_%s@%s", hex.EncodeToString(mac[:uniqueEmailMACBytes]), domain)
	}

	if format == typeFamilyUUID || uuidRe.MatchString(raw) {
		return formatUUIDFromBytes(mac[:uuidByteLen])
	}

	// values arrive as text, so the column type and not the Go type says what the column takes.
	if info.dataType != "" && !isTextType(info.dataType) {
		return e.uniqueTypedValue(rule, info, mac, val)
	}

	if format == "int64" || isIntegerValue(val) {
		return boundedPositiveInt(mac, uint64(math.MaxInt64))
	}

	prefix := rule.Prefix
	if prefix == "" {
		prefix = "uniq"
	}

	out := prefix + "_" + hex.EncodeToString(mac[:uniqueHexMACBytes])

	limit := columnEffectiveMaxLength(models.ColumnSchema{DataType: info.dataType})
	if rule.MaxLength > 0 && (limit == 0 || rule.MaxLength < limit) {
		limit = rule.MaxLength
	}

	if limit > 0 && limit < len(out) {
		out = out[:limit]
	}

	return out
}

func (e *Engine) applyCheckPreserving(rule models.MaskingRule, raw string) (any, error) {
	mac := e.columnMAC("chk", rule.Table, rule.Column, raw)

	if len(rule.AllowedValues) > 0 {
		idx := int(binary.BigEndian.Uint64(mac[:uint64Bytes]) % uint64(len(rule.AllowedValues)))

		return rule.AllowedValues[idx], nil
	}

	// Numeric range preservation if min/max params are provided.
	if rule.Params != nil && (rule.Params["min"] != "" || rule.Params["max"] != "") {
		minVal, minErr := strconv.ParseInt(rule.Params["min"], decimalBase, int64BitSize)
		maxVal, maxErr := strconv.ParseInt(rule.Params["max"], decimalBase, int64BitSize)

		if minErr != nil || maxErr != nil {
			return nil, fmt.Errorf("check_preserving requires valid integer min and max params")
		}

		if maxVal < minVal {
			return nil, fmt.Errorf("check_preserving invalid numeric range: max (%d) < min (%d)", maxVal, minVal)
		}

		if maxVal == minVal {
			return minVal, nil
		}

		diff := uint64(maxVal) - uint64(minVal)
		if diff == math.MaxUint64 {
			return int64(binary.BigEndian.Uint64(mac[:uint64Bytes])), nil
		}

		span := diff + 1
		offset := binary.BigEndian.Uint64(mac[:uint64Bytes]) % span

		return minVal + int64(offset), nil
	}

	// Length-clamped string preservation.
	minLen := rule.MinLength
	if minLen > MaxTransformStringLength {
		minLen = MaxTransformStringLength
	}

	maxLen := rule.MaxLength
	if maxLen > MaxTransformStringLength {
		maxLen = MaxTransformStringLength
	}

	base := rule.Prefix + hex.EncodeToString(mac)
	if minLen > 0 && len(base) < minLen {
		base += strings.Repeat("0", minLen-len(base))
	}

	if maxLen > 0 && len(base) > maxLen {
		base = base[:maxLen]
	}

	return base, nil
}

func (e *Engine) hmacBytes(scope, value string) []byte {
	h := hmac.New(sha256.New, e.salt)
	_, _ = h.Write([]byte(scope))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(value))

	return h.Sum(nil)
}

func formatUUIDFromBytes(b []byte) string {
	var u [uuidByteLen]byte

	copy(u[:], b[:uuidByteLen])
	// Set RFC 4122 version 5 and variant bits so PostgreSQL uuid type always accepts it.
	u[uuidVersionByteIdx] = (u[uuidVersionByteIdx] & uuidLowNibbleMask) | uuidVersion5Bits
	u[uuidVariantByteIdx] = (u[uuidVariantByteIdx] & uuidVariantClearMask) | uuidVariantRFC4122

	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		u[0:uuidPart1End],
		u[uuidPart1End:uuidPart2End],
		u[uuidPart2End:uuidPart3End],
		u[uuidPart3End:uuidPart4End],
		u[uuidPart4End:uuidByteLen],
	)
}

func canonicalizeFKValue(val any) (string, bool) {
	switch v := val.(type) {
	case int:
		return strconv.FormatInt(int64(v), decimalBase), true
	case int8:
		return strconv.FormatInt(int64(v), decimalBase), true
	case int16:
		return strconv.FormatInt(int64(v), decimalBase), true
	case int32:
		return strconv.FormatInt(int64(v), decimalBase), true
	case int64:
		return strconv.FormatInt(v, decimalBase), true
	case uint:
		return strconv.FormatUint(uint64(v), decimalBase), true
	case uint8:
		return strconv.FormatUint(uint64(v), decimalBase), true
	case uint16:
		return strconv.FormatUint(uint64(v), decimalBase), true
	case uint32:
		return strconv.FormatUint(uint64(v), decimalBase), true
	case uint64:
		return strconv.FormatUint(v, decimalBase), true
	case json.Number:
		return canonicalizeNumericText(string(v))
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v && math.Abs(v) <= float64ExactIntLimit {
			return strconv.FormatInt(int64(v), decimalBase), true
		}

		return strconv.FormatFloat(v, 'f', -1, float64BitSize), false
	case float32:
		f := float64(v)
		if !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f && math.Abs(f) <= float64ExactIntLimit {
			return strconv.FormatInt(int64(f), decimalBase), true
		}

		return strconv.FormatFloat(f, 'f', -1, float32BitSize), false
	case string:
		return canonicalizeNumericText(v)
	case []byte:
		return canonicalizeNumericText(string(v))
	default:
		return canonicalString(val), false
	}
}

func canonicalizeNumericText(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}

	if n, err := strconv.ParseInt(trimmed, decimalBase, int64BitSize); err == nil {
		return strconv.FormatInt(n, decimalBase), true
	}

	if u, err := strconv.ParseUint(trimmed, decimalBase, int64BitSize); err == nil {
		return strconv.FormatUint(u, decimalBase), true
	}

	if uuidRe.MatchString(trimmed) {
		return strings.ToLower(trimmed), false
	}

	return trimmed, false
}

func canonicalString(val any) string {
	switch v := val.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	case json.Number:
		return strings.TrimSpace(string(v))
	case int:
		return strconv.FormatInt(int64(v), decimalBase)
	case int8:
		return strconv.FormatInt(int64(v), decimalBase)
	case int16:
		return strconv.FormatInt(int64(v), decimalBase)
	case int32:
		return strconv.FormatInt(int64(v), decimalBase)
	case int64:
		return strconv.FormatInt(v, decimalBase)
	case uint:
		return strconv.FormatUint(uint64(v), decimalBase)
	case uint8:
		return strconv.FormatUint(uint64(v), decimalBase)
	case uint16:
		return strconv.FormatUint(uint64(v), decimalBase)
	case uint32:
		return strconv.FormatUint(uint64(v), decimalBase)
	case uint64:
		return strconv.FormatUint(v, decimalBase)
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, float32BitSize)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, float64BitSize)
	case bool:
		return strconv.FormatBool(v)
	default:
		return fmt.Sprintf("%v", val)
	}
}

func isIntegerValue(val any) bool {
	switch val.(type) {
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return true
	default:
		return false
	}
}
