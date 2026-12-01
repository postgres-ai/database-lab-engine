/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// columnsAt builds columns from attnum and name pairs, in attnum order.
func columnsAt(pairs ...any) []models.ColumnSchema {
	out := make([]models.ColumnSchema, 0, len(pairs))
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, models.ColumnSchema{AttNum: pairs[i].(int), Name: pairs[i+1].(string)})
	}

	return out
}

func TestMapColumnNames(t *testing.T) {
	swapped := columnsAt(1, "id", 2, "note", 3, "email")
	swappedFormer := map[string][]int{"email": {2}, "note": {3}}
	reused := columnsAt(1, "id", 2, "old_a", 3, "a")
	generated := append(columnsAt(1, "id", 2, "label"), models.ColumnSchema{AttNum: 3, Name: "full", Generated: true})

	cases := []struct {
		name    string
		names   []string
		columns []models.ColumnSchema
		former  map[string][]int
		want    []string
		wantErr string
	}{
		{name: "unchanged", names: []string{"id", "note"}, columns: columnsAt(1, "id", 2, "note"), want: []string{"id", "note"}},
		{name: "renamed", names: []string{"id", "note"}, columns: columnsAt(1, "id", 2, "Memo"),
			former: map[string][]int{"note": {2}}, want: []string{"id", "Memo"}},
		{name: "written before a swap", names: []string{"id", "email", "note"}, columns: swapped, former: swappedFormer,
			want: []string{"id", "note", "email"}},
		{name: "written after a swap", names: []string{"id", "note", "email"}, columns: swapped, former: swappedFormer,
			want: []string{"id", "note", "email"}},
		{name: "written before the name was taken again", names: []string{"id", "a"}, columns: reused,
			former: map[string][]int{"a": {2}}, want: []string{"id", "old_a"}},
		{name: "written after the name was taken again", names: []string{"id", "old_a", "a"}, columns: reused,
			former: map[string][]int{"a": {2}}, want: []string{"id", "old_a", "a"}},
		{name: "a name between two renames", names: []string{"id", "memo"}, columns: columnsAt(1, "id", 2, "remark"),
			former: map[string][]int{"note": {2}}, want: []string{"id", "remark"}},
		{name: "a dropped column", names: []string{"id", "label", "note"}, columns: columnsAt(1, "id", 2, "label"),
			former: map[string][]int{"note": {3}}, want: []string{"id", "label", "note"}},
		{name: "a column dropped and added again", names: []string{"id", "bio", "prefs"},
			columns: columnsAt(1, "id", 3, "prefs", 4, "bio"), former: map[string][]int{"bio": {2}},
			want: []string{"id", "bio", "prefs"}},
		{name: "a dropped name a renamed column has now", names: []string{"id", "b", "c"}, columns: columnsAt(1, "id", 3, "b"),
			former: map[string][]int{"b": {2}, "c": {3}}, want: []string{"id", droppedColumnPrefix + "b", "b"}},
		{name: "generated columns are never sent", names: []string{"id", "label"}, columns: generated, want: []string{"id", "label"}},
		{name: "a publication column list", names: []string{"id", "label", "gone"},
			columns: columnsAt(1, "id", 2, "secret", 3, "label"), want: []string{"id", "label", "gone"}},
		{name: "a schema without attnums", names: []string{"x"}, columns: []models.ColumnSchema{{Name: "id"}}, want: []string{"x"}},
		{name: "a dropped or a renamed column", names: []string{"id", "tmp"}, columns: columnsAt(1, "id", 4, "other"),
			wantErr: "column tmp can be more than one column"},
		{name: "renamed columns that cannot line up", names: []string{"id", "memo"}, columns: columnsAt(1, "id", 2, "k", 3, "remark"),
			former: map[string][]int{"memo": {3}}, wantErr: "do not match the table"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mapColumnNames(tc.names, tc.columns, tc.former)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
