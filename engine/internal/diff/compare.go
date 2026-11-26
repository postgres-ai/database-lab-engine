/*
2026 © Postgres.ai
*/

package diff

import (
	"cmp"
	"slices"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func diffTable(src, dst *Table) (models.TableDiff, bool) {
	switch {
	case src == nil:
		return addedTable(dst), true
	case dst == nil:
		td := models.TableDiff{Schema: src.Schema, Name: src.Name, Change: models.DiffDropped}
		if srcPart := src.partitionSpec(); srcPart != nil {
			td.Partition = &models.PartitionChange{Source: srcPart}
		}

		return td, true
	}

	td := models.TableDiff{
		Schema:      dst.Schema,
		Name:        dst.Name,
		Change:      models.DiffModified,
		Columns:     diffColumns(src.Columns, dst.Columns),
		Indexes:     diffIndexes(src.Indexes, dst.Indexes),
		Constraints: diffConstraints(src.Constraints, dst.Constraints),
		Policies:    diffPolicies(src.Policies, dst.Policies),
	}

	if src.RLSEnabled != dst.RLSEnabled || src.RLSForced != dst.RLSForced {
		td.RLS = &models.RLSChange{
			SourceEnabled: src.RLSEnabled, TargetEnabled: dst.RLSEnabled, SourceForced: src.RLSForced, TargetForced: dst.RLSForced,
		}
	}

	srcPart, dstPart := src.partitionSpec(), dst.partitionSpec()
	if !samePartitionSpec(srcPart, dstPart) {
		td.Partition = &models.PartitionChange{Source: srcPart, Target: dstPart}
	}

	changed := len(td.Columns) > 0 || len(td.Indexes) > 0 || len(td.Constraints) > 0 || len(td.Policies) > 0 ||
		td.RLS != nil || td.Partition != nil

	return td, changed
}

func samePartitionSpec(a, b *models.PartitionSpec) bool {
	if a == nil && b == nil {
		return true
	}

	if a == nil || b == nil {
		return false
	}

	return *a == *b
}

func addedTable(dst *Table) models.TableDiff {
	empty := NewTable(dst.Schema, dst.Name)

	td := models.TableDiff{
		Schema:      dst.Schema,
		Name:        dst.Name,
		Change:      models.DiffAdded,
		Columns:     diffColumns(nil, dst.Columns),
		Indexes:     diffIndexes(empty.Indexes, dst.Indexes),
		Constraints: diffConstraints(empty.Constraints, dst.Constraints),
		Policies:    diffPolicies(empty.Policies, dst.Policies),
	}

	if dst.RLSEnabled || dst.RLSForced {
		td.RLS = &models.RLSChange{TargetEnabled: dst.RLSEnabled, TargetForced: dst.RLSForced}
	}

	if dstPart := dst.partitionSpec(); dstPart != nil {
		td.Partition = &models.PartitionChange{Target: dstPart}
	}

	return td
}

// diffColumns reports columns in target attribute order followed by dropped columns in source order.
func diffColumns(src, dst []Column) []models.ColumnDiff {
	srcByName := make(map[string]Column, len(src))
	for _, c := range src {
		srcByName[c.Name] = c
	}

	dstNames := make(map[string]struct{}, len(dst))
	diffs := []models.ColumnDiff{}

	for _, c := range dst {
		dstNames[c.Name] = struct{}{}
		target := c.ColumnSpec

		old, ok := srcByName[c.Name]
		if !ok {
			diffs = append(diffs, models.ColumnDiff{Name: c.Name, Change: models.DiffAdded, Target: &target})
			continue
		}

		if changed := columnChanges(old.ColumnSpec, target); len(changed) > 0 {
			source := old.ColumnSpec
			diffs = append(diffs, models.ColumnDiff{
				Name: c.Name, Change: models.DiffModified, Source: &source, Target: &target, Changed: changed,
			})
		}
	}

	for _, c := range src {
		if _, ok := dstNames[c.Name]; !ok {
			source := c.ColumnSpec
			diffs = append(diffs, models.ColumnDiff{Name: c.Name, Change: models.DiffDropped, Source: &source})
		}
	}

	return diffs
}

func columnChanges(src, dst models.ColumnSpec) []string {
	var changed []string

	if src.Type != dst.Type {
		changed = append(changed, models.ColumnTypeChanged)
	}

	if src.NotNull != dst.NotNull {
		changed = append(changed, models.ColumnNullableChanged)
	}

	if src.Default != dst.Default {
		changed = append(changed, models.ColumnDefaultChanged)
	}

	if src.Identity != dst.Identity {
		changed = append(changed, models.ColumnIdentityChanged)
	}

	if src.Generated != dst.Generated {
		changed = append(changed, models.ColumnGeneratedChanged)
	}

	return changed
}

func diffIndexes(src, dst map[string]Index) []models.IndexDiff {
	diffs := []models.IndexDiff{}

	for _, name := range unionNames(src, dst) {
		s, inSrc := src[name]
		d, inDst := dst[name]

		change, ok := presence(inSrc, inDst)
		if !ok && s.Def == d.Def {
			continue
		}

		if !ok {
			change = models.DiffModified
		}

		diffs = append(diffs, models.IndexDiff{Name: name, Change: change, SourceDef: s.Def, TargetDef: d.Def})
	}

	return diffs
}

func diffConstraints(src, dst map[string]Constraint) []models.ConstraintDiff {
	diffs := []models.ConstraintDiff{}

	for _, name := range unionNames(src, dst) {
		s, inSrc := src[name]
		d, inDst := dst[name]

		change, ok := presence(inSrc, inDst)
		if !ok && s.Type == d.Type && s.Def == d.Def {
			continue
		}

		if !ok {
			change = models.DiffModified
		}

		diffs = append(diffs, models.ConstraintDiff{
			Name: name, Change: change, Type: cmp.Or(d.Type, s.Type), SourceDef: s.Def, TargetDef: d.Def,
		})
	}

	return diffs
}

func diffPolicies(src, dst map[string]Policy) []models.PolicyDiff {
	diffs := []models.PolicyDiff{}

	for _, name := range unionNames(src, dst) {
		s, inSrc := src[name]
		d, inDst := dst[name]

		change, ok := presence(inSrc, inDst)
		if !ok && samePolicy(s.PolicySpec, d.PolicySpec) {
			continue
		}

		if !ok {
			change = models.DiffModified
		}

		pd := models.PolicyDiff{Name: name, Change: change}

		if inSrc {
			spec := s.PolicySpec
			pd.Source = &spec
		}

		if inDst {
			spec := d.PolicySpec
			pd.Target = &spec
		}

		diffs = append(diffs, pd)
	}

	return diffs
}

func samePolicy(a, b models.PolicySpec) bool {
	return a.Command == b.Command && a.Permissive == b.Permissive && a.Using == b.Using &&
		a.WithCheck == b.WithCheck && slices.Equal(a.Roles, b.Roles)
}

func diffView(src, dst *View) (models.ViewDiff, bool) {
	switch {
	case src == nil:
		return models.ViewDiff{
			Schema: dst.Schema, Name: dst.Name, Change: models.DiffAdded, Materialized: dst.Materialized,
			TargetDef: dst.Def, TargetOptions: sortedCopy(dst.Options),
		}, true
	case dst == nil:
		return models.ViewDiff{
			Schema: src.Schema, Name: src.Name, Change: models.DiffDropped, Materialized: src.Materialized,
			SourceDef: src.Def, SourceOptions: sortedCopy(src.Options),
		}, true
	}

	srcOpts, dstOpts := sortedCopy(src.Options), sortedCopy(dst.Options)
	if src.Def == dst.Def && src.Materialized == dst.Materialized && slices.Equal(srcOpts, dstOpts) {
		return models.ViewDiff{}, false
	}

	return models.ViewDiff{
		Schema: dst.Schema, Name: dst.Name, Change: models.DiffModified, Materialized: dst.Materialized,
		SourceDef: src.Def, TargetDef: dst.Def, SourceOptions: srcOpts, TargetOptions: dstOpts,
		Columns: diffColumns(src.Columns, dst.Columns),
	}, true
}

func sortedCopy(in []string) []string {
	if len(in) == 0 {
		return nil
	}

	out := slices.Clone(in)
	slices.Sort(out)

	return out
}

func diffFunction(src, dst *Function) (models.FunctionDiff, bool) {
	switch {
	case src == nil:
		return models.FunctionDiff{
			Schema: dst.Schema, Name: dst.Name, Arguments: dst.Arguments, IdentityArguments: dst.IdentityArgs(),
			Kind: dst.Kind, Change: models.DiffAdded, TargetResult: dst.Result, TargetDef: dst.Def,
		}, true
	case dst == nil:
		return models.FunctionDiff{
			Schema: src.Schema, Name: src.Name, Arguments: src.Arguments, IdentityArguments: src.IdentityArgs(),
			Kind: src.Kind, Change: models.DiffDropped, SourceResult: src.Result, SourceDef: src.Def,
		}, true
	}

	if src.Def == dst.Def && src.Result == dst.Result && src.Kind == dst.Kind && src.Arguments == dst.Arguments {
		return models.FunctionDiff{}, false
	}

	fd := models.FunctionDiff{
		Schema: dst.Schema, Name: dst.Name, Arguments: dst.Arguments, IdentityArguments: dst.IdentityArgs(),
		Kind: dst.Kind, Change: models.DiffModified,
		SourceResult: src.Result, TargetResult: dst.Result, SourceDef: src.Def, TargetDef: dst.Def,
	}

	if src.Arguments != dst.Arguments {
		fd.SourceArguments = src.Arguments
	}

	return fd, true
}

func diffEnum(src, dst *Enum) (models.EnumDiff, bool) {
	switch {
	case src == nil:
		return models.EnumDiff{Schema: dst.Schema, Name: dst.Name, Change: models.DiffAdded, TargetLabels: dst.Labels}, true
	case dst == nil:
		return models.EnumDiff{Schema: src.Schema, Name: src.Name, Change: models.DiffDropped, SourceLabels: src.Labels}, true
	}

	if slices.Equal(src.Labels, dst.Labels) {
		return models.EnumDiff{}, false
	}

	return models.EnumDiff{
		Schema: dst.Schema, Name: dst.Name, Change: models.DiffModified,
		SourceLabels: src.Labels, TargetLabels: dst.Labels,
		AddedLabels: missingFrom(dst.Labels, src.Labels), RemovedLabels: missingFrom(src.Labels, dst.Labels),
	}, true
}

// missingFrom returns the items of list that other lacks, in list order.
func missingFrom(list, other []string) []string {
	var missing []string

	for _, item := range list {
		if !slices.Contains(other, item) {
			missing = append(missing, item)
		}
	}

	return missing
}
