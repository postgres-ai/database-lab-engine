/*
2026 © Postgres.ai
*/

package diff

import (
	"context"
	"slices"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// InspectOptions selects what Inspect reads from a clone.
type InspectOptions struct {
	// Schemas restricts the inspection; empty means every non-system schema.
	Schemas     []string
	IncludeData bool
	Stats       StatsOptions
}

// Inspection is everything a diff needs from one clone.
type Inspection struct {
	Schema *SchemaSnapshot
	Tables []TableStats
}

// Inspect reads the schema snapshot and, when requested, the table statistics of one clone.
func Inspect(ctx context.Context, q Querier, opts InspectOptions) (*Inspection, error) {
	snap, err := Introspect(ctx, q, opts.Schemas)
	if err != nil {
		return nil, err
	}

	inspection := &Inspection{Schema: snap}

	if !opts.IncludeData {
		return inspection, nil
	}

	if inspection.Tables, err = CollectTableStats(ctx, q, schemaNames(snap), opts.Stats); err != nil {
		return nil, err
	}

	return inspection, nil
}

// InspectSchemas returns the schemas both clones are inspected for. An explicit list is extended
// with the PostgREST schemas when the detector runs, so exposed objects are always compared.
func InspectSchemas(req models.DiffRequest) []string {
	if len(req.Schemas) == 0 {
		return nil
	}

	schemas := slices.Clone(req.Schemas)

	if req.IncludePostgREST {
		schemas = append(schemas, PostgRESTSchemas(req)...)
	}

	slices.Sort(schemas)

	return slices.Compact(schemas)
}

// PostgRESTSchemas returns the exposed schemas of the request.
func PostgRESTSchemas(req models.DiffRequest) []string {
	if len(req.PostgRESTSchemas) == 0 {
		return DefaultPostgRESTSchemas
	}

	return req.PostgRESTSchemas
}

// BuildResponse compares two inspections; GeneratedAt is left for the caller to stamp.
func BuildResponse(req models.DiffRequest, src, dst *Inspection) models.DiffResponse {
	schemaDiff := DiffSchemas(src.Schema, dst.Schema)

	resp := models.DiffResponse{
		SourceCloneID:    req.SourceCloneID,
		TargetCloneID:    req.TargetCloneID,
		SourceBranch:     req.SourceBranch,
		TargetBranch:     req.TargetBranch,
		CheckpointName:   req.CheckpointName,
		HasSchemaChanges: !schemaDiff.IsEmpty(),
		SchemaDiff:       schemaDiff,
		MigrationSQL:     GenerateMigrationSQL(schemaDiff),
	}

	if req.IncludePostgREST {
		resp.PostgRESTWarnings = DetectPostgRESTBreaking(schemaDiff, dst.Schema, PostgRESTSchemas(req))
	}

	if req.IncludeData {
		resp.DataDeltas = ComputeDataDeltas(src.Tables, dst.Tables)
	}

	resp.Summary = summarize(resp)
	resp.HasBreakingPostgREST = resp.Summary.PostgRESTBreaking > 0

	return resp
}

func summarize(resp models.DiffResponse) models.DiffSummary {
	d := resp.SchemaDiff
	s := models.DiffSummary{
		SchemasChanged:   len(d.Schemas),
		ViewsChanged:     len(d.Views),
		FunctionsChanged: len(d.Functions),
		EnumsChanged:     len(d.Enums),
	}

	for _, t := range d.Tables {
		switch t.Change {
		case models.DiffAdded:
			s.TablesAdded++
		case models.DiffDropped:
			s.TablesDropped++
		case models.DiffModified:
			s.TablesModified++
		}
	}

	for _, w := range resp.PostgRESTWarnings {
		if w.Severity == models.PostgRESTBreaking {
			s.PostgRESTBreaking++
			continue
		}

		s.PostgRESTWarnings++
	}

	for _, delta := range resp.DataDeltas {
		if delta.RowDelta != 0 || delta.ByteDelta != 0 {
			s.TablesWithDataDiff++
		}

		s.TotalRowDelta += delta.RowDelta
		s.TotalByteDelta += delta.ByteDelta
	}

	return s
}
