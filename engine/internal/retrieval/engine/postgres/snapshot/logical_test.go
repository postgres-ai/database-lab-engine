/*
2026 © Postgres.ai
*/

package snapshot

import (
	"errors"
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
	attempts []string
	// onCreate, when set, decides the error of an attempt instead of the exists check,
	// so tests can inject collisions and non-collision failures at exact attempts.
	onCreate func(attempt int, dataStateAt string) error
}

func (m *stubSnapshotFSManager) CreateSnapshot(_, dataStateAt string) (string, error) {
	m.attempts = append(m.attempts, dataStateAt)

	if m.onCreate != nil {
		if err := m.onCreate(len(m.attempts)-1, dataStateAt); err != nil {
			return "", err
		}
	}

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

func TestLogicalInitial_CreateSnapshotWithMonotonicFallback(t *testing.T) {
	t.Run("retries past the first colliding candidate", func(t *testing.T) {
		// A marker ahead of the clock makes every candidate derive from the marker,
		// so the expected attempts do not depend on the wall clock.
		prev, err := util.ParseCustomTime(time.Now().UTC().Add(10 * time.Second).Format(util.DataStateAtFormat))
		require.NoError(t, err)

		markerDSA := prev.Format(util.DataStateAtFormat)
		firstCandidate := prev.Add(time.Second).Format(util.DataStateAtFormat)

		// The marker's own snapshot and the first candidate already exist, so the
		// fallback must land on marker+2s.
		fsm := &stubSnapshotFSManager{
			existing: map[string]bool{
				"dblab_pool@snapshot_" + markerDSA:      true,
				"dblab_pool@snapshot_" + firstCandidate: true,
			},
		}

		job := &LogicalInitial{cloneManager: fsm}

		id, dsa, err := job.createSnapshotWithMonotonicFallback(markerDSA)
		require.NoError(t, err)

		expected := prev.Add(2 * time.Second).Format(util.DataStateAtFormat)
		assert.Equal(t, expected, dsa)
		assert.Equal(t, "dblab_pool@snapshot_"+expected, id)
		assert.Equal(t, []string{markerDSA, firstCandidate, expected}, fsm.attempts)
		assert.Len(t, fsm.created, 1)
	})

	t.Run("gives up after maxSnapshotCollisionRetries with a SnapshotExistsError", func(t *testing.T) {
		fsm := &stubSnapshotFSManager{existing: make(map[string]bool)}
		fsm.onCreate = func(_ int, dataStateAt string) error {
			return thinclones.NewSnapshotExistsError("dblab_pool@snapshot_" + dataStateAt)
		}

		job := &LogicalInitial{cloneManager: fsm}

		_, _, err := job.createSnapshotWithMonotonicFallback("20261125010000")
		require.Error(t, err)

		var existsErr *thinclones.SnapshotExistsError
		require.ErrorAs(t, err, &existsErr)
		assert.Len(t, fsm.attempts, maxSnapshotCollisionRetries+1)
		assert.Empty(t, fsm.created)
	})

	t.Run("propagates non-collision errors from the first attempt without retrying", func(t *testing.T) {
		fsm := &stubSnapshotFSManager{existing: make(map[string]bool)}

		genericErr := errors.New("failed to get a snapshot list")
		fsm.onCreate = func(_ int, _ string) error { return genericErr }

		job := &LogicalInitial{cloneManager: fsm}

		_, _, err := job.createSnapshotWithMonotonicFallback("20261125010000")
		require.ErrorIs(t, err, genericErr)
		assert.Len(t, fsm.attempts, 1)
		assert.Empty(t, fsm.created)
	})

	t.Run("stops retrying on a non-collision error mid-loop", func(t *testing.T) {
		fsm := &stubSnapshotFSManager{existing: make(map[string]bool)}

		genericErr := errors.New("failed to get a snapshot list")
		fsm.onCreate = func(attempt int, dataStateAt string) error {
			if attempt == 0 {
				return thinclones.NewSnapshotExistsError("dblab_pool@snapshot_" + dataStateAt)
			}

			return genericErr
		}

		job := &LogicalInitial{cloneManager: fsm}

		_, _, err := job.createSnapshotWithMonotonicFallback("20261125010000")
		require.ErrorIs(t, err, genericErr)
		assert.Len(t, fsm.attempts, 2)
		assert.Empty(t, fsm.created)
	})
}
