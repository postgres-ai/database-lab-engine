package cloning

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones/zfs"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const testDSN = "host=127.0.0.1 port=6001 user=alice dbname=postgres"

type fakeCheckpointProv struct {
	mu           sync.Mutex
	calls        []string
	checkErr     error
	checkPGMajor string
	markErr      error
	stopErr      error
	rollbackErr  error
	startErr     error
	recoverErr   error
	created      []models.CheckpointCreateRequest
	statusSeen   models.StatusCode
	pending      map[string]bool
	base         *Base
}

func (f *fakeCheckpointProv) record(call string) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
}

func (f *fakeCheckpointProv) setPending(cloneID string, val bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.pending == nil {
		f.pending = make(map[string]bool)
	}

	if val {
		f.pending[cloneID] = true
	} else {
		delete(f.pending, cloneID)
	}
}

func (f *fakeCheckpointProv) isPending(cloneID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.pending[cloneID]
}

func (f *fakeCheckpointProv) CreateCheckpoint(_ *resources.Session, clone *models.Clone,
	req models.CheckpointCreateRequest) (models.Checkpoint, error) {
	f.record("create")
	f.created = append(f.created, req)

	return models.Checkpoint{Name: req.Name, SnapshotID: "pool/branch/main/" + clone.ID + "/r0@cp_" + req.Name,
		CreatedAt: models.NewLocalTime(time.Now()), Message: req.Message, Auto: req.Auto, PGMajor: clone.DBVersion}, nil
}

func (f *fakeCheckpointProv) ListCheckpoints(_ *resources.Session, _ *models.Clone) ([]models.Checkpoint, error) {
	f.record("list")
	return []models.Checkpoint{{Name: "a"}, {Name: "b"}}, nil
}

func (f *fakeCheckpointProv) DeleteCheckpoint(_ *resources.Session, _ *models.Clone, _ string) error {
	f.record("delete")
	return nil
}

func (f *fakeCheckpointProv) CheckRewind(_ *resources.Session, _ *models.Clone, name string) (models.Checkpoint, error) {
	f.record("check")
	return models.Checkpoint{Name: name, PGMajor: f.checkPGMajor}, f.checkErr
}

func (f *fakeCheckpointProv) MarkPendingRewind(_ *resources.Session, clone *models.Clone, _ string) error {
	f.record("mark")

	if f.markErr != nil {
		return f.markErr
	}

	f.setPending(clone.ID, true)

	return nil
}

func (f *fakeCheckpointProv) ClearPendingRewind(_ *resources.Session, clone *models.Clone) error {
	f.record("clear")
	f.setPending(clone.ID, false)

	return nil
}

func (f *fakeCheckpointProv) HasPendingRewind(_ *resources.Session, clone *models.Clone) bool {
	return f.isPending(clone.ID)
}

func (f *fakeCheckpointProv) RecoverRewind(_ context.Context, _ *resources.Session, clone *models.Clone) error {
	f.record("recover:" + clone.ID)

	if f.recoverErr != nil {
		return f.recoverErr
	}

	f.setPending(clone.ID, false)

	return nil
}

func (f *fakeCheckpointProv) StopCloneForRewind(_ context.Context, _ *resources.Session, clone *models.Clone) error {
	f.record("stop")

	if f.base != nil {
		f.base.cloneMutex.RLock()
		f.statusSeen = f.base.clones[clone.ID].Clone.Status.Code
		f.base.cloneMutex.RUnlock()
	}

	return f.stopErr
}

func (f *fakeCheckpointProv) RollbackCheckpoint(_ *resources.Session, _ *models.Clone, name string) (models.Checkpoint, error) {
	f.record("rollback")
	return models.Checkpoint{Name: name, SnapshotID: "ds@cp_" + name}, f.rollbackErr
}

func (f *fakeCheckpointProv) StartCloneAfterRewind(_ *resources.Session, _ *models.Clone) error {
	f.record("start")
	return f.startErr
}

func newCheckpointBase(t *testing.T, prov *fakeCheckpointProv, code models.StatusCode) *Base {
	t.Helper()

	dsa := models.NewLocalTime(time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC))
	b := &Base{
		clones:         make(map[string]*CloneWrapper),
		checkpointProv: prov,
		snapshotBox:    SnapshotBox{items: make(map[string]*models.Snapshot)},
	}
	prov.base = b

	b.setWrapper("c1", &CloneWrapper{
		Clone: &models.Clone{ID: "c1", Branch: "main", DBVersion: "16", Status: models.Status{Code: code},
			Snapshot: &models.Snapshot{ID: "pool@snap", DataStateAt: dsa},
			DB:       models.Database{ConnStr: testDSN, Host: "127.0.0.1", Port: "6001", Username: "alice", DBName: "postgres"}},
		Session:       &resources.Session{Pool: "pool", Port: 6001, User: "alice"},
		TimeStartedAt: time.Now(),
	})

	return b
}

func cloneStatus(b *Base, id string) models.Status {
	w, _ := b.findWrapper(id)
	return w.Clone.Status
}

func TestCheckpointCreateFillsCloneMetadata(t *testing.T) {
	prov := &fakeCheckpointProv{}
	b := newCheckpointBase(t, prov, models.StatusOK)

	cp, err := b.CreateCheckpoint(context.Background(), "c1", models.CheckpointCreateRequest{Name: "before", Message: "m", Auto: true})
	require.NoError(t, err)

	assert.Equal(t, "c1", cp.CloneID)
	assert.Equal(t, "before", cp.Name)
	assert.True(t, cp.Auto)
	assert.Equal(t, "16", cp.PGMajor)
	assert.GreaterOrEqual(t, cp.DurationMs, int64(0))
	require.NotNil(t, cp.DataStateAt)
	assert.Equal(t, 2026, cp.DataStateAt.Year())
	assert.Equal(t, []string{"create"}, prov.calls)
}

func TestCheckpointCreateRefusals(t *testing.T) {
	tests := []struct {
		name    string
		cloneID string
		code    models.StatusCode
		req     models.CheckpointCreateRequest
		wantErr string
	}{
		{name: "invalid name", cloneID: "c1", code: models.StatusOK, req: models.CheckpointCreateRequest{Name: "a;b"}, wantErr: "invalid checkpoint name"},
		{name: "unknown clone", cloneID: "nope", code: models.StatusOK, req: models.CheckpointCreateRequest{Name: "a"}, wantErr: "clone not found"},
		{name: "busy clone", cloneID: "c1", code: models.StatusResetting, req: models.CheckpointCreateRequest{Name: "a"}, wantErr: "must have the OK or WARNING"},
		{name: "upgrading clone", cloneID: "c1", code: models.StatusUpgrading, req: models.CheckpointCreateRequest{Name: "a"}, wantErr: "must have the OK or WARNING"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prov := &fakeCheckpointProv{}
			b := newCheckpointBase(t, prov, tt.code)

			_, err := b.CreateCheckpoint(context.Background(), tt.cloneID, tt.req)
			assert.ErrorContains(t, err, tt.wantErr)
			assert.Empty(t, prov.calls)
		})
	}
}

func TestCheckpointListAndDelete(t *testing.T) {
	prov := &fakeCheckpointProv{}
	b := newCheckpointBase(t, prov, models.StatusOK)

	list, err := b.ListCheckpoints(context.Background(), "c1")
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, "c1", list[0].CloneID)
	assert.NotNil(t, list[1].DataStateAt)

	require.NoError(t, b.DeleteCheckpoint(context.Background(), "c1", "a"))
	assert.ErrorIs(t, b.DeleteCheckpoint(context.Background(), "c1", "$(x)"), zfs.ErrInvalidCheckpointName)
	assert.Equal(t, []string{"list", "delete"}, prov.calls)
}

func TestRewindCheckpointKeepsStableDSN(t *testing.T) {
	prov := &fakeCheckpointProv{checkPGMajor: "16"}
	b := newCheckpointBase(t, prov, models.StatusOK)

	resp, err := b.RewindCheckpoint(context.Background(), "c1", "before")
	require.NoError(t, err)

	assert.Equal(t, []string{"check", "mark", "stop", "rollback", "start", "clear"}, prov.calls)
	assert.Equal(t, models.StatusResetting, prov.statusSeen)
	assert.False(t, prov.isPending("c1"), "marker must be cleared after healthy restart")
	assert.Equal(t, "c1", resp.CloneID)
	assert.Equal(t, "before", resp.Checkpoint.Name)
	assert.Equal(t, "c1", resp.Checkpoint.CloneID)
	assert.Equal(t, testDSN, resp.DSN)
	assert.Equal(t, "127.0.0.1", resp.Host)
	assert.Equal(t, "6001", resp.Port)
	assert.Equal(t, models.StatusOK, resp.Status.Code)
	assert.GreaterOrEqual(t, resp.RewindDurationMs, int64(0))

	w, _ := b.findWrapper("c1")
	assert.Equal(t, testDSN, w.Clone.DB.ConnStr)
	assert.Equal(t, uint(6001), w.Session.Port)
	assert.Equal(t, models.StatusOK, w.Clone.Status.Code)
}

func TestRewindCheckpointFromWarning(t *testing.T) {
	prov := &fakeCheckpointProv{}
	b := newCheckpointBase(t, prov, models.StatusWarning)

	_, err := b.RewindCheckpoint(context.Background(), "c1", "before")
	require.NoError(t, err)
	assert.Equal(t, models.StatusOK, cloneStatus(b, "c1").Code)
}

func TestRewindCheckpointRefusedBeforeStop(t *testing.T) {
	t.Run("checkpoint check error", func(t *testing.T) {
		prov := &fakeCheckpointProv{checkErr: zfs.ErrCheckpointNotFound}
		b := newCheckpointBase(t, prov, models.StatusWarning)

		_, err := b.RewindCheckpoint(context.Background(), "c1", "missing")
		assert.ErrorIs(t, err, zfs.ErrCheckpointNotFound)
		assert.Equal(t, []string{"check"}, prov.calls)
		assert.False(t, prov.isPending("c1"))
		assert.Equal(t, models.StatusWarning, cloneStatus(b, "c1").Code, "previous status is restored")
	})

	t.Run("major PG version mismatch", func(t *testing.T) {
		prov := &fakeCheckpointProv{checkPGMajor: "15"}
		b := newCheckpointBase(t, prov, models.StatusOK)

		_, err := b.RewindCheckpoint(context.Background(), "c1", "pre-upgrade")
		assert.ErrorIs(t, err, zfs.ErrRewindPGMajorMismatch)
		assert.Equal(t, []string{"check"}, prov.calls)
		assert.False(t, prov.isPending("c1"))
		assert.Equal(t, models.StatusOK, cloneStatus(b, "c1").Code, "previous status is restored")
	})

	t.Run("pending marker write failure aborts before stopping clone", func(t *testing.T) {
		prov := &fakeCheckpointProv{markErr: errors.New("disk full")}
		b := newCheckpointBase(t, prov, models.StatusOK)

		_, err := b.RewindCheckpoint(context.Background(), "c1", "before")
		assert.ErrorContains(t, err, "failed to persist rewind state")
		assert.Equal(t, []string{"check", "mark"}, prov.calls)
		assert.Equal(t, models.StatusOK, cloneStatus(b, "c1").Code)
	})
}

func TestRewindCheckpointRefusals(t *testing.T) {
	tests := []struct {
		name    string
		cloneID string
		code    models.StatusCode
		cp      string
		wantErr string
	}{
		{name: "invalid name", cloneID: "c1", code: models.StatusOK, cp: "x`id`", wantErr: "invalid checkpoint name"},
		{name: "unknown clone", cloneID: "nope", code: models.StatusOK, cp: "a", wantErr: "clone not found"},
		{name: "creating clone", cloneID: "c1", code: models.StatusCreating, cp: "a", wantErr: "to be rewound"},
		{name: "fatal clone", cloneID: "c1", code: models.StatusFatal, cp: "a", wantErr: "to be rewound"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prov := &fakeCheckpointProv{}
			b := newCheckpointBase(t, prov, tt.code)

			_, err := b.RewindCheckpoint(context.Background(), tt.cloneID, tt.cp)
			assert.ErrorContains(t, err, tt.wantErr)
			assert.Empty(t, prov.calls)
		})
	}
}

func TestRewindCheckpointFailuresNeverMarkFatal(t *testing.T) {
	boom := errors.New("boom")

	tests := []struct {
		name        string
		prov        *fakeCheckpointProv
		wantCalls   []string
		wantErr     string
		wantPending bool
	}{
		{
			name:        "stop fails leaves pending marker for crash recovery",
			prov:        &fakeCheckpointProv{stopErr: boom},
			wantCalls:   []string{"check", "mark", "stop"},
			wantErr:     "boom",
			wantPending: true,
		},
		{
			name:        "rollback fails, clone restarted on current data clears pending marker",
			prov:        &fakeCheckpointProv{rollbackErr: boom},
			wantCalls:   []string{"check", "mark", "stop", "rollback", "start", "clear"},
			wantErr:     "restarted on its current data",
			wantPending: false,
		},
		{
			name:        "rollback and restart fail keeps pending marker on disk",
			prov:        &fakeCheckpointProv{rollbackErr: boom, startErr: errors.New("no start")},
			wantCalls:   []string{"check", "mark", "stop", "rollback", "start"},
			wantErr:     "restarting the clone also failed",
			wantPending: true,
		},
		{
			name:        "start fails keeps pending marker on disk",
			prov:        &fakeCheckpointProv{startErr: boom},
			wantCalls:   []string{"check", "mark", "stop", "rollback", "start"},
			wantErr:     "boom",
			wantPending: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newCheckpointBase(t, tt.prov, models.StatusOK)

			_, err := b.RewindCheckpoint(context.Background(), "c1", "a")
			assert.ErrorContains(t, err, tt.wantErr)
			assert.Equal(t, tt.wantCalls, tt.prov.calls)
			assert.Equal(t, tt.wantPending, tt.prov.isPending("c1"))

			status := cloneStatus(b, "c1")
			assert.Equal(t, models.StatusWarning, status.Code)
			assert.Contains(t, status.Message, cloneMessageRewindWarning)
		})
	}
}

func TestRewindCheckpointSerializesWithCreate(t *testing.T) {
	prov := &fakeCheckpointProv{}
	b := newCheckpointBase(t, prov, models.StatusOK)

	unlock := b.lockCheckpoints("c1")

	done := make(chan struct{})

	go func() {
		defer close(done)

		_, _ = b.CreateCheckpoint(context.Background(), "c1", models.CheckpointCreateRequest{Name: "x"})
	}()

	select {
	case <-done:
		t.Fatal("create must wait for the checkpoint lock")
	case <-time.After(50 * time.Millisecond):
	}

	unlock()
	<-done

	assert.Equal(t, []string{"create"}, prov.calls)
}

func TestRewindBlocksDestroyResetUpgradeAndIdleSweeper(t *testing.T) {
	t.Run("destroy is refused while rewinding", func(t *testing.T) {
		prov := &fakeCheckpointProv{}
		b := newCheckpointBase(t, prov, models.StatusResetting)
		w, _ := b.findWrapper("c1")
		w.Clone.Status.Message = cloneMessageRewinding

		err := b.destroyPreChecks("c1", w)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "clone is being rewound")
		assert.Equal(t, models.StatusResetting, w.Clone.Status.Code)
		assert.Equal(t, cloneMessageRewinding, w.Clone.Status.Message)
	})

	t.Run("reset is refused while rewinding", func(t *testing.T) {
		prov := &fakeCheckpointProv{}
		b := newCheckpointBase(t, prov, models.StatusResetting)
		w, _ := b.findWrapper("c1")
		w.Clone.Status.Message = cloneMessageRewinding

		err := b.ResetClone("c1", types.ResetCloneRequest{Latest: true})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "clone is being rewound")
		assert.Equal(t, cloneMessageRewinding, w.Clone.Status.Message)
	})

	t.Run("upgrade is refused when rewind is unsettled", func(t *testing.T) {
		prov := &fakeCheckpointProv{}
		prov.setPending("c1", true)
		b := newCheckpointBase(t, prov, models.StatusWarning)

		err := b.UpgradeClone("c1", UpgradeRequest{TargetVersion: 17, TargetImage: "postgres:17"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsettled rewind")
	})

	t.Run("idle sweeper skips rewinding clone", func(t *testing.T) {
		prov := &fakeCheckpointProv{}
		b := newCheckpointBase(t, prov, models.StatusResetting)
		b.config = Config{MaxIdleMinutes: 10}
		w, _ := b.findWrapper("c1")
		w.Clone.Status.Message = cloneMessageRewinding
		w.TimeStartedAt = time.Now().Add(-24 * time.Hour)

		isIdle, err := b.isIdleClone(w)
		require.NoError(t, err)
		assert.False(t, isIdle)
	})

	t.Run("idle sweeper skips clone with pending rewind marker", func(t *testing.T) {
		prov := &fakeCheckpointProv{}
		prov.setPending("c1", true)
		b := newCheckpointBase(t, prov, models.StatusWarning)
		b.config = Config{MaxIdleMinutes: 10}
		w, _ := b.findWrapper("c1")
		w.TimeStartedAt = time.Now().Add(-24 * time.Hour)

		isIdle, err := b.isIdleClone(w)
		require.NoError(t, err)
		assert.False(t, isIdle)
	})
}

func TestRewindHasUnsettledRewind(t *testing.T) {
	prov := &fakeCheckpointProv{}
	b := newCheckpointBase(t, prov, models.StatusOK)

	assert.False(t, b.HasUnsettledRewind("missing"))
	assert.False(t, b.HasUnsettledRewind("c1"))

	prov.setPending("c1", true)
	assert.True(t, b.HasUnsettledRewind("c1"))

	prov.setPending("c1", false)
	w, _ := b.findWrapper("c1")
	w.Clone.Status = models.Status{Code: models.StatusResetting, Message: cloneMessageRewinding}
	assert.True(t, b.HasUnsettledRewind("c1"))
}

func TestRewindStartupRecoveryAndFilterProtection(t *testing.T) {
	t.Run("recovers clones marked rewinding or carrying a pending marker", func(t *testing.T) {
		prov := &fakeCheckpointProv{}
		prov.setPending("pending_marker", true)
		b := newCheckpointBase(t, prov, models.StatusOK)

		b.setWrapper("rewinding_status", &CloneWrapper{
			Clone:   &models.Clone{ID: "rewinding_status", Status: models.Status{Code: models.StatusResetting, Message: cloneMessageRewinding}},
			Session: &resources.Session{Pool: "pool", Port: 6002},
		})
		b.setWrapper("pending_marker", &CloneWrapper{
			Clone:   &models.Clone{ID: "pending_marker", Status: models.Status{Code: models.StatusWarning, Message: cloneMessageRewindWarning}},
			Session: &resources.Session{Pool: "pool", Port: 6003},
		})

		b.RecoverInterruptedRewinds(context.Background())

		assert.ElementsMatch(t, []string{"recover:rewinding_status", "recover:pending_marker"}, prov.calls)
		assert.Equal(t, models.StatusOK, cloneStatus(b, "c1").Code, "untouched clone stays OK")
		assert.Equal(t, models.StatusWarning, cloneStatus(b, "rewinding_status").Code)
		assert.Equal(t, cloneMessageRewindRecovered, cloneStatus(b, "rewinding_status").Message)
		assert.Equal(t, models.StatusWarning, cloneStatus(b, "pending_marker").Code)
		assert.False(t, prov.isPending("pending_marker"))
	})

	t.Run("failed recovery keeps WARNING status and pending marker for filterRunningClones", func(t *testing.T) {
		prov := &fakeCheckpointProv{recoverErr: errors.New("docker unreachable")}
		prov.setPending("c1", true)
		b := newCheckpointBase(t, prov, models.StatusResetting)
		w, _ := b.findWrapper("c1")
		w.Clone.Status.Message = cloneMessageRewinding

		b.RecoverInterruptedRewinds(context.Background())

		assert.Equal(t, models.StatusWarning, cloneStatus(b, "c1").Code, "failed recovery must never mark FATAL")
		assert.Contains(t, cloneStatus(b, "c1").Message, cloneMessageRewindUnsettled)
		assert.True(t, prov.isPending("c1"))
	})

	t.Run("filterRunningClones keeps containerless clone with pending rewind and drops ordinary stopped clone", func(t *testing.T) {
		dockerCli, err := client.New(client.WithHost("tcp://127.0.0.1:1"))
		require.NoError(t, err)

		realProv, err := provision.New(
			context.Background(),
			&provision.Config{PortPool: provision.PortPool{From: 6000, To: 6010}},
			&resources.DB{},
			dockerCli,
			pool.NewPoolManager(&pool.Config{}, runners.NewLocalRunner(false)),
			"inst", "net", "",
		)
		require.NoError(t, err)

		cpProv := &fakeCheckpointProv{}
		cpProv.setPending("pending_clone", true)

		b := &Base{
			clones:         make(map[string]*CloneWrapper),
			provision:      realProv,
			checkpointProv: cpProv,
			snapshotBox: SnapshotBox{
				items: map[string]*models.Snapshot{
					"pool@snap": {ID: "pool@snap"},
				},
			},
		}

		b.setWrapper("pending_clone", &CloneWrapper{
			Clone: &models.Clone{
				ID:       "pending_clone",
				Snapshot: &models.Snapshot{ID: "pool@snap"},
				Status:   models.Status{Code: models.StatusWarning, Message: cloneMessageRewindUnsettled},
			},
			Session: &resources.Session{Pool: "pool", Port: 6001},
		})
		b.setWrapper("stopped_clone", &CloneWrapper{
			Clone: &models.Clone{
				ID:       "stopped_clone",
				Snapshot: &models.Snapshot{ID: "pool@snap"},
				Status:   models.Status{Code: models.StatusOK},
			},
			Session: &resources.Session{Pool: "pool", Port: 6002},
		})

		b.filterRunningClones(context.Background())

		_, keptPending := b.findWrapper("pending_clone")
		_, keptStopped := b.findWrapper("stopped_clone")
		assert.True(t, keptPending, "clone with pending rewind must survive filterRunningClones so cleanupInvalidClones never destroys its dataset")
		assert.False(t, keptStopped, "ordinary stopped clone is filtered out")
	})
}

func TestRewindSurfacesFailedRestartCallback(t *testing.T) {
	failing := func(context.Context, string) error { return errors.New("isolation failed") }
	incomplete := cloneMessageRestartIncomplete + " Cause: isolation failed"
	recoveredIncomplete := models.Status{Code: models.StatusWarning, Message: cloneMessageRewindRecovered + " " + incomplete}

	t.Run("rewind leaves the running clone in warning", func(t *testing.T) {
		prov := &fakeCheckpointProv{checkPGMajor: "16"}
		b := newCheckpointBase(t, prov, models.StatusOK)
		b.SetOnCloneRestarted(failing)

		resp, err := b.RewindCheckpoint(context.Background(), "c1", "before")
		require.NoError(t, err)

		assert.Equal(t, models.Status{Code: models.StatusWarning, Message: incomplete}, resp.Status)
		assert.Equal(t, resp.Status, cloneStatus(b, "c1"))
	})

	t.Run("startup recovery adds the failure to the recovered warning", func(t *testing.T) {
		prov := &fakeCheckpointProv{}
		prov.setPending("c1", true)
		b := newCheckpointBase(t, prov, models.StatusOK)
		b.SetOnCloneRestarted(failing)

		b.RecoverInterruptedRewinds(context.Background())

		assert.Equal(t, recoveredIncomplete, cloneStatus(b, "c1"))
	})

	t.Run("startup recovery without a callback is delivered on registration", func(t *testing.T) {
		prov := &fakeCheckpointProv{}
		prov.setPending("c1", true)
		b := newCheckpointBase(t, prov, models.StatusOK)

		b.RecoverInterruptedRewinds(context.Background())
		require.Equal(t, cloneMessageRewindRecovered, cloneStatus(b, "c1").Message)

		b.SetOnCloneRestarted(failing)

		assert.Equal(t, recoveredIncomplete, cloneStatus(b, "c1"))
	})
}
