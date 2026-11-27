/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNameValidation(t *testing.T) {
	tests := []struct {
		name     string
		dataset  bool
		snapshot bool
		bookmark bool
	}{
		{name: "pool", dataset: true},
		{name: "pool/branch/main/clone_1/r0", dataset: true},
		{name: "_pool/ds.1:a-b", dataset: true},
		{name: "pool/ds@snapshot_20260101", snapshot: true},
		{name: "pool/ds@s.1:a-b", snapshot: true},
		{name: "pool/ds#dle_pull_cloud_s1", bookmark: true},
		{name: ""},
		{name: "-pool"},
		{name: "pool/ds@"},
		{name: "pool/ds@-s"},
		{name: "pool/ds@a/b"},
		{name: "pool/ds@a@b"},
		{name: "@snapshot"},
		{name: "pool/ds#"},
		{name: "pool/../ds"},
		{name: "pool/ds@a..b"},
		{name: "pool/ds#a..b"},
		{name: "pool ds"},
		{name: "pool/ds;id"},
		{name: "pool/ds$(id)"},
		{name: "pool/ds\n"},
		{name: "pool,other"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.dataset, IsDatasetName(tc.name))
			assert.Equal(t, tc.snapshot, IsSnapshotName(tc.name))
			assert.Equal(t, tc.bookmark, IsBookmarkName(tc.name))
		})
	}
}
