/*
2026 © Postgres.ai
*/

package diff

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// DefaultPostgRESTSchemas are the schemas PostgREST exposes when none are configured.
var DefaultPostgRESTSchemas = []string{"public"}

// PostgREST warning codes.
const (
	CodeSchemaDropped        = "schema_dropped"
	CodeTableDropped         = "table_dropped"
	CodeViewDropped          = "view_dropped"
	CodeColumnDropped        = "column_dropped"
	CodeColumnTypeNarrowed   = "column_type_narrowed"
	CodeColumnTypeChanged    = "column_type_changed"
	CodeColumnNotNull        = "column_not_null"
	CodeColumnRequiredAdded  = "column_required_added"
	CodeRPCDropped           = "rpc_dropped"
	CodeRPCSignatureChanged  = "rpc_signature_changed"
	CodeRPCReturnTypeChanged = "rpc_return_type_changed"
	CodePolicyRemoved        = "policy_removed"
	CodePolicyTightened      = "policy_tightened"
	CodePolicyExprChanged    = "policy_expression_changed"
	CodeRestrictiveRemoved   = "restrictive_policy_removed"
	CodeRLSEnabledNoPolicy   = "rls_enabled_without_policies"
	CodeRLSDisabled          = "rls_disabled"
)

type postgRESTDetector struct {
	exposed  map[string]struct{}
	dst      *SchemaSnapshot
	warnings []models.PostgRESTWarning
}

func (p *postgRESTDetector) warn(severity models.PostgRESTSeverity, code, object, format string, args ...any) {
	p.warnings = append(p.warnings, models.PostgRESTWarning{
		Severity: severity, Code: code, Object: object, Message: fmt.Sprintf(format, args...),
	})
}

// DetectPostgRESTBreaking reports the changes in d that break or weaken a PostgREST API serving the
// exposed schemas (DefaultPostgRESTSchemas when empty), plus every exposed table of dst that has row
// level security disabled. Breaking warnings come first; the order is deterministic.
func DetectPostgRESTBreaking(d models.SchemaDiff, dst *SchemaSnapshot, exposed []string) []models.PostgRESTWarning {
	if len(exposed) == 0 {
		exposed = DefaultPostgRESTSchemas
	}

	p := &postgRESTDetector{exposed: map[string]struct{}{}, dst: dst, warnings: []models.PostgRESTWarning{}}
	for _, s := range exposed {
		p.exposed[s] = struct{}{}
	}

	for _, s := range d.Schemas {
		if _, ok := p.exposed[s.Name]; ok && s.Change == models.DiffDropped {
			p.warn(models.PostgRESTBreaking, CodeSchemaDropped, s.Name, "exposed schema %s was dropped; every endpoint in it is gone", s.Name)
		}
	}

	for _, t := range d.Tables {
		if p.isExposed(t.Schema) {
			p.checkTable(t)
		}
	}

	for _, v := range d.Views {
		if p.isExposed(v.Schema) {
			p.checkView(v)
		}
	}

	for _, f := range d.Functions {
		if p.isExposed(f.Schema) && f.Kind != KindProcedure {
			p.checkFunction(f)
		}
	}

	p.checkRLSDisabled(d)

	slices.SortFunc(p.warnings, func(a, b models.PostgRESTWarning) int {
		return cmp.Or(severityRank(a.Severity)-severityRank(b.Severity), cmp.Compare(a.Object, b.Object), cmp.Compare(a.Code, b.Code))
	})

	return p.warnings
}

func severityRank(s models.PostgRESTSeverity) int {
	if s == models.PostgRESTBreaking {
		return 0
	}

	return 1
}

func (p *postgRESTDetector) isExposed(schema string) bool {
	_, ok := p.exposed[schema]
	return ok
}

func (p *postgRESTDetector) checkTable(t models.TableDiff) {
	object := t.Schema + "." + t.Name

	switch t.Change {
	case models.DiffDropped:
		p.warn(models.PostgRESTBreaking, CodeTableDropped, object, "table %s was dropped; requests to /%s fail", object, t.Name)
		return
	case models.DiffAdded:
		return
	}

	p.checkColumns(object, t.Columns, true)
	p.checkPolicies(object, t)

	if t.RLS != nil && !t.RLS.SourceEnabled && t.RLS.TargetEnabled && !p.hasPermissivePolicy(t.Schema, t.Name) {
		p.warn(models.PostgRESTBreaking, CodeRLSEnabledNoPolicy, object,
			"row level security was enabled on %s without a permissive policy; api roles see no rows", object)
	}
}

func (p *postgRESTDetector) checkView(v models.ViewDiff) {
	object := v.Schema + "." + v.Name

	switch v.Change {
	case models.DiffDropped:
		p.warn(models.PostgRESTBreaking, CodeViewDropped, object, "view %s was dropped; requests to /%s fail", object, v.Name)
	case models.DiffModified:
		p.checkColumns(object, v.Columns, false)
	}
}

func (p *postgRESTDetector) checkColumns(object string, columns []models.ColumnDiff, writable bool) {
	for _, c := range columns {
		column := object + "." + c.Name

		switch c.Change {
		case models.DiffDropped:
			p.warn(models.PostgRESTBreaking, CodeColumnDropped, column,
				"column %s was dropped; requests that select, filter or write it fail", column)
		case models.DiffAdded:
			if writable && isRequired(*c.Target) {
				p.warn(models.PostgRESTWarn, CodeColumnRequiredAdded, column,
					"column %s is not null without a default; inserts that omit it fail", column)
			}
		case models.DiffModified:
			p.checkModifiedColumn(column, c, writable)
		}
	}
}

func isRequired(c models.ColumnSpec) bool {
	return c.NotNull && c.Default == "" && c.Identity == "" && c.Generated == ""
}

func (p *postgRESTDetector) checkModifiedColumn(column string, c models.ColumnDiff, writable bool) {
	if slices.Contains(c.Changed, models.ColumnTypeChanged) {
		widened, comparable := compareTypeCapacity(c.Source.Type, c.Target.Type)

		switch {
		case comparable && !widened:
			p.warn(models.PostgRESTBreaking, CodeColumnTypeNarrowed, column,
				"column %s narrowed from %s to %s; values clients send or expect may no longer fit", column, c.Source.Type, c.Target.Type)
		case !comparable:
			p.warn(models.PostgRESTBreaking, CodeColumnTypeChanged, column,
				"column %s changed type from %s to %s; the json representation may differ", column, c.Source.Type, c.Target.Type)
		}
	}

	if writable && !c.Source.NotNull && c.Target.NotNull {
		p.warn(models.PostgRESTWarn, CodeColumnNotNull, column, "column %s became not null; writes of null values fail", column)
	}
}

func (p *postgRESTDetector) checkFunction(f models.FunctionDiff) {
	object := fmt.Sprintf("%s.%s(%s)", f.Schema, f.Name, f.Arguments)

	switch f.Change {
	case models.DiffDropped:
		if p.hasFunctionNamed(f.Schema, f.Name) {
			p.warn(models.PostgRESTBreaking, CodeRPCSignatureChanged, object,
				"function %s changed its arguments; calls to /rpc/%s with the old parameters fail", object, f.Name)
			return
		}

		p.warn(models.PostgRESTBreaking, CodeRPCDropped, object, "function %s was dropped; calls to /rpc/%s fail", object, f.Name)
	case models.DiffModified:
		if f.SourceArguments != "" && f.SourceArguments != f.Arguments {
			p.warn(models.PostgRESTBreaking, CodeRPCSignatureChanged, object,
				"function %s renamed its arguments from (%s); calls to /rpc/%s with the old parameter names fail",
				object, f.SourceArguments, f.Name)
		}

		if f.SourceResult != f.TargetResult {
			p.warn(models.PostgRESTBreaking, CodeRPCReturnTypeChanged, object,
				"function %s now returns %s instead of %s; /rpc/%s responses change shape", object, f.TargetResult, f.SourceResult, f.Name)
		}
	}
}

func (p *postgRESTDetector) hasFunctionNamed(schema, name string) bool {
	if p.dst == nil {
		return false
	}

	for _, f := range p.dst.Functions {
		if f.Schema == schema && f.Name == name && f.Kind != KindProcedure {
			return true
		}
	}

	return false
}

func (p *postgRESTDetector) targetTable(schema, name string) *Table {
	if p.dst == nil {
		return nil
	}

	return p.dst.Tables[ObjectKey{Schema: schema, Name: name}]
}

func (p *postgRESTDetector) hasPermissivePolicy(schema, name string) bool {
	t := p.targetTable(schema, name)
	if t == nil {
		return false
	}

	for _, pol := range t.Policies {
		if pol.Permissive {
			return true
		}
	}

	return false
}

func (p *postgRESTDetector) checkPolicies(object string, t models.TableDiff) {
	target := p.targetTable(t.Schema, t.Name)
	rlsActive := target == nil || target.RLSEnabled

	for _, pol := range t.Policies {
		policy := object + ":" + pol.Name

		switch {
		case !rlsActive:
			continue
		case pol.Change == models.DiffDropped && pol.Source.Permissive:
			p.warn(models.PostgRESTBreaking, CodePolicyRemoved, policy,
				"permissive policy %s on %s was removed; rows it granted to %v are no longer visible", pol.Name, object, pol.Source.Roles)
		case pol.Change == models.DiffDropped:
			p.warn(models.PostgRESTWarn, CodeRestrictiveRemoved, policy,
				"restrictive policy %s on %s was removed; access is wider than before", pol.Name, object)
		case pol.Change == models.DiffAdded && !pol.Target.Permissive:
			p.warn(models.PostgRESTBreaking, CodePolicyTightened, policy,
				"restrictive policy %s on %s was added; it hides rows that were visible before", pol.Name, object)
		case pol.Change == models.DiffModified && policyTightened(*pol.Source, *pol.Target):
			p.warn(models.PostgRESTBreaking, CodePolicyTightened, policy,
				"policy %s on %s was tightened (roles, command or permissiveness); some requests lose access", pol.Name, object)
		case pol.Change == models.DiffModified:
			p.warn(models.PostgRESTWarn, CodePolicyExprChanged, policy,
				"policy %s on %s changed its expressions; review which rows remain visible", pol.Name, object)
		}
	}
}

// policyTightened reports a structural restriction: fewer roles, a narrower command, or a switch
// from permissive to restrictive.
func policyTightened(src, dst models.PolicySpec) bool {
	if src.Permissive && !dst.Permissive {
		return true
	}

	if src.Command != dst.Command && dst.Command != "all" {
		return true
	}

	if slices.Contains(dst.Roles, "public") {
		return false
	}

	for _, r := range src.Roles {
		if !slices.Contains(dst.Roles, r) {
			return true
		}
	}

	return false
}

func (p *postgRESTDetector) checkRLSDisabled(d models.SchemaDiff) {
	if p.dst == nil {
		return
	}

	disabledNow := map[ObjectKey]bool{}

	for _, t := range d.Tables {
		if t.RLS != nil && t.RLS.SourceEnabled && !t.RLS.TargetEnabled {
			disabledNow[ObjectKey{Schema: t.Schema, Name: t.Name}] = true
		}
	}

	for key, t := range p.dst.Tables {
		if !p.isExposed(t.Schema) || t.RLSEnabled {
			continue
		}

		object := t.Schema + "." + t.Name
		message := "row level security is disabled on exposed table %s; any api role with table privileges reads and writes every row"

		if disabledNow[key] {
			message = "row level security was disabled on exposed table %s; its policies no longer apply"
		}

		p.warn(models.PostgRESTWarn, CodeRLSDisabled, object, message, object)
	}
}

// typeCapacity describes how much a type can hold within its family.
type typeCapacity struct {
	family string
	digits int
	scale  int
}

// type families and the decimal digits each fixed-size type holds.
const (
	unbounded      = math.MaxInt32
	familyNumber   = "number"
	familyFloat    = "float"
	familyString   = "string"
	smallintDigits = 5
	integerDigits  = 10
	bigintDigits   = 19
	realDigits     = 6
	doubleDigits   = 15
)

var (
	boundedType  = regexp.MustCompile(`^(character varying|character|numeric)\((\d+)(?:,(\d+))?\)$`)
	fixedTypeCap = map[string]typeCapacity{
		"smallint":          {family: familyNumber, digits: smallintDigits},
		"integer":           {family: familyNumber, digits: integerDigits},
		"bigint":            {family: familyNumber, digits: bigintDigits},
		"numeric":           {family: familyNumber, digits: unbounded, scale: unbounded},
		"real":              {family: familyFloat, digits: realDigits},
		"double precision":  {family: familyFloat, digits: doubleDigits},
		"text":              {family: familyString, digits: unbounded},
		"character varying": {family: familyString, digits: unbounded},
	}
)

func capacityOf(typ string) (typeCapacity, bool) {
	if c, ok := fixedTypeCap[typ]; ok {
		return c, true
	}

	m := boundedType.FindStringSubmatch(typ)
	if m == nil {
		return typeCapacity{}, false
	}

	size, _ := strconv.Atoi(m[2])

	if m[1] != "numeric" {
		return typeCapacity{family: familyString, digits: size}, true
	}

	scale, _ := strconv.Atoi(cmp.Or(m[3], "0"))

	return typeCapacity{family: familyNumber, digits: size - scale, scale: scale}, true
}

// compareTypeCapacity reports whether changing from one type to another widens it; comparable is
// false when the types belong to different families or are not recognized.
func compareTypeCapacity(from, to string) (widened, comparable bool) {
	src, okSrc := capacityOf(from)
	dst, okDst := capacityOf(to)

	if !okSrc || !okDst || src.family != dst.family {
		return false, false
	}

	return dst.digits >= src.digits && dst.scale >= src.scale, true
}
