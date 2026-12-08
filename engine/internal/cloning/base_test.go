/*
2021 © Postgres.ai
*/

package cloning

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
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

func (s *BaseCloningSuite) TestConnectToCloneWithoutSession() {
	t := s.T()

	s.cloning.setWrapper("creating", &CloneWrapper{Clone: &models.Clone{ID: "creating", Status: models.Status{Code: models.StatusCreating}}})

	_, err := s.cloning.ConnectToClone(context.Background(), "creating")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not running")

	_, err = s.cloning.CloneUserIsSuperuser(context.Background(), "creating")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not running")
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

func (s *BaseCloningSuite) TestIdleSweeperSkipsUpgradingClones() {
	wrapper := startedWrapper("upgradingClone", models.StatusUpgrading)
	wrapper.TimeStartedAt = time.Now().Add(-24 * time.Hour)

	s.cloning.config = Config{MaxIdleMinutes: 10}

	isIdle, err := s.cloning.isIdleClone(wrapper)

	s.Require().NoError(err)
	s.False(isIdle, "an upgrading clone must survive the idle sweeper even with no recent activity")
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

			base.cloneMutex.RLock()
			destroying := base.clones["c1"].destroying
			base.cloneMutex.RUnlock()
			assert.False(t, destroying, "a destruction that ended without removing the clone can be retried")
		})
	}
}

func TestDestroyCloneLeavesARunningDestructionAlone(t *testing.T) {
	newBase := func() (*Base, *models.Clone) {
		clone := &models.Clone{ID: "c1", Snapshot: &models.Snapshot{ID: "snap1", Pool: "pool1"},
			Status: models.Status{Code: models.StatusDeleting, Message: models.CloneMessageDeleting}}

		// without a provisioner a second destruction would panic and fail the clone.
		w := &CloneWrapper{Clone: clone, Session: &resources.Session{Pool: "pool1"}, destroying: true}

		return &Base{clones: map[string]*CloneWrapper{"c1": w}}, clone
	}

	status := func(base *Base, clone *models.Clone) models.StatusCode {
		base.cloneMutex.RLock()
		defer base.cloneMutex.RUnlock()

		return clone.Status.Code
	}

	t.Run("destroy", func(t *testing.T) {
		base, clone := newBase()

		require.NoError(t, base.DestroyClone("c1"))
		assert.Never(t, func() bool { return status(base, clone) != models.StatusDeleting }, 200*time.Millisecond, 10*time.Millisecond)
	})

	t.Run("synchronous destroy", func(t *testing.T) {
		base, clone := newBase()

		require.ErrorIs(t, base.DestroyCloneSync("c1"), errCloneDeleting)
		assert.Equal(t, models.StatusDeleting, status(base, clone))
	})

	t.Run("reset", func(t *testing.T) {
		base, clone := newBase()

		require.Error(t, base.ResetClone("c1", types.ResetCloneRequest{Latest: true}))
		assert.Equal(t, models.StatusDeleting, status(base, clone))
	})
}

func TestDestroyCloneRetriesACloneRestoredAsDeleting(t *testing.T) {
	testCases := []struct {
		name    string
		destroy func(c *Base) error
	}{
		{name: "destroy", destroy: func(c *Base) error { return c.DestroyClone("c1") }},
		{name: "synchronous destroy", destroy: func(c *Base) error { return c.DestroyCloneSync("c1") }},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// the saved state keeps the DELETING status of a destruction a restart interrupted; the clone has
			// no session here, so the retried destruction removes it at once.
			clone := &models.Clone{ID: "c1", Snapshot: &models.Snapshot{ID: "snap1", Pool: "pool1"},
				Status: models.Status{Code: models.StatusDeleting, Message: models.CloneMessageDeleting}}
			base := &Base{clones: map[string]*CloneWrapper{"c1": {Clone: clone}}}

			require.NoError(t, tc.destroy(base))

			_, err := base.GetClone("c1")
			require.Error(t, err)
		})
	}
}

func TestDestroyCloneThatFailsCanBeRetried(t *testing.T) {
	// a pool manager without pools fails the stop: the provisioner finds no filesystem manager.
	prov, err := provision.New(context.Background(), &provision.Config{PortPool: provision.PortPool{From: 1, To: 5}},
		&resources.DB{}, nil, pool.NewPoolManager(&pool.Config{}, nil), "instID", "nwID", "")
	require.NoError(t, err)

	clone := &models.Clone{ID: "c1", Snapshot: &models.Snapshot{ID: "snap1"}, Status: models.Status{Code: models.StatusOK}}
	base := &Base{clones: map[string]*CloneWrapper{"c1": {Clone: clone, Session: &resources.Session{Pool: "pool1"}}}, provision: prov}

	require.NoError(t, base.DestroyCloneSync("c1"))

	base.cloneMutex.RLock()
	status, destroying := clone.Status.Code, base.clones["c1"].destroying
	base.cloneMutex.RUnlock()

	assert.Equal(t, models.StatusFatal, status)
	assert.False(t, destroying, "a destruction that ended without removing the clone can be retried")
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

func TestRestartedCloneStatus(t *testing.T) {
	cause := errors.New("network detach failed")
	ok := models.Status{Code: models.StatusOK, Message: models.CloneMessageOK}
	warning := models.Status{Code: models.StatusWarning, Message: "Rewind was interrupted."}
	fatal := models.Status{Code: models.StatusFatal, Message: "container is gone"}
	incomplete := cloneMessageRestartIncomplete + " Cause: network detach failed"

	testCases := []struct {
		name   string
		status models.Status
		err    error
		want   models.Status
	}{
		{name: "no error keeps the status", status: ok, want: ok},
		{name: "ok turns into a warning", status: ok, err: cause, want: models.Status{Code: models.StatusWarning, Message: incomplete}},
		{name: "warning keeps its message", status: warning, err: cause,
			want: models.Status{Code: models.StatusWarning, Message: "Rewind was interrupted. " + incomplete}},
		{name: "fatal clone is not running and stays fatal", status: fatal, err: cause, want: fatal},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, restartedCloneStatus(tc.status, tc.err))
		})
	}
}

func TestSetOnCloneRestartedDeliversPendingRestarts(t *testing.T) {
	newBase := func() *Base {
		return &Base{clones: map[string]*CloneWrapper{
			"c1": {Clone: &models.Clone{ID: "c1", Status: models.Status{Code: models.StatusOK, Message: models.CloneMessageOK}}},
			"c2": {Clone: &models.Clone{ID: "c2", Status: models.Status{Code: models.StatusWarning, Message: "Recovered."}}},
		}}
	}

	t.Run("restarts reported before registration are delivered once", func(t *testing.T) {
		base := newBase()
		require.NoError(t, base.notifyCloneRestarted(context.Background(), "c1"))
		require.NoError(t, base.notifyCloneRestarted(context.Background(), "c1"))
		require.NoError(t, base.notifyCloneRestarted(context.Background(), "c2"))

		var delivered []string

		callback := func(_ context.Context, cloneID string) error {
			delivered = append(delivered, cloneID)
			return nil
		}

		base.SetOnCloneRestarted(callback)
		base.SetOnCloneRestarted(callback)
		base.SetOnCloneRestarted(callback)

		assert.Equal(t, []string{"c1", "c2"}, delivered)
		assert.Equal(t, models.StatusOK, base.clones["c1"].Clone.Status.Code)
	})

	t.Run("a registered callback is called directly and its error is returned", func(t *testing.T) {
		base := newBase()
		cause := errors.New("isolation failed")
		base.SetOnCloneRestarted(func(context.Context, string) error { return cause })

		assert.ErrorIs(t, base.notifyCloneRestarted(context.Background(), "c1"), cause)
		assert.Empty(t, base.pendingRestarts)
	})

	t.Run("a failed pending delivery leaves the running clone in warning", func(t *testing.T) {
		base := newBase()
		require.NoError(t, base.notifyCloneRestarted(context.Background(), "c1"))
		require.NoError(t, base.notifyCloneRestarted(context.Background(), "c2"))

		base.SetOnCloneRestarted(func(context.Context, string) error { return errors.New("isolation failed") })

		incomplete := cloneMessageRestartIncomplete + " Cause: isolation failed"
		assert.Equal(t, models.Status{Code: models.StatusWarning, Message: incomplete}, base.clones["c1"].Clone.Status)
		assert.Equal(t, models.Status{Code: models.StatusWarning, Message: "Recovered. " + incomplete}, base.clones["c2"].Clone.Status)
	})

	t.Run("a pending delivery is bounded and running out of time leaves the clone in warning", func(t *testing.T) {
		base := newBase()
		require.NoError(t, base.notifyCloneRestarted(context.Background(), "c1"))

		var (
			deadline time.Time
			bounded  bool
		)

		base.SetOnCloneRestarted(func(ctx context.Context, _ string) error {
			deadline, bounded = ctx.Deadline()

			return context.DeadlineExceeded
		})

		require.True(t, bounded)
		assert.WithinDuration(t, time.Now().Add(pendingRestartTimeout), deadline, pendingRestartTimeout/2)

		incomplete := cloneMessageRestartIncomplete + " Cause: context deadline exceeded"
		assert.Equal(t, models.Status{Code: models.StatusWarning, Message: incomplete}, base.clones["c1"].Clone.Status)
	})

	t.Run("a clone dropped from the registry since is skipped", func(t *testing.T) {
		base := newBase()
		require.NoError(t, base.notifyCloneRestarted(context.Background(), "c1"))
		delete(base.clones, "c1")

		called := false

		base.SetOnCloneRestarted(func(context.Context, string) error {
			called = true
			return nil
		})

		assert.False(t, called)
	})

	t.Run("the callback may register itself again", func(t *testing.T) {
		base := newBase()
		require.NoError(t, base.notifyCloneRestarted(context.Background(), "c1"))

		calls := 0

		var callback CloneRestartedFunc

		callback = func(context.Context, string) error {
			calls++

			base.SetOnCloneRestarted(callback)

			return nil
		}

		base.SetOnCloneRestarted(callback)

		assert.Equal(t, 1, calls)
	})
}
