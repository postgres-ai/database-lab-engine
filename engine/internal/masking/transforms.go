/*
2026 © Postgres.ai
*/

package masking

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultMaskEmailDomain = "example.invalid"
	defaultRedactedValue   = "[REDACTED]"
)

var uuidRe = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

var syntheticFirstNames = []string{
	"Alex", "Jordan", "Morgan", "Taylor", "Casey", "Riley", "Avery", "Quinn",
	"Parker", "Rowan", "Sage", "Skyler", "Devon", "Cameron", "Ellis", "Harper",
}

var syntheticLastNames = []string{
	"Alder", "Birch", "Cedar", "Elm", "Hazel", "Linden", "Maple", "Oakley",
	"Pine", "Rowan", "Spruce", "Willow", "Ashford", "Brook", "Cliff", "Dale",
}

// Engine applies deterministic production-boundary masking transforms shared by both
// initial copy and continuous logical CDC. It is safe for concurrent read use.
type Engine struct {
	cfg            *models.MaskingConfig
	salt           []byte
	excludedTables map[string]bool
	rulesByTable   map[string]map[string]models.MaskingRule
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

// Config returns the underlying MaskingConfig.
func (e *Engine) Config() *models.MaskingConfig {
	return e.cfg
}

// IsTableExcluded returns true if the table is excluded from extraction and replication.
func (e *Engine) IsTableExcluded(table string) bool {
	return e.excludedTables[models.NormalizeTableName("", table)]
}

// ExcludedTables returns a copy of the excluded table set.
func (e *Engine) ExcludedTables() map[string]bool {
	out := make(map[string]bool, len(e.excludedTables))
	for k, v := range e.excludedTables {
		out[k] = v
	}

	return out
}

// RuleFor returns the masking rule configured for (table, column), if any.
func (e *Engine) RuleFor(table, column string) (models.MaskingRule, bool) {
	qn := models.NormalizeTableName("", table)
	col := strings.ToLower(strings.TrimSpace(column))

	cols, ok := e.rulesByTable[qn]
	if !ok {
		return models.MaskingRule{}, false
	}

	rule, exists := cols[col]
	return rule, exists
}

// TransformRow applies all configured rules for table to row and returns a new masked map
// without mutating the input map. If the table is excluded, returns (nil, true, nil).
func (e *Engine) TransformRow(table string, row map[string]any) (map[string]any, bool, error) {
	qn := models.NormalizeTableName("", table)
	if e.excludedTables[qn] {
		return nil, true, nil
	}

	out := make(map[string]any, len(row))
	rules := e.rulesByTable[qn]

	for col, val := range row {
		rule, ok := rules[strings.ToLower(col)]
		if !ok {
			out[col] = val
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
	if rule.Transform == models.TransformNullify {
		return nil, nil
	}

	if val == nil {
		return nil, nil
	}

	raw := canonicalString(val)

	switch rule.Transform {
	case models.TransformDeterministicFKHash:
		return e.applyDeterministicFKHash(rule, val, raw), nil

	case models.TransformFormatPreservingEmail:
		mac := e.hmacBytes("email:"+rule.Table+":"+rule.Column, raw)
		domain := strings.TrimSpace(rule.Domain)
		if domain == "" {
			domain = defaultMaskEmailDomain
		}
		return fmt.Sprintf("user_%s@%s", hex.EncodeToString(mac[:6]), domain), nil

	case models.TransformFormatPreservingPhone:
		mac := e.hmacBytes("phone:"+rule.Table+":"+rule.Column, raw)
		n := binary.BigEndian.Uint64(mac[:8])
		// Use North American 555-0100..555-0199 or 555-xxxx fictional range.
		mid := n % 1000
		last := (n / 1000) % 10000
		return fmt.Sprintf("+1-555-%03d-%04d", mid, last), nil

	case models.TransformFormatPreservingSSN:
		mac := e.hmacBytes("ssn:"+rule.Table+":"+rule.Column, raw)
		last4 := binary.BigEndian.Uint32(mac[:4]) % 10000
		return fmt.Sprintf("000-00-%04d", last4), nil

	case models.TransformFormatPreservingName:
		mac := e.hmacBytes("name:"+rule.Table+":"+rule.Column, raw)
		first := syntheticFirstNames[int(mac[0])%len(syntheticFirstNames)]
		last := syntheticLastNames[int(mac[1])%len(syntheticLastNames)]
		return first + " " + last, nil

	case models.TransformSaltedHash:
		mac := e.hmacBytes("hash:"+rule.Table+":"+rule.Column, raw)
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
		return e.applyCheckPreserving(rule, val, raw), nil

	default:
		return nil, fmt.Errorf("unsupported transform %q", rule.Transform)
	}
}

// AutoObfuscateValue deterministically obfuscates a value for an unmapped newly drifted column
// while preserving its Go/SQL type family so inserts/updates do not fail type checks.
func (e *Engine) AutoObfuscateValue(table, column string, val any) any {
	if val == nil {
		return nil
	}

	qn := models.NormalizeTableName("", table)
	col := strings.ToLower(strings.TrimSpace(column))
	raw := canonicalString(val)
	mac := e.hmacBytes("auto_obfuscate:"+qn+":"+col, raw)

	switch val.(type) {
	case int, int32, int64, uint, uint32, uint64:
		n := int64(binary.BigEndian.Uint64(mac[:8]) & 0x7fffffffffffffff)
		if n == 0 {
			n = 1
		}
		return n
	case float32, float64:
		n := binary.BigEndian.Uint32(mac[:4]) % 100000
		return float64(n) / 100.0
	case bool:
		return (mac[0] & 1) == 1
	default:
		if uuidRe.MatchString(raw) {
			return formatUUIDFromBytes(mac[:16])
		}
		return "obf_" + hex.EncodeToString(mac[:12])
	}
}

func (e *Engine) applyDeterministicFKHash(rule models.MaskingRule, val any, raw string) any {
	// Key ONLY on fk_group (default "fk"), never on table/column name, so parent PK and child FK
	// produce the exact same masked value and preserve referential integrity!
	scope := strings.TrimSpace(rule.FKGroup)
	if scope == "" {
		scope = "fk"
	}

	mac := e.hmacBytes("fk:"+scope, raw)

	outType := ""
	if rule.Params != nil {
		outType = strings.ToLower(strings.TrimSpace(rule.Params["output_type"]))
	}

	if outType == "int64" || outType == "integer" || isIntegerValue(val) {
		n := int64(binary.BigEndian.Uint64(mac[:8]) & 0x7fffffffffffffff)
		if n == 0 {
			n = 1
		}
		return n
	}

	if outType == "uuid" || uuidRe.MatchString(raw) {
		return formatUUIDFromBytes(mac[:16])
	}

	out := rule.Prefix + hex.EncodeToString(mac[:16])
	if rule.MaxLength > 0 && rule.MaxLength < len(out) {
		out = out[:rule.MaxLength]
	}

	return out
}

func (e *Engine) applyUniqueGenerator(rule models.MaskingRule, val any, raw string) any {
	mac := e.hmacBytes("uniq:"+rule.Table+":"+rule.Column, raw)

	format := ""
	if rule.Params != nil {
		format = strings.ToLower(strings.TrimSpace(rule.Params["format"]))
	}

	if format == "email" {
		domain := strings.TrimSpace(rule.Domain)
		if domain == "" {
			domain = defaultMaskEmailDomain
		}
		return fmt.Sprintf("u_%s@%s", hex.EncodeToString(mac[:8]), domain)
	}

	if format == "uuid" || uuidRe.MatchString(raw) {
		return formatUUIDFromBytes(mac[:16])
	}

	if format == "int64" || isIntegerValue(val) {
		n := int64(binary.BigEndian.Uint64(mac[:8]) & 0x7fffffffffffffff)
		if n == 0 {
			n = 1
		}
		return n
	}

	prefix := rule.Prefix
	if prefix == "" {
		prefix = "uniq"
	}

	out := prefix + "_" + hex.EncodeToString(mac[:12])
	if rule.MaxLength > 0 && rule.MaxLength < len(out) {
		out = out[:rule.MaxLength]
	}

	return out
}

func (e *Engine) applyCheckPreserving(rule models.MaskingRule, val any, raw string) any {
	mac := e.hmacBytes("chk:"+rule.Table+":"+rule.Column, raw)

	if len(rule.AllowedValues) > 0 {
		idx := int(binary.BigEndian.Uint64(mac[:8]) % uint64(len(rule.AllowedValues)))
		return rule.AllowedValues[idx]
	}

	// Numeric range preservation if min/max params are provided.
	if rule.Params != nil && (rule.Params["min"] != "" || rule.Params["max"] != "") {
		minVal, minErr := strconv.ParseInt(rule.Params["min"], 10, 64)
		maxVal, maxErr := strconv.ParseInt(rule.Params["max"], 10, 64)
		if minErr == nil && maxErr == nil && maxVal >= minVal {
			span := uint64(maxVal-minVal) + 1
			offset := binary.BigEndian.Uint64(mac[:8]) % span
			return minVal + int64(offset)
		}
	}

	// Length-clamped string preservation.
	base := rule.Prefix + hex.EncodeToString(mac)
	if rule.MinLength > 0 && len(base) < rule.MinLength {
		base += strings.Repeat("0", rule.MinLength-len(base))
	}

	if rule.MaxLength > 0 && len(base) > rule.MaxLength {
		base = base[:rule.MaxLength]
	}

	return base
}

func (e *Engine) hmacBytes(scope, value string) []byte {
	h := hmac.New(sha256.New, e.salt)
	_, _ = h.Write([]byte(scope))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(value))
	return h.Sum(nil)
}

func formatUUIDFromBytes(b []byte) string {
	var u [16]byte
	copy(u[:], b[:16])
	// Set RFC 4122 version 5 and variant bits so PostgreSQL uuid type always accepts it.
	u[6] = (u[6] & 0x0f) | 0x50
	u[8] = (u[8] & 0x3f) | 0x80

	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

func canonicalString(val any) string {
	switch v := val.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	case int:
		return strconv.FormatInt(int64(v), 10)
	case int32:
		return strconv.FormatInt(int64(v), 10)
	case int64:
		return strconv.FormatInt(v, 10)
	case uint:
		return strconv.FormatUint(uint64(v), 10)
	case uint32:
		return strconv.FormatUint(uint64(v), 10)
	case uint64:
		return strconv.FormatUint(v, 10)
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	default:
		return fmt.Sprintf("%v", val)
	}
}

func isIntegerValue(val any) bool {
	switch val.(type) {
	case int, int32, int64, uint, uint32, uint64:
		return true
	default:
		return false
	}
}
