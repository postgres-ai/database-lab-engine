/*
2021 © Postgres.ai
*/

package zfs

import (
	"gitlab.com/postgres-ai/database-lab/v3/internal/zfscmd"
)

type dsType string

const (
	snapshotType   dsType = "snapshot"
	fileSystemType dsType = "filesystem"
)

const (
	compressRatioColumn     = "compressratio"
	availableColumn         = "available"
	typeColumn              = "type"
	referencedColumn        = "referenced"
	logicalReferencedColumn = "logicalreferenced"
	logicalUsedColumn       = "logicalused"
	usedBySnapshotsColumn   = "usedbysnapshots"
	usedByChildrenColumn    = "usedbychildren"
)

type snapshotFields []string

type snapshotSorting []zfscmd.SortKey

type snapshotFilter struct {
	fields  snapshotFields
	sorting snapshotSorting
	dsType  dsType
	pool    string
}

var defaultFields = snapshotFields{
	nameColumn,
	usedColumn,
	mountpointColumn,
	compressRatioColumn,
	availableColumn,
	typeColumn,
	originColumn,
	creationColumn,
	referencedColumn,
	logicalReferencedColumn,
	logicalUsedColumn,
	usedBySnapshotsColumn,
	usedByChildrenColumn,
	dataStateAtLabel,
	branchProp,
	messageProp,
}

var defaultSorting = snapshotSorting{
	{Property: dataStateAtLabel, Descending: true},
	{Property: creationColumn, Descending: true},
}

// listOptions turns the filter into a zfs list query. Without a pool it covers every imported pool.
func (f snapshotFilter) listOptions() zfscmd.ListOptions {
	scope := zfscmd.Scope{Types: []zfscmd.DatasetType{zfscmd.DatasetType(f.dsType)}}

	if f.pool != "" {
		scope.Targets = []string{f.pool}
		scope.Recursive = true
	}

	return zfscmd.ListOptions{Scope: scope, Columns: f.fields, Sort: f.sorting}
}
