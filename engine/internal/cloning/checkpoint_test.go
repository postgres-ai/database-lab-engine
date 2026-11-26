package cloning

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones/zfs"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const testDSN = "host=127.0.0.1 port=6001 user=alice dbname=postgres"

type fakeCheckpointProv struct {
	mu          sync.Mutex
	calls       []string
	checkErr    error
	stopErr     error
	rollbackErr error
	startErr    error
	created     []models.CheckpointCreateRequest
	statusSeen  models.StatusCode
	base        *Base
}

func (f *fakeCheckpointProv) record(call string) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
}

func (f *fakeCheckpointProv) CreateCheckpoint(_ *resources.Session, clone *models.Clone,
	req models.CheckpointCreateRequest) (models.Checkpoint, error) {
	f.record("create")
	f.created = append(f.created, req)

	return models.Checkpoint{Name: req.Name, SnapshotID: "pool/branch/main/" + clone.ID + "/r0@cp_" + req.Name,
		CreatedAt: models.NewLocalTime(time.Now()), Message: req.Message, Auto: req.Auto}, nil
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
	return models.Checkpoint{Name: name}, f.checkErr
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
	b := &Base{clones: make(map[string]*CloneWrapper), checkpointProv: prov}
	prov.base = b

	b.setWrapper("c1", &CloneWrapper{
		Clone: &models.Clone{ID: "c1", Branch: "main", Status: models.Status{Code: code},
			Snapshot: &models.Snapshot{ID: "pool@snap", DataStateAt: dsa},
			DB:       models.Database{ConnStr: testDSN, Host: "127.0.0.1", Port: "6001", Username: "alice", DBName: "postgres"}},
		Session: &resources.Session{Pool: "pool", Port: 6001, User: "alice"},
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
	prov := &fakeCheckpointProv{}
	b := newCheckpointBase(t, prov, models.StatusOK)

	resp, err := b.RewindCheckpoint(context.Background(), "c1", "before")
	require.NoError(t, err)

	assert.Equal(t, []string{"check", "stop", "rollback", "start"}, prov.calls)
	assert.Equal(t, models.StatusResetting, prov.statusSeen)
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
	prov := &fakeCheckpointProv{checkErr: zfs.ErrCheckpointNotFound}
	b := newCheckpointBase(t, prov, models.StatusWarning)

	_, err := b.RewindCheckpoint(context.Background(), "c1", "missing")
	assert.ErrorIs(t, err, zfs.ErrCheckpointNotFound)
	assert.Equal(t, []string{"check"}, prov.calls)
	assert.Equal(t, models.StatusWarning, cloneStatus(b, "c1").Code, "previous status is restored")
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
		name      string
		prov      *fakeCheckpointProv
		wantCalls []string
		wantErr   string
	}{
		{name: "stop fails", prov: &fakeCheckpointProv{stopErr: boom}, wantCalls: []string{"check", "stop"}, wantErr: "boom"},
		{name: "rollback fails, clone restarted on current data", prov: &fakeCheckpointProv{rollbackErr: boom},
			wantCalls: []string{"check", "stop", "rollback", "start"}, wantErr: "restarted on its current data"},
		{name: "rollback and restart fail", prov: &fakeCheckpointProv{rollbackErr: boom, startErr: errors.New("no start")},
			wantCalls: []string{"check", "stop", "rollback", "start"}, wantErr: "restarting the clone also failed"},
		{name: "start fails", prov: &fakeCheckpointProv{startErr: boom}, wantCalls: []string{"check", "stop", "rollback", "start"}, wantErr: "boom"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newCheckpointBase(t, tt.prov, models.StatusOK)

			_, err := b.RewindCheckpoint(context.Background(), "c1", "a")
			assert.ErrorContains(t, err, tt.wantErr)
			assert.Equal(t, tt.wantCalls, tt.prov.calls)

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
