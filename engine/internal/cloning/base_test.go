/*
2021 © Postgres.ai
*/

package cloning

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	pkgerrors "github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/webhooks"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/branching"
)

func TestBaseCloningSuite(t *testing.T) {
	suite.Run(t, new(BaseCloningSuite))
}

type BaseCloningSuite struct {
	cloning *Base

	suite.Suite
}

func (s *BaseCloningSuite) SetupSuite() {
	prov, err := newProvisioner()
	s.Require().NoError(err)

	cloning := &Base{
		clones:      make(map[string]*CloneWrapper),
		provision:   prov,
		snapshotBox: SnapshotBox{items: make(map[string]*models.Snapshot)},
	}

	s.cloning = cloning
}

func (s *BaseCloningSuite) TearDownTest() {
	s.cloning.resetClones()
	s.cloning.resetSnapshots(make(map[string]*models.Snapshot), nil)
}

func (s *BaseCloningSuite) TestFindWrapper() {
	wrapper, ok := s.cloning.findWrapper("testCloneID")
	assert.False(s.T(), ok)
	assert.Nil(s.T(), wrapper)

	s.cloning.setWrapper("testCloneID", &CloneWrapper{Clone: &models.Clone{ID: "testCloneID"}})

	wrapper, ok = s.cloning.findWrapper("testCloneID")
	assert.True(s.T(), ok)
	assert.NotNil(s.T(), wrapper)
	assert.Equal(s.T(), CloneWrapper{Clone: &models.Clone{ID: "testCloneID"}}, *wrapper)
}

func (s *BaseCloningSuite) TestCloneList() {
	clone1 := &models.Clone{CreatedAt: &models.LocalTime{Time: time.Date(2020, 02, 20, 01, 23, 45, 0, time.UTC)}}
	clone2 := &models.Clone{CreatedAt: &models.LocalTime{Time: time.Date(2020, 06, 23, 10, 31, 27, 0, time.UTC)}}
	clone3 := &models.Clone{CreatedAt: &models.LocalTime{Time: time.Date(2020, 05, 20, 00, 43, 21, 0, time.UTC)}}

	s.cloning.setWrapper("testCloneID1", &CloneWrapper{Clone: clone1})
	s.cloning.setWrapper("testCloneID2", &CloneWrapper{Clone: clone2})
	s.cloning.setWrapper("testCloneID3", &CloneWrapper{Clone: clone3})

	list := s.cloning.GetClones()

	assert.Equal(s.T(), 3, len(list))

	// Check clone order.
	assert.Equal(s.T(), []*models.Clone{
		{CreatedAt: &models.LocalTime{Time: time.Date(2020, 06, 23, 10, 31, 27, 0, time.UTC)}},
		{CreatedAt: &models.LocalTime{Time: time.Date(2020, 05, 20, 00, 43, 21, 0, time.UTC)}},
		{CreatedAt: &models.LocalTime{Time: time.Date(2020, 02, 20, 01, 23, 45, 0, time.UTC)}},
	}, list)
}

func (s *BaseCloningSuite) TestUpdateStatus() {
	s.cloning.setWrapper("testCloneID", &CloneWrapper{Clone: &models.Clone{Status: models.Status{
		Code:    models.StatusCreating,
		Message: models.CloneMessageCreating,
	}}})

	wrapper, ok := s.cloning.findWrapper("testCloneID")
	require.True(s.T(), ok)
	require.NotNil(s.T(), wrapper)

	err := s.cloning.UpdateCloneStatus("testCloneID", models.Status{
		Code:    models.StatusOK,
		Message: models.CloneMessageOK,
	})
	require.NoError(s.T(), err)

	wrapper, ok = s.cloning.findWrapper("testCloneID")
	require.True(s.T(), ok)
	require.NotNil(s.T(), wrapper)

	assert.Equal(s.T(), models.Status{
		Code:    models.StatusOK,
		Message: models.CloneMessageOK,
	}, wrapper.Clone.Status)
}

func (s *BaseCloningSuite) TestDeleteClone() {
	wrapper, ok := s.cloning.findWrapper("testCloneID")
	assert.False(s.T(), ok)
	assert.Nil(s.T(), wrapper)

	s.cloning.setWrapper("testCloneID", &CloneWrapper{})

	wrapper, ok = s.cloning.findWrapper("testCloneID")
	require.True(s.T(), ok)
	require.NotNil(s.T(), wrapper)
	assert.Equal(s.T(), CloneWrapper{}, *wrapper)

	s.cloning.deleteClone("testCloneID")

	wrapper, ok = s.cloning.findWrapper("testCloneID")
	assert.False(s.T(), ok)
	assert.Nil(s.T(), wrapper)
}

func (s *BaseCloningSuite) TestLenClones() {
	lenClones := s.cloning.lenClones()
	assert.Equal(s.T(), 0, lenClones)

	s.cloning.setWrapper("testCloneID1", &CloneWrapper{})
	s.cloning.setWrapper("testCloneID2", &CloneWrapper{})

	lenClones = s.cloning.lenClones()
	assert.Equal(s.T(), 2, lenClones)

	s.cloning.deleteClone("testCloneID1")

	lenClones = s.cloning.lenClones()
	assert.Equal(s.T(), 1, lenClones)
}

func TestCalculateProtectionTime(t *testing.T) {
	tests := []struct {
		name            string
		config          Config
		durationMinutes *uint
		expectNil       bool
		minExpiry       time.Duration
		maxExpiry       time.Duration
	}{
		{name: "nil duration uses default", config: Config{ProtectionLeaseDurationMinutes: 60}, durationMinutes: nil, expectNil: false, minExpiry: 59 * time.Minute, maxExpiry: 61 * time.Minute},
		{name: "explicit duration overrides default", config: Config{ProtectionLeaseDurationMinutes: 60}, durationMinutes: ptrUint(120), expectNil: false, minExpiry: 119 * time.Minute, maxExpiry: 121 * time.Minute},
		{name: "zero duration with no max returns nil (forever)", config: Config{ProtectionLeaseDurationMinutes: 60, ProtectionMaxDurationMinutes: 0}, durationMinutes: ptrUint(0), expectNil: true},
		{name: "zero duration with max uses max", config: Config{ProtectionLeaseDurationMinutes: 60, ProtectionMaxDurationMinutes: 120}, durationMinutes: ptrUint(0), expectNil: false, minExpiry: 119 * time.Minute, maxExpiry: 121 * time.Minute},
		{name: "duration exceeding max is capped", config: Config{ProtectionLeaseDurationMinutes: 60, ProtectionMaxDurationMinutes: 120}, durationMinutes: ptrUint(300), expectNil: false, minExpiry: 119 * time.Minute, maxExpiry: 121 * time.Minute},
		{name: "duration within max is used", config: Config{ProtectionLeaseDurationMinutes: 60, ProtectionMaxDurationMinutes: 300}, durationMinutes: ptrUint(120), expectNil: false, minExpiry: 119 * time.Minute, maxExpiry: 121 * time.Minute},
		{name: "default zero duration with no max returns nil", config: Config{ProtectionLeaseDurationMinutes: 0, ProtectionMaxDurationMinutes: 0}, durationMinutes: nil, expectNil: true},
		{name: "default zero duration with max uses max", config: Config{ProtectionLeaseDurationMinutes: 0, ProtectionMaxDurationMinutes: 60}, durationMinutes: nil, expectNil: false, minExpiry: 59 * time.Minute, maxExpiry: 61 * time.Minute},
		{name: "1 minute duration", config: Config{}, durationMinutes: ptrUint(1), expectNil: false, minExpiry: 50 * time.Second, maxExpiry: 70 * time.Second},
		{name: "7 days duration", config: Config{}, durationMinutes: ptrUint(10080), expectNil: false, minExpiry: 10079 * time.Minute, maxExpiry: 10081 * time.Minute},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := &Base{config: tt.config}
			result := base.calculateProtectionTime(tt.durationMinutes)

			if tt.expectNil {
				assert.Nil(t, result)
			} else {
				require.NotNil(t, result)
				expiresIn := time.Until(result.Time)
				assert.GreaterOrEqual(t, expiresIn, tt.minExpiry)
				assert.LessOrEqual(t, expiresIn, tt.maxExpiry)
			}
		})
	}
}

func TestCalculateProtectionTime_EdgeCases(t *testing.T) {
	t.Run("max equals requested duration", func(t *testing.T) {
		base := &Base{config: Config{ProtectionMaxDurationMinutes: 60}}
		result := base.calculateProtectionTime(ptrUint(60))

		require.NotNil(t, result)
		expiresIn := time.Until(result.Time)
		assert.GreaterOrEqual(t, expiresIn, 59*time.Minute)
		assert.LessOrEqual(t, expiresIn, 61*time.Minute)
	})

	t.Run("max is 1 minute and request is 1 minute", func(t *testing.T) {
		base := &Base{config: Config{ProtectionMaxDurationMinutes: 1}}
		result := base.calculateProtectionTime(ptrUint(1))

		require.NotNil(t, result)
		expiresIn := time.Until(result.Time)
		assert.Greater(t, expiresIn, time.Duration(0))
		assert.LessOrEqual(t, expiresIn, 2*time.Minute)
	})

	t.Run("very large duration is capped by max", func(t *testing.T) {
		base := &Base{config: Config{ProtectionMaxDurationMinutes: 60}}
		result := base.calculateProtectionTime(ptrUint(999999))

		require.NotNil(t, result)
		expiresIn := time.Until(result.Time)
		assert.GreaterOrEqual(t, expiresIn, 59*time.Minute)
		assert.LessOrEqual(t, expiresIn, 61*time.Minute)
	})

	t.Run("nil config protection lease with explicit duration", func(t *testing.T) {
		base := &Base{config: Config{}}
		result := base.calculateProtectionTime(ptrUint(30))

		require.NotNil(t, result)
		expiresIn := time.Until(result.Time)
		assert.GreaterOrEqual(t, expiresIn, 29*time.Minute)
		assert.LessOrEqual(t, expiresIn, 31*time.Minute)
	})
}

func ptrUint(v uint) *uint {
	return &v
}

func (s *BaseCloningSuite) TestGetExpectedCloningTime() {
	t := s.T()

	result := s.cloning.getExpectedCloningTime()
	assert.Equal(t, 0.0, result, "expected zero when no clones exist")

	s.cloning.setWrapper("clone1", &CloneWrapper{Clone: &models.Clone{Metadata: models.CloneMetadata{CloningTime: 2.0}}})
	s.cloning.setWrapper("clone2", &CloneWrapper{Clone: &models.Clone{Metadata: models.CloneMetadata{CloningTime: 4.0}}})
	s.cloning.setWrapper("clone3", &CloneWrapper{Clone: &models.Clone{Metadata: models.CloneMetadata{CloningTime: 6.0}}})

	result = s.cloning.getExpectedCloningTime()
	assert.Equal(t, 4.0, result, "expected average of 2, 4, 6")
}

func (s *BaseCloningSuite) TestGetExpectedCloningTimeSingleClone() {
	t := s.T()

	s.cloning.setWrapper("clone1", &CloneWrapper{Clone: &models.Clone{Metadata: models.CloneMetadata{CloningTime: 3.5}}})

	result := s.cloning.getExpectedCloningTime()
	assert.Equal(t, 3.5, result)
}

func (s *BaseCloningSuite) TestGetExpectedCloningTimeZeroValues() {
	t := s.T()

	s.cloning.setWrapper("clone1", &CloneWrapper{Clone: &models.Clone{Metadata: models.CloneMetadata{CloningTime: 0.0}}})
	s.cloning.setWrapper("clone2", &CloneWrapper{Clone: &models.Clone{Metadata: models.CloneMetadata{CloningTime: 0.0}}})

	result := s.cloning.getExpectedCloningTime()
	assert.Equal(t, 0.0, result)
}

func (s *BaseCloningSuite) TestUpdateCloneStatusNotFound() {
	t := s.T()

	err := s.cloning.UpdateCloneStatus("nonexistent", models.Status{Code: models.StatusOK, Message: models.CloneMessageOK})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func (s *BaseCloningSuite) TestUpdateCloneSnapshot() {
	t := s.T()

	originalSnapshot := &models.Snapshot{ID: "snap1"}
	newSnapshot := &models.Snapshot{ID: "snap2"}

	s.cloning.setWrapper("clone1", &CloneWrapper{Clone: &models.Clone{ID: "clone1", Snapshot: originalSnapshot}})

	err := s.cloning.UpdateCloneSnapshot("clone1", newSnapshot)
	require.NoError(t, err)

	w, ok := s.cloning.findWrapper("clone1")
	require.True(t, ok)
	assert.Equal(t, "snap2", w.Clone.Snapshot.ID)
}

func (s *BaseCloningSuite) TestUpdateCloneSnapshotNotFound() {
	t := s.T()

	err := s.cloning.UpdateCloneSnapshot("nonexistent", &models.Snapshot{ID: "snap1"})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestConnectionString(t *testing.T) {
	tests := []struct {
		name     string
		host     string
		port     string
		username string
		dbname   string
		expected string
	}{
		{name: "standard values", host: "localhost", port: "5432", username: "postgres", dbname: "testdb", expected: "host='localhost' port=5432 user='postgres' database='testdb'"},
		{name: "custom host and port", host: "10.0.0.1", port: "6000", username: "admin", dbname: "mydb", expected: "host='10.0.0.1' port=6000 user='admin' database='mydb'"},
		{name: "socket path host", host: "/var/run/postgres", port: "5433", username: "user1", dbname: "db1", expected: "host='/var/run/postgres' port=5433 user='user1' database='db1'"},
		{name: "empty dbname", host: "localhost", port: "5432", username: "postgres", dbname: "", expected: "host='localhost' port=5432 user='postgres' database=''"},
		{name: "dbname with single quote", host: "localhost", port: "5432", username: "postgres", dbname: "test'db", expected: "host='localhost' port=5432 user='postgres' database='test\\'db'"},
		{name: "dbname with spaces", host: "localhost", port: "5432", username: "postgres", dbname: "my database", expected: "host='localhost' port=5432 user='postgres' database='my database'"},
		{name: "dbname with backslash", host: "localhost", port: "5432", username: "postgres", dbname: `test\db`, expected: `host='localhost' port=5432 user='postgres' database='test\\db'`},
		{name: "username with single quote", host: "localhost", port: "5432", username: "user'name", dbname: "testdb", expected: `host='localhost' port=5432 user='user\'name' database='testdb'`},
		{name: "username with backslash", host: "localhost", port: "5432", username: `user\name`, dbname: "testdb", expected: `host='localhost' port=5432 user='user\\name' database='testdb'`},
		{name: "combined quote and backslash in dbname", host: "localhost", port: "5432", username: "postgres", dbname: `test\'db`, expected: `host='localhost' port=5432 user='postgres' database='test\\\'db'`},
		{name: "host with single quote", host: "host'name", port: "5432", username: "postgres", dbname: "testdb", expected: `host='host\'name' port=5432 user='postgres' database='testdb'`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := connectionString(tt.host, tt.port, tt.username, tt.dbname)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestGetCloningState(t *testing.T) {
	base := &Base{
		config:      Config{ProtectionLeaseDurationMinutes: 60, ProtectionMaxDurationMinutes: 120},
		clones:      make(map[string]*CloneWrapper),
		snapshotBox: SnapshotBox{items: make(map[string]*models.Snapshot)},
	}

	state := base.GetCloningState()
	assert.Equal(t, uint64(0), state.NumClones)
	assert.Equal(t, 0.0, state.ExpectedCloningTime)
	assert.Equal(t, uint(60), state.ProtectionLeaseDurationMinutes)
	assert.Equal(t, uint(120), state.ProtectionMaxDurationMinutes)
	assert.Empty(t, state.Clones)

	base.setWrapper("c1", &CloneWrapper{Clone: &models.Clone{
		CreatedAt: &models.LocalTime{Time: time.Now()},
		Metadata:  models.CloneMetadata{CloningTime: 1.5},
	}})

	state = base.GetCloningState()
	assert.Equal(t, uint64(1), state.NumClones)
	assert.Equal(t, 1.5, state.ExpectedCloningTime)
}

func TestWithBranchDeletionLock(t *testing.T) {
	c := &Base{
		clones: map[string]*CloneWrapper{
			"clone1": {Clone: &models.Clone{ID: "clone1", Snapshot: &models.Snapshot{ID: "pool@snap2"}}},
		},
	}

	t.Run("runs destroy when no listed snapshot has a registered clone", func(t *testing.T) {
		called := false

		err := c.WithBranchDeletionLock([]string{"pool@snap1"}, func() error {
			called = true
			return nil
		})

		require.NoError(t, err)
		assert.True(t, called)
	})

	t.Run("refuses and skips destroy when a listed snapshot has a registered clone", func(t *testing.T) {
		called := false

		err := c.WithBranchDeletionLock([]string{"pool@snap1", "pool@snap2"}, func() error {
			called = true
			return nil
		})

		require.Error(t, err)
		assert.False(t, called)
		assert.Contains(t, err.Error(), "dependent clone")
	})
}

func (s *BaseCloningSuite) TestUpgradeClonePreChecks() {
	tests := []struct {
		name    string
		cloneID string
		wrapper *CloneWrapper
		wantErr string
	}{
		{name: "clone not found", cloneID: "missing", wantErr: "the clone not found"},
		{name: "clone without a session", cloneID: "noSession", wrapper: &CloneWrapper{Clone: &models.Clone{ID: "noSession"}}, wantErr: "clone is not started yet"},
		{name: "clone without an origin snapshot", cloneID: "noSnapshot", wrapper: &CloneWrapper{Clone: &models.Clone{ID: "noSnapshot", Status: models.Status{Code: models.StatusOK}}, Session: &resources.Session{Pool: "testPool"}}, wantErr: "no origin snapshot"},
		{name: "clone still creating", cloneID: "creating", wrapper: startedWrapper("creating", models.StatusCreating), wantErr: "but it is CREATING"},
		{name: "clone already upgrading", cloneID: "upgrading", wrapper: startedWrapper("upgrading", models.StatusUpgrading), wantErr: "but it is UPGRADING"},
		{name: "clone in fatal state", cloneID: "fatal", wrapper: startedWrapper("fatal", models.StatusFatal), wantErr: "but it is FATAL"},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			if tt.wrapper != nil {
				s.cloning.setWrapper(tt.cloneID, tt.wrapper)
			}

			err := s.cloning.UpgradeClone(tt.cloneID, UpgradeRequest{TargetVersion: 17, TargetImage: "img:17"})

			s.Require().Error(err)
			s.Contains(err.Error(), tt.wantErr)
		})
	}
}

func (s *BaseCloningSuite) TestMarkUpgradingClaimsOnlyIdleClones() {
	s.cloning.setWrapper("okClone", startedWrapper("okClone", models.StatusOK))

	s.Require().NoError(s.cloning.markUpgrading("okClone"))

	wrapper, ok := s.cloning.findWrapper("okClone")
	s.Require().True(ok)
	s.Equal(models.StatusUpgrading, wrapper.Clone.Status.Code)

	// The second caller loses the race because the claim and the check share one lock.
	err := s.cloning.markUpgrading("okClone")

	s.Require().Error(err)
	s.Contains(err.Error(), "but it is UPGRADING")
	s.Equal(models.StatusUpgrading, wrapper.Clone.Status.Code)
}

func (s *BaseCloningSuite) TestMarkUpgradingRetriesAfterAFailedUpgrade() {
	s.cloning.setWrapper("warned", startedWrapper("warned", models.StatusWarning))

	// Every upgrade that converts nothing leaves the clone running and in WARNING, so refusing
	// that status would make one aborted attempt permanent.
	s.Require().NoError(s.cloning.markUpgrading("warned"))

	wrapper, ok := s.cloning.findWrapper("warned")
	s.Require().True(ok)
	s.Equal(models.StatusUpgrading, wrapper.Clone.Status.Code)
}

func (s *BaseCloningSuite) TestMarkUpgradingLeavesForeignStatusAlone() {
	s.cloning.setWrapper("resetting", startedWrapper("resetting", models.StatusResetting))

	s.Require().Error(s.cloning.markUpgrading("resetting"))

	wrapper, ok := s.cloning.findWrapper("resetting")
	s.Require().True(ok)
	s.Equal(models.StatusResetting, wrapper.Clone.Status.Code, "a refused claim must not disturb the clone")
}

type cleanupRunner struct {
	destroyErr error
	attempts   int
}

func (r *cleanupRunner) Run(cmd string, _ ...bool) (string, error) {
	switch cmd {
	case "zfs list -H -o name -r testPool":
		return "testPool/branch/main/c1/r0", nil
	case "zfs list -H -o origin -r testPool/branch/main/c1":
		return "-\ntestPool@snapshot_20260813", nil
	case "zfs destroy -r testPool/branch/main/c1":
		r.attempts++
		return "", r.destroyErr
	}

	return "", nil
}

func TestUpdateCloneProtectionBeforeDeletion(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("meta", 0700))
	w := startedWrapper("c1", models.StatusOK)
	base := &Base{clones: map[string]*CloneWrapper{"c1": w}}

	protected, err := base.UpdateClone("c1", types.CloneUpdateRequest{Protected: true})
	require.NoError(t, err)
	require.ErrorContains(t, base.DestroyClone("c1"), "clone is protected")

	_, err = base.UpdateClone("c1", types.CloneUpdateRequest{Protected: false})
	require.NoError(t, err)
	require.NoError(t, base.destroyPreChecks("c1", w))
	assert.True(t, protected.Protected)
	assert.Equal(t, models.StatusOK, protected.Status.Code)
}

func TestProtectionRenewalDuringLeaseCheck(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("meta", 0700))
	w := startedWrapper("c1", models.StatusOK)
	events := make(chan webhooks.EventTyper, 4)
	base := &Base{clones: map[string]*CloneWrapper{"c1": w}, webhookCh: events}
	patch := types.CloneUpdateRequest{Protected: true, ProtectionDurationMinutes: ptrUint(60)}
	_, err := base.UpdateClone("c1", patch)
	require.NoError(t, err)

	base.processProtectionLease(w, 2*time.Hour)
	base.processProtectionLease(w, 2*time.Hour)
	require.Len(t, events, 1)
	assert.Equal(t, webhooks.CloneProtectionExpiringEvent, (<-events).GetType())

	w.Clone.ProtectedTill = models.NewLocalTime(time.Now().Add(-time.Minute))
	base.processProtectionLease(w, time.Minute)
	require.Len(t, events, 1)
	assert.Equal(t, webhooks.CloneProtectionExpiredEvent, (<-events).GetType())
	require.False(t, w.Clone.Protected)

	w.Clone.Protected = true
	w.Clone.ProtectedTill = models.NewLocalTime(time.Now().Add(-time.Minute))
	var checks sync.WaitGroup
	checks.Go(func() { base.processProtectionLease(w, time.Minute) })
	_, err = base.UpdateClone("c1", patch)
	checks.Wait()
	require.NoError(t, err)
	require.True(t, w.Clone.IsProtected())
	require.False(t, w.Clone.ProtectionWarningSent)
	require.ErrorContains(t, base.destroyPreChecks("c1", w), "clone is protected")
}

func TestDestroyCloneRetriesDatasetCleanup(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.MkdirAll("pools/testPool", 0700))
	require.NoError(t, os.Mkdir("meta", 0700))
	require.NoError(t, os.WriteFile("lsblk", []byte("#!/bin/sh\necho '{}'\n"), 0700))
	require.NoError(t, os.WriteFile("docker", []byte("#!/bin/sh\necho stop >> stops\n"), 0700))
	require.NoError(t, os.WriteFile("rm", []byte("#!/bin/sh\nexit 0\n"), 0700))
	t.Setenv("PATH", dir)

	runner := &cleanupRunner{destroyErr: errors.New("dataset is busy")}
	pm := pool.NewPoolManager(&pool.Config{MountDir: filepath.Join(dir, "pools")}, runner,
		pool.WithFSInfo(func(string) (string, error) { return "zfs", nil }))
	require.NoError(t, pm.ReloadPools())
	prov, err := provision.New(t.Context(), &provision.Config{PortPool: provision.PortPool{From: 1, To: 5}},
		&resources.DB{}, nil, pm, "instance", "network", "")
	require.NoError(t, err)

	observed, events := make(chan string, 2), make(chan webhooks.EventTyper, 2)
	base := NewBase(&Config{}, &global.Config{}, prov, nil, observed, events)
	w := startedWrapper("c1", models.StatusOK)
	w.Clone.Branch, w.Clone.Snapshot.Pool, w.Session.Port, w.Clone.DB.Port = "main", "testPool", 1, "1"
	w.Clone.DB.ConnStr = cloneConnStr(w.Clone.DB)
	id := w.Clone.Snapshot.ID
	base.snapshotBox.items[id] = &models.Snapshot{ID: id, NumClones: 1}
	base.setWrapper("c1", w)
	base.SaveClonesState()

	require.ErrorIs(t, base.DestroyCloneSync("c1"), runner.destroyErr)
	assert.Equal(t, 1, base.lenClones())
	assert.Equal(t, 1, base.GetCloneNumber(id))
	require.Len(t, observed, 1)
	assert.Equal(t, "c1", <-observed)
	require.Len(t, events, 1)
	stop := (<-events).(webhooks.CloneEvent)
	assert.Equal(t, "clone_stop", stop.GetType())
	assert.Equal(t, uint(1), stop.Port)
	assert.Equal(t, "c1", stop.EntityID)

	clone, err := base.GetClone("c1")
	require.NoError(t, err)
	assert.Empty(t, clone.DB.Port)
	assert.Empty(t, clone.DB.ConnStr)
	list := base.GetClones()
	require.Len(t, list, 1)
	assert.Empty(t, list[0].DB.Port)
	assert.Empty(t, list[0].DB.ConnStr)
	require.Error(t, base.UpdateCloneStatus("c1", models.Status{Code: models.StatusExporting}))
	require.Error(t, base.UpdateCloneStatus("c1", models.Status{Code: models.StatusOK}))
	assert.Equal(t, models.StatusFatal, w.Clone.Status.Code)

	require.NoError(t, base.RestoreClonesState())
	base.snapshotBox.items[id].NumClones = 0
	base.RecoverInterruptedUpgrades()
	base.restartCloneContainers(t.Context())
	base.filterRunningClones(t.Context())
	restored, ok := base.findWrapper("c1")
	require.True(t, ok)
	assert.Equal(t, models.StatusFatal, restored.Clone.Status.Code)
	assert.Contains(t, restored.Clone.Status.Message, "dataset is busy")
	assert.True(t, restored.CleanupPending)
	assert.Equal(t, 1, base.GetCloneNumber(id))
	require.ErrorContains(t, base.ResetClone("c1", types.ResetCloneRequest{}), "being deleted")
	_, err = base.UpdateClone("c1", types.CloneUpdateRequest{Protected: true})
	require.ErrorContains(t, err, "being deleted")
	assert.False(t, restored.Clone.Protected)
	require.ErrorIs(t, base.DestroyCloneSync("c1"), runner.destroyErr)

	runner.destroyErr = nil
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go base.runIdleCheck(ctx)
		synctest.Wait()
		time.Sleep(idleCheckDuration)
		synctest.Wait()
		require.Len(t, events, 1)
		event := (<-events).(webhooks.CloneEvent)
		assert.Equal(t, webhooks.CloneDeleteEvent, event.GetType())
		assert.Equal(t, uint(1), event.Port)
	})
	assert.Equal(t, 3, runner.attempts)
	stops, err := os.ReadFile("stops")
	require.NoError(t, err)
	assert.Equal(t, "stop\n", string(stops))
	assert.Equal(t, 0, base.GetCloneNumber(id))
	assert.Empty(t, observed)
	assert.Empty(t, events)
	require.NoError(t, base.RestoreClonesState())
	assert.Zero(t, base.lenClones())
}

func TestCleanupMissingPoolRetainsClone(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("meta", 0700))
	prov, err := newProvisioner()
	require.NoError(t, err)
	base := NewBase(&Config{}, &global.Config{}, prov, nil, nil, nil)
	w := startedWrapper("c1", models.StatusOK)
	w.Clone.Snapshot.Pool = "missing"
	w.CleanupPending = true
	base.setWrapper("c1", w)

	base.filterRunningClones(t.Context())
	require.ErrorContains(t, base.DestroyCloneSync("c1"), "pool manager not found")
	require.NoError(t, base.RestoreClonesState())
	restored, ok := base.findWrapper("c1")
	require.True(t, ok)
	retry, err := base.shouldDestroy(restored)
	require.NoError(t, err)
	assert.True(t, retry)
}

func TestObservationExportClaim(t *testing.T) {
	w := startedWrapper("c1", models.StatusOK)
	base := &Base{clones: map[string]*CloneWrapper{"c1": w}}
	export := models.Status{Code: models.StatusExporting}
	require.NoError(t, base.UpdateCloneStatus("c1", export))
	require.Error(t, base.destroyPreChecks("c1", w))
	require.Error(t, base.markResetting("c1", w))
	require.Error(t, base.UpdateCloneStatus("c1", export))
	require.NoError(t, base.UpdateCloneStatus("c1", models.Status{Code: models.StatusOK}))
	require.NoError(t, base.markResetting("c1", w))
	require.Error(t, base.UpdateCloneStatus("c1", export))
}

func TestDestroyCloneStopFailure(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("meta", 0700))
	prov, err := newProvisioner()
	require.NoError(t, err)
	base := NewBase(&Config{}, &global.Config{}, prov, nil, nil, nil)
	base.setWrapper("c1", startedWrapper("c1", models.StatusOK))

	require.ErrorContains(t, base.DestroyCloneSync("c1"), "failed to stop clone")
	require.NoError(t, base.RestoreClonesState())
	w, ok := base.findWrapper("c1")
	require.True(t, ok)
	assert.Equal(t, models.StatusWarning, w.Clone.Status.Code)
	assert.False(t, w.CleanupPending)
	retry, err := base.shouldDestroy(w)
	require.NoError(t, err)
	assert.False(t, retry)
}

func TestDestroyFatalCloneStopFailure(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("meta", 0700))
	prov, err := newProvisioner()
	require.NoError(t, err)
	base := NewBase(&Config{MaxIdleMinutes: 10}, &global.Config{}, prov, nil, nil, nil)
	w := startedWrapper("c1", models.StatusFatal)
	w.TimeStartedAt = time.Now().Add(-24 * time.Hour)
	base.setWrapper("c1", w)

	require.ErrorContains(t, base.DestroyCloneSync("c1"), "failed to stop clone")
	assert.Equal(t, models.StatusFatal, w.Clone.Status.Code)
	assert.False(t, w.CleanupPending)
	retry, err := base.shouldDestroy(w)
	require.NoError(t, err)
	assert.True(t, retry, "the next sweep must retry a fatal clone that could not be stopped")
}

func TestSweeperRefusesACloneProtectedAfterTheIdlenessCheck(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("meta", 0700))
	prov, err := newProvisioner()
	require.NoError(t, err)
	base := NewBase(&Config{MaxIdleMinutes: 10}, &global.Config{}, prov, nil, nil, nil)
	w := startedWrapper("c1", models.StatusFatal)
	w.Clone.Status.Message = "reset failed"
	w.TimeStartedAt = time.Now().Add(-24 * time.Hour)
	base.setWrapper("c1", w)

	// the idleness check reads the protection, then waits for this lock to look up dependent snapshots.
	base.snapshotBox.snapshotMutex.Lock()

	var sweep sync.WaitGroup
	sweep.Go(func() { base.destroyIdleClones(t.Context()) })
	time.Sleep(100 * time.Millisecond)

	base.cloneMutex.Lock()
	w.Clone.Protected = true
	base.cloneMutex.Unlock()
	base.snapshotBox.snapshotMutex.Unlock()
	sweep.Wait()

	base.cloneMutex.RLock()
	status := w.Clone.Status
	base.cloneMutex.RUnlock()
	assert.Equal(t, models.Status{Code: models.StatusFatal, Message: "reset failed"}, status)

	require.NoError(t, base.destroyPreChecks("c1", w), "a user may still delete a protected fatal clone")

	w.CleanupPending = true
	w.Clone.Status.Code = models.StatusFatal
	require.NoError(t, base.sweepPreChecks("c1", w), "a cleanup retry must not stop at the protection of a deleted clone")
}

func TestDestroyCloneClaim(t *testing.T) {
	base := &Base{clones: make(map[string]*CloneWrapper)}
	w := startedWrapper("c1", models.StatusOK)
	base.setWrapper("c1", w)
	require.NoError(t, base.destroyPreChecks("c1", w))
	require.Error(t, base.UpdateCloneStatus("c1", models.Status{Code: models.StatusExporting}))
	assert.Equal(t, models.StatusDeleting, w.Clone.Status.Code)
	require.Error(t, base.DestroyCloneSync("c1"))
	require.Error(t, base.ResetClone("c1", types.ResetCloneRequest{}))

	replacement := startedWrapper("c1", models.StatusOK)
	require.False(t, base.setWrapper("c1", replacement))
	base.deleteClone("c1")
	require.True(t, base.setWrapper("c1", replacement))
	require.Error(t, base.startDestroy("c1", w, base.destroyPreChecks))
	assert.Equal(t, models.StatusOK, replacement.Clone.Status.Code)
}

func (s *BaseCloningSuite) TestDestroyRefusedWhileUpgrading() {
	s.cloning.setWrapper("upgradingClone", startedWrapper("upgradingClone", models.StatusUpgrading))

	wrapper, ok := s.cloning.findWrapper("upgradingClone")
	s.Require().True(ok)

	err := s.cloning.destroyPreChecks("upgradingClone", wrapper)

	s.Require().Error(err)
	s.Contains(err.Error(), "clone is being upgraded")
	s.Equal(models.StatusUpgrading, wrapper.Clone.Status.Code, "the pre-check must not move the clone to DELETING")
}

func (s *BaseCloningSuite) TestResetRefusedWhileUpgrading() {
	s.cloning.setWrapper("upgradingClone", startedWrapper("upgradingClone", models.StatusUpgrading))

	err := s.cloning.ResetClone("upgradingClone", types.ResetCloneRequest{Latest: true})

	s.Require().Error(err)
	s.Contains(err.Error(), "clone is being upgraded")
}

func TestResetFailureStatus(t *testing.T) {
	testCases := []struct {
		name       string
		err        error
		wasFatal   bool
		wantStatus models.Status
	}{
		{name: "a failure before the teardown keeps a fatal clone fatal", wasFatal: true,
			err:        provision.NewCloneIntactError(errors.New("snapshot not found")),
			wantStatus: models.Status{Code: models.StatusFatal, Message: "snapshot not found"}},
		{name: "a failure after the teardown is fatal",
			err:        pkgerrors.Wrap(errors.New("zfs clone error"), "failed to create clone"),
			wantStatus: models.Status{Code: models.StatusFatal, Message: "zfs clone error"}},
		{name: "a failure before the teardown warns and keeps the clone usable",
			err: provision.NewCloneIntactError(
				pkgerrors.Wrap(errors.New("pool manager not found: pool1"), "failed to find filesystem manager of this session")),
			wantStatus: models.Status{Code: models.StatusWarning,
				Message: models.CloneMessageResetWarning + " Cause: pool manager not found: pool1"}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantStatus, resetFailureStatus(tc.err, tc.wasFatal))
		})
	}
}

func (s *BaseCloningSuite) TestResetFailureKeepsAnIntactCloneUsable() {
	wrapper := startedWrapper("resetFailedIntactly", models.StatusOK)
	s.cloning.setWrapper("resetFailedIntactly", wrapper)

	err := s.cloning.ResetClone("resetFailedIntactly", types.ResetCloneRequest{})
	s.Require().NoError(err)

	s.assertCloneStatusEventually(wrapper, models.StatusWarning,
		models.CloneMessageResetWarning+" Cause: pool manager not found: testPool")

	s.NotNil(wrapper.Session, "an intact failure keeps the session, so the port stays reserved for a retry")
}

func (s *BaseCloningSuite) TestResetFailureKeepsAFatalCloneSweepable() {
	s.cloning.config = Config{MaxIdleMinutes: 10}

	wrapper := startedWrapper("fatalResetFailed", models.StatusFatal)
	wrapper.TimeStartedAt = time.Now().Add(-24 * time.Hour)
	s.cloning.setWrapper("fatalResetFailed", wrapper)

	err := s.cloning.ResetClone("fatalResetFailed", types.ResetCloneRequest{})
	s.Require().NoError(err)

	s.assertCloneStatusEventually(wrapper, models.StatusFatal, "pool manager not found: testPool")

	remove, err := s.cloning.shouldDestroy(wrapper)
	s.Require().NoError(err)
	s.True(remove, "a dead clone must stay within the reach of the idle sweeper after a failed retry")
}

func (s *BaseCloningSuite) TestResetFailureRestoresTheRevisionOfADependentSnapshotClone() {
	wrapper := startedWrapper("resetFailedDependent", models.StatusOK)
	wrapper.Clone.Branch = "main"
	wrapper.Clone.Snapshot.Pool = "testPool"
	s.cloning.setWrapper("resetFailedDependent", wrapper)

	dependent := branching.CloneName("testPool", "main", "resetFailedDependent", wrapper.Clone.Revision)
	s.cloning.resetSnapshots(map[string]*models.Snapshot{dependent + "@snap": {}}, nil)

	err := s.cloning.ResetClone("resetFailedDependent", types.ResetCloneRequest{})
	s.Require().NoError(err)

	revision := func() int {
		s.cloning.cloneMutex.RLock()
		defer s.cloning.cloneMutex.RUnlock()

		return wrapper.Clone.Revision
	}

	assert.Eventually(s.T(), func() bool { return revision() == 0 }, 5*time.Second, 10*time.Millisecond,
		"an intact failure must restore the revision the clone actually runs on")
}

func (s *BaseCloningSuite) assertCloneStatusEventually(wrapper *CloneWrapper, code models.StatusCode,
	message string) {
	status := func() models.Status {
		s.cloning.cloneMutex.RLock()
		defer s.cloning.cloneMutex.RUnlock()

		return wrapper.Clone.Status
	}

	assert.Eventually(s.T(), func() bool {
		return status().Code == code && status().Message == message
	}, 5*time.Second, 10*time.Millisecond)
}

func (s *BaseCloningSuite) TestIdleSweeperSkipsUpgradingClones() {
	wrapper := startedWrapper("upgradingClone", models.StatusUpgrading)
	wrapper.TimeStartedAt = time.Now().Add(-24 * time.Hour)

	s.cloning.config = Config{MaxIdleMinutes: 10}

	isIdle, err := s.cloning.isIdleClone(wrapper)

	s.Require().NoError(err)
	s.False(isIdle, "an upgrading clone must survive the idle sweeper even with no recent activity")
}

func (s *BaseCloningSuite) TestIdleSweeperRemovesFatalClones() {
	s.cloning.config = Config{MaxIdleMinutes: 10}

	oldFatal := func(cloneID string) *CloneWrapper {
		wrapper := startedWrapper(cloneID, models.StatusFatal)
		wrapper.TimeStartedAt = time.Now().Add(-24 * time.Hour)

		return wrapper
	}

	fatalAfterFailedReset := oldFatal("fatalAfterFailedReset")

	fatalWithoutSession := oldFatal("fatalWithoutSession")
	fatalWithoutSession.Session = nil

	protectedFatal := oldFatal("protectedFatal")
	protectedFatal.Clone.Protected = true

	fatalWithDependents := oldFatal("fatalWithDependents")
	fatalWithDependents.Clone.Branch = "main"
	fatalWithDependents.Clone.Snapshot.Pool = "testPool"

	dependent := branching.CloneName("testPool", "main", "fatalWithDependents", fatalWithDependents.Clone.Revision)
	s.cloning.resetSnapshots(map[string]*models.Snapshot{dependent + "@snap": {}}, nil)

	testCases := []struct {
		name    string
		wrapper *CloneWrapper
		isIdle  bool
	}{
		{name: "a fatal clone that kept the session of a failed reset", wrapper: fatalAfterFailedReset, isIdle: true},
		{name: "a fatal clone without a session", wrapper: fatalWithoutSession, isIdle: true},
		{name: "a protected fatal clone", wrapper: protectedFatal, isIdle: false},
		{name: "a fatal clone with dependent snapshots", wrapper: fatalWithDependents, isIdle: false},
		{name: "a fatal clone younger than the idle limit", wrapper: startedWrapper("freshFatal", models.StatusFatal), isIdle: false},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			isIdle, err := s.cloning.isIdleClone(tc.wrapper)

			s.Require().NoError(err)
			s.Equal(tc.isIdle, isIdle)
		})
	}
}

func (s *BaseCloningSuite) TestUpgradingClonesSelection() {
	s.cloning.setWrapper("ok", startedWrapper("ok", models.StatusOK))
	s.cloning.setWrapper("upgrading", startedWrapper("upgrading", models.StatusUpgrading))
	s.cloning.setWrapper("fatal", startedWrapper("fatal", models.StatusFatal))
	s.cloning.setWrapper("noSession", &CloneWrapper{Clone: &models.Clone{ID: "noSession", Status: models.Status{Code: models.StatusUpgrading}}})

	recovering := s.cloning.clonesToRecover()

	s.Require().Len(recovering, 1, "a started clone marked UPGRADING is recovered; the rest carry no upgrade state")
	s.Equal("upgrading", recovering[0].Clone.ID)
}

func startedWrapper(cloneID string, code models.StatusCode) *CloneWrapper {
	return &CloneWrapper{
		Clone: &models.Clone{
			ID:       cloneID,
			Status:   models.Status{Code: code},
			Snapshot: &models.Snapshot{ID: "testPool@snapshot_20260813"},
		},
		Session:       &resources.Session{Pool: "testPool"},
		TimeStartedAt: time.Now(),
	}
}

func TestReloadRacesWithCloneReaders(t *testing.T) {
	t.Parallel()

	base := &Base{
		config:      Config{AccessHost: "localhost", MaxIdleMinutes: 10, ProtectionLeaseDurationMinutes: 60},
		global:      global.Config{Database: global.Database{Username: "postgres", DBName: "postgres"}},
		clones:      make(map[string]*CloneWrapper),
		snapshotBox: SnapshotBox{items: make(map[string]*models.Snapshot)},
	}

	base.setWrapper("clone1", &CloneWrapper{Clone: &models.Clone{
		ID:        "clone1",
		CreatedAt: &models.LocalTime{Time: time.Now()},
		Status:    models.Status{Code: models.StatusOK},
	}})

	const iterations = 200

	var wg sync.WaitGroup

	wg.Add(2)

	go func() {
		defer wg.Done()

		for i := 0; i < iterations; i++ {
			base.Reload(
				Config{AccessHost: fmt.Sprintf("host-%d", i), MaxIdleMinutes: uint(i), ProtectionLeaseDurationMinutes: uint(i)},
				global.Config{Database: global.Database{Username: "postgres", DBName: fmt.Sprintf("db-%d", i)}},
			)
		}
	}()

	go func() {
		defer wg.Done()

		for i := 0; i < iterations; i++ {
			_, err := base.GetClone("clone1")
			assert.NoError(t, err)

			_ = base.GetCloningState()
			_ = base.calculateProtectionTime(nil)
		}
	}()

	wg.Wait()
}

func TestSettleAfterPanic(t *testing.T) {
	testCases := []struct {
		name       string
		status     models.StatusCode
		transient  models.StatusCode
		settled    models.StatusCode
		wantStatus models.StatusCode
	}{
		{name: "fails a clone still being created", status: models.StatusCreating, transient: models.StatusCreating,
			settled: models.StatusFatal, wantStatus: models.StatusFatal},
		{name: "warns about a clone still being reset", status: models.StatusResetting, transient: models.StatusResetting,
			settled: models.StatusWarning, wantStatus: models.StatusWarning},
		{name: "keeps a clone whose operation has finished", status: models.StatusOK, transient: models.StatusCreating,
			settled: models.StatusFatal, wantStatus: models.StatusOK},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clone := &models.Clone{ID: "c1", Status: models.Status{Code: tc.status}}
			base := &Base{clones: map[string]*CloneWrapper{"c1": {Clone: clone}}}

			base.settleAfterPanic("c1", tc.transient, tc.settled)

			assert.Equal(t, tc.wantStatus, clone.Status.Code)
		})
	}

	t.Run("ignores a clone that is already gone", func(t *testing.T) {
		base := &Base{clones: make(map[string]*CloneWrapper)}

		assert.NotPanics(t, func() { base.settleAfterPanic("c1", models.StatusDeleting, models.StatusFatal) })
	})
}

func TestBackgroundCloneOperationsSettleAfterPanic(t *testing.T) {
	// without a pool manager the provisioner panics as soon as an operation reaches the pool.
	prov, err := provision.New(context.Background(), &provision.Config{PortPool: provision.PortPool{From: 1, To: 5}},
		&resources.DB{}, nil, nil, "instID", "nwID", "")
	require.NoError(t, err)

	testCases := []struct {
		name       string
		run        func(c *Base) error
		wantStatus models.StatusCode
	}{
		{name: "destroy fails the clone", run: func(c *Base) error { return c.DestroyClone("c1") }, wantStatus: models.StatusFatal},
		{name: "reset warns about the clone", run: func(c *Base) error { return c.ResetClone("c1", types.ResetCloneRequest{}) },
			wantStatus: models.StatusWarning},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clone := &models.Clone{ID: "c1", Snapshot: &models.Snapshot{ID: "snap1"}, Status: models.Status{Code: models.StatusOK}}
			base := &Base{
				clones:    map[string]*CloneWrapper{"c1": {Clone: clone, Session: &resources.Session{Pool: "pool1"}}},
				provision: prov,
			}

			require.NoError(t, tc.run(base))

			status := func() models.Status {
				base.cloneMutex.RLock()
				defer base.cloneMutex.RUnlock()

				return clone.Status
			}

			assert.Eventually(t, func() bool { return status().Code == tc.wantStatus }, 5*time.Second, 10*time.Millisecond)
			assert.Equal(t, clonePanicMessage, status().Message)
		})
	}
}

func TestCloneConnStr(t *testing.T) {
	t.Run("plain values stay unquoted", func(t *testing.T) {
		cloneDB := models.Database{Host: "10.0.0.1", Port: "6000", Username: "alice", DBName: "shop"}
		assert.Equal(t, "host=10.0.0.1 port=6000 user=alice dbname=shop", cloneConnStr(cloneDB))
	})

	for _, value := range []string{"app.24", "with space", "it's", `back\slash`, `double"quote`, ""} {
		t.Run("parses back "+value, func(t *testing.T) {
			cfg, err := pgconn.ParseConfig(cloneConnStr(models.Database{Host: "10.0.0.1", Port: "6000", Username: "u" + value, DBName: "d" + value}))
			require.NoError(t, err)
			assert.Equal(t, "u"+value, cfg.User)
			assert.Equal(t, "d"+value, cfg.Database)
		})
	}
}

func TestGetSocketConnStr(t *testing.T) {
	for _, value := range []string{"plain", "with space", "it's", `back\slash`} {
		t.Run(value, func(t *testing.T) {
			connStr := getSocketConnStr(&resources.Session{SocketHost: "/sockets/" + value, User: value, Port: 6000})

			_, err := pq.NewConnector(connStr)
			require.NoError(t, err)

			cfg, err := pgconn.ParseConfig(connStr)
			require.NoError(t, err)
			assert.Equal(t, "/sockets/"+value, cfg.Host)
			assert.Equal(t, value, cfg.User)
			assert.Equal(t, "postgres", cfg.Database)
		})
	}
}
