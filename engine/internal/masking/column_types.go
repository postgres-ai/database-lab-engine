/*
2026 © Postgres.ai
*/

package masking

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"regexp"
	"strconv"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	typeKindEnum       = "e"
	typeKindRange      = "r"
	typeKindMultirange = "m"

	coordinateMod    = 1000
	intervalSeconds  = 31536000
	moneyMod         = 1000000
	bitsPerByte      = 8
	bitLengthMatches = 2
)

var bitTypeRe = regexp.MustCompile(`^(?:"bit"|bit(?: varying)?)(?:\((\d+)\))?$`)

// columnType is what generating a value for a column needs to know about its type.
type columnType struct {
	dataType string // lowercase SQL type, of a domain the type under it
	kind     string // pg_type.typtype of dataType
	labels   []string
}

func columnTypeOf(col models.ColumnSchema) columnType {
	dataType := col.DataType
	if col.BaseType != "" {
		dataType = col.BaseType
	}

	return columnType{dataType: strings.ToLower(strings.TrimSpace(dataType)), kind: col.TypeKind, labels: col.EnumLabels}
}

// ColumnScope names the column whose name keys the deterministic values of another one, so that a
// renamed column keeps masking a value the way it did under its former name.
type ColumnScope struct {
	Table  string `json:"table"`
	Column string `json:"column"`
}

// SetHashScopes replaces the scopes, by table and lowercase column name.
func (e *Engine) SetHashScopes(scopes map[string]map[string]ColumnScope) {
	copied := make(map[string]map[string]ColumnScope, len(scopes))
	for table, columns := range scopes {
		copied[table] = maps.Clone(columns)
	}

	e.schemaMu.Lock()
	defer e.schemaMu.Unlock()

	e.hashScopes = copied
}

// columnScope returns the table and column whose names key the values of a column: its own, or the
// former ones of a renamed column.
func (e *Engine) columnScope(table, column string) (string, string) {
	qn := models.NormalizeTableName("", table)
	col := strings.ToLower(strings.TrimSpace(column))

	e.schemaMu.RLock()
	scope, renamed := e.hashScopes[qn][col]
	e.schemaMu.RUnlock()

	if renamed {
		return scope.Table, scope.Column
	}

	return qn, col
}

// columnMAC returns the keyed hash of value for a transform of a column.
func (e *Engine) columnMAC(transform, table, column, value string) []byte {
	qn, col := e.columnScope(table, column)

	return e.hmacBytes(transform+":"+qn+":"+col, value)
}

// obfuscateColumn generates a value the type of a column accepts.
func (e *Engine) obfuscateColumn(table, column string, info columnType, val any) any {
	if val == nil {
		return nil
	}

	switch {
	case info.kind == typeKindEnum && len(info.labels) > 0:
		mac := e.columnMAC("auto_obfuscate", table, column, canonicalString(val))

		return info.labels[binary.BigEndian.Uint64(mac[:uint64Bytes])%uint64(len(info.labels))]
	case info.kind == typeKindRange:
		return "empty"
	case info.kind == typeKindMultirange:
		return "{}"
	default:
		return e.AutoObfuscateTypedValue(table, column, info.dataType, val)
	}
}

// uniqueTypedValue is the unique_generator of a column that does not take text.
func (e *Engine) uniqueTypedValue(rule models.MaskingRule, info columnType, mac []byte, val any) (any, error) {
	if typ, isInt := integerTypeOf(info.dataType, false); isInt {
		return e.uniqueInteger(rule, typ, mac, val)
	}

	switch {
	case info.dataType == typeFamilyUUID:
		return formatUUIDFromBytes(mac[:uuidByteLen]), nil
	case strings.HasPrefix(info.dataType, "numeric") && !strings.HasSuffix(info.dataType, "[]"):
		return formatObfuscatedNumeric(mac, info.dataType), nil
	default:
		return e.obfuscateColumn(rule.Table, rule.Column, info, val), nil
	}
}

// uniqueInteger is the unique_generator of an integer: the permutation keyed on the column (on its
// former name once renamed), or mac for a value that is not an integer.
func (e *Engine) uniqueInteger(rule models.MaskingRule, typ integerType, mac []byte, val any) (any, error) {
	scope := e.columnPermScope(uniquePermScope, rule.Table, rule.Column)
	canonical, _ := canonicalizeFKValue(val)

	return e.maskIntegerKey(scope, canonical, typ, func() []byte { return mac })
}

// obfuscateInteger is the auto_obfuscate value of an integer: the permutation keyed on the column (on
// its former name once renamed), apart from that of unique_generator, so distinct values stay
// distinct. A value that is not an integer, or that typ cannot hold because the column type known
// to the engine is stale, is hashed into the positive range of typ instead: auto_obfuscate always
// returns a value the column takes.
func (e *Engine) obfuscateInteger(table, column string, typ integerType, val any) any {
	scope := e.columnPermScope(obfuscatePermScope, table, column)
	canonical, _ := canonicalizeFKValue(val)
	mac := func() []byte { return e.columnMAC("auto_obfuscate", table, column, canonicalString(val)) }

	masked, err := e.maskIntegerKey(scope, canonical, typ, mac)
	if err != nil {
		return boundedPositiveInt(mac(), uint64(typ.max))
	}

	return masked
}

// columnPermScope returns the scope the integer permutation of a transform on a column is keyed
// for: prefix and the table and column of the column, or its former ones once renamed.
func (e *Engine) columnPermScope(prefix, table, column string) string {
	qn, col := e.columnScope(table, column)

	return prefix + qn + ":" + col
}

func isTextType(dt string) bool {
	if strings.HasSuffix(dt, "[]") {
		return false
	}

	return dt == "text" || strings.HasPrefix(dt, "varchar") || strings.HasPrefix(dt, "character") ||
		strings.HasPrefix(dt, "bpchar") || isCitext(dt) || dt == "name"
}

// obfuscatedOtherValue generates the built-in types that need neither a length nor a precision
// beyond that of a bit string. It returns nil for a type it does not know.
func obfuscatedOtherValue(mac []byte, dt string) any {
	x := binary.BigEndian.Uint32(mac[:uint32Bytes]) % coordinateMod
	y := binary.BigEndian.Uint32(mac[uint32Bytes:uint64Bytes]) % coordinateMod

	switch {
	case strings.HasPrefix(dt, "interval"):
		return fmt.Sprintf("%d seconds", binary.BigEndian.Uint32(mac[:uint32Bytes])%intervalSeconds)
	case bitTypeRe.MatchString(dt):
		return obfuscatedBits(mac, dt)
	}

	switch dt {
	case "money":
		return strconv.FormatUint(uint64(binary.BigEndian.Uint32(mac[:uint32Bytes])%moneyMod), decimalBase)
	case "oid":
		return strconv.FormatUint(uint64(binary.BigEndian.Uint32(mac[:uint32Bytes])%math.MaxInt32), decimalBase)
	case `"char"`:
		return hex.EncodeToString(mac[:1])[:1]
	case "xml":
		return "<obfuscated>" + hex.EncodeToString(mac[:autoObfHexMACBytes]) + "</obfuscated>"
	case "tsvector", "tsquery":
		return "'" + hex.EncodeToString(mac[:autoObfHexMACBytes]) + "'"
	case "pg_lsn":
		return fmt.Sprintf("0/%X", binary.BigEndian.Uint32(mac[:uint32Bytes]))
	case "point":
		return fmt.Sprintf("(%d,%d)", x, y)
	case "line":
		return fmt.Sprintf("{1,-1,%d}", x)
	case "lseg", "path":
		return fmt.Sprintf("[(%d,%d),(%d,%d)]", x, y, x+1, y+1)
	case "box":
		return fmt.Sprintf("(%d,%d),(%d,%d)", x+1, y+1, x, y)
	case "polygon":
		return fmt.Sprintf("((%d,%d),(%d,%d))", x, y, x+1, y+1)
	case "circle":
		return fmt.Sprintf("<(%d,%d),1>", x, y)
	default:
		return nil
	}
}

// obfuscatedBits returns a bit string of the declared length; bit without one holds a single bit.
func obfuscatedBits(mac []byte, dt string) any {
	length := 1

	if m := bitTypeRe.FindStringSubmatch(dt); len(m) == bitLengthMatches && m[1] != "" {
		n, err := strconv.Atoi(m[1])
		if err != nil || n > MaxTransformStringLength {
			return nil
		}

		length = n
	}

	out := make([]byte, length)
	for i := range out {
		out[i] = '0' + (mac[(i/bitsPerByte)%len(mac)]>>(i%bitsPerByte))&1
	}

	return string(out)
}
