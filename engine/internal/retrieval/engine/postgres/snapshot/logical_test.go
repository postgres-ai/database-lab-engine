/*
2026 © Postgres.ai
*/

package snapshot

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/dbmarker"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util"
)

type stubSnapshotFSManager struct {
	pool.FSManager
	existing map[string]bool
	created  []string
}

func (m *stubSnapshotFSManager) CreateSnapshot(_, dataStateAt string) (string, error) {
	id := "dblab_pool@snapshot_" + dataStateAt
	if m.existing[id] {
		return "", thinclones.NewSnapshotExistsError(id)
	}

	m.existing[id] = true
	m.created = append(m.created, id)

	return id, nil
}

func TestNextMonotonicDataStateAt(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 500_000_000, time.UTC)

	t.Run("uses truncated UTC now when ahead of previous marker", func(t *testing.T) {
		got := nextMonotonicDataStateAt("20261210110000", now)
		assert.Equal(t, time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), got)
	})

	t.Run("bumps by one second when previous marker equals or exceeds now", func(t *testing.T) {
		same := nextMonotonicDataStateAt("20261210120000", now)
		assert.Equal(t, time.Date(2026, 12, 10, 12, 0, 1, 0, time.UTC), same)

		ahead := nextMonotonicDataStateAt("20261210120005", now)
		assert.Equal(t, time.Date(2026, 12, 10, 12, 0, 6, 0, time.UTC), ahead)
	})

	t.Run("handles empty or unparseable previous marker", func(t *testing.T) {
		assert.Equal(t, time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), nextMonotonicDataStateAt("", now))
		assert.Equal(t, time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), nextMonotonicDataStateAt("invalid", now))
	})
}

func TestLogicalInitial_RepeatedSnapshotsDoNotCollide(t *testing.T) {
	dataDir := t.TempDir()
	marker := dbmarker.NewMarker(dataDir)
	require.NoError(t, marker.CreateConfig())

	initialDSA := time.Now().UTC().Add(2 * time.Second).Format(util.DataStateAtFormat)
	require.NoError(t, marker.SaveConfig(&dbmarker.Config{
		DataType:    dbmarker.LogicalDataType,
		DataStateAt: initialDSA,
	}))

	fsm := &stubSnapshotFSManager{existing: make(map[string]bool)}
	job := &LogicalInitial{
		cloneManager: fsm,
		dbMarker:     marker,
	}

	// First snapshot uses the marker's initial dataStateAt directly.
	id1, dsa1, err := job.createSnapshotWithMonotonicFallback(extractDataStateAt(marker))
	require.NoError(t, err)
	assert.Equal(t, initialDSA, dsa1)
	assert.Equal(t, "dblab_pool@snapshot_"+initialDSA, id1)
	require.NoError(t, job.markDatabaseData(dsa1, dsa1 != initialDSA))

	// Second snapshot without logicalDump rewriting dbmarker must not collide;
	// it bumps the timestamp monotonically and updates dbmarker.
	prevDSA := extractDataStateAt(marker)
	id2, dsa2, err := job.createSnapshotWithMonotonicFallback(prevDSA)
	require.NoError(t, err)
	assert.NotEqual(t, id1, id2)
	assert.Greater(t, dsa2, dsa1)
	require.NoError(t, job.markDatabaseData(dsa2, dsa2 != prevDSA))

	cfg, err := marker.GetConfig()
	require.NoError(t, err)
	assert.Equal(t, dsa2, cfg.DataStateAt)
	assert.Equal(t, dbmarker.LogicalDataType, cfg.DataType)

	// Third immediate snapshot also succeeds without colliding with the second.
	prevDSA = extractDataStateAt(marker)
	id3, dsa3, err := job.createSnapshotWithMonotonicFallback(prevDSA)
	require.NoError(t, err)
	assert.NotEqual(t, id2, id3)
	assert.Greater(t, dsa3, dsa2)
	require.NoError(t, job.markDatabaseData(dsa3, dsa3 != prevDSA))

	cfg, err = marker.GetConfig()
	require.NoError(t, err)
	assert.Equal(t, dsa3, cfg.DataStateAt)
	assert.Len(t, fsm.created, 3)
}
