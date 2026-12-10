/*
2026 © Postgres.ai
*/

package retrieval

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/components"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestRetrieval_PromotionGateBlocksSnapshotData(t *testing.T) {
	r := &Retrieval{
		State: State{
			status: models.Finished,
			alerts: make(map[models.AlertType]models.Alert),
		},
	}

	r.SetPromotionGate(func(string) (bool, []string) {
		return true, []string{"unapproved column public.users.ssn"}
	})

	err := r.SnapshotData(context.Background(), "dblab_pool")
	require.Error(t, err)
	require.ErrorIs(t, err, ErrPromotionHeld)
	assert.Contains(t, err.Error(), "public.users.ssn")
	assert.Equal(t, models.Finished, r.State.Status(), "promotion hold must not mark retrieval failed")

	alerts := r.State.Alerts()
	require.Contains(t, alerts, models.RefreshSkipped)
	assert.Contains(t, alerts[models.RefreshSkipped].Message, "public.users.ssn")

	// clearing the gate allows checkPromotionGate to pass cleanly.
	r.SetPromotionGate(func(string) (bool, []string) {
		return false, nil
	})
	require.NoError(t, r.checkPromotionGate("dblab_pool"))

	// empty reason list still returns ErrPromotionHeld.
	r.SetPromotionGate(func(string) (bool, []string) {
		return true, nil
	})
	err = r.checkPromotionGate("dblab_pool")
	require.True(t, errors.Is(err, ErrPromotionHeld))
}

func TestRetrieval_HoldRefresh(t *testing.T) {
	held := func(string) (bool, []string) { return true, []string{"unapproved column public.users.ssn"} }
	free := func(string) (bool, []string) { return false, nil }

	testCases := []struct {
		name    string
		mode    models.RetrievalMode
		gate    func(string) (bool, []string)
		refused bool
	}{
		{name: "logical refresh while held", mode: models.Logical, gate: held, refused: true},
		{name: "logical refresh without a hold", mode: models.Logical, gate: free},
		{name: "physical run while held", mode: models.Physical, gate: held},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := &Retrieval{State: State{mode: tc.mode, alerts: make(map[models.AlertType]models.Alert)}}
			r.SetPromotionGate(tc.gate)

			err := r.holdRefresh("dblab_pool")
			if !tc.refused {
				require.NoError(t, err)
				assert.Empty(t, r.State.Alerts())

				return
			}

			require.ErrorIs(t, err, ErrRefreshHeld)
			require.ErrorIs(t, err, ErrPromotionHeld)
			assert.True(t, IsRefreshSkipped(err), "a held refresh is not a failed one")
			assert.Contains(t, r.State.Alerts(), models.RefreshSkipped)
		})
	}
}

func TestRetrieval_HeldFullRefreshTouchesNothing(t *testing.T) {
	for _, mode := range []models.RetrievalMode{models.Logical, models.Physical} {
		t.Run(string(mode), func(t *testing.T) {
			// no docker client: a refresh that went on would panic.
			r, _ := newRunTestRetrieval(t, "dblab_pool")
			r.State.mode = mode
			r.State.status = models.Finished
			r.SetPromotionGate(func(string) (bool, []string) { return true, nil })

			err := r.FullRefresh(context.Background())
			require.ErrorIs(t, err, ErrRefreshHeld)
			assert.True(t, IsRefreshSkipped(err))
			assert.Equal(t, models.Finished, r.State.Status())
			require.NoError(t, r.State.TryStartRefresh(), "the refresh slot is released")
		})
	}
}

func TestRetrieval_PromotionGateIsPerPool(t *testing.T) {
	r := &Retrieval{State: State{mode: models.Logical, alerts: make(map[models.AlertType]models.Alert)}}
	r.SetPromotionGate(func(pool string) (bool, []string) { return pool == "cdc_pool", []string{"held"} })

	require.ErrorIs(t, r.checkPromotionGate("cdc_pool"), ErrPromotionHeld)
	require.NoError(t, r.checkPromotionGate("other_pool"))
	require.NoError(t, r.holdRefresh("other_pool"))
	require.ErrorIs(t, r.holdRefresh("cdc_pool"), ErrRefreshHeld)
}

func TestRetrieval_LogicalSnapshotHeldDuringRefreshIsTakenOnRelease(t *testing.T) {
	const poolName = "dblab_pool"

	r, pm := newRunTestRetrieval(t, poolName)
	r.State.mode = models.Logical
	r.promotionRecheck = 10 * time.Millisecond

	var asked atomic.Int32

	released := &atomic.Bool{}

	// free when the refresh starts, held once it has replaced the data, until released.
	r.SetPromotionGate(func(string) (bool, []string) {
		return asked.Add(1) > 1 && !released.Load(), []string{"unapproved column public.users.ssn"}
	})

	fsm, err := pm.GetFSManager(poolName)
	require.NoError(t, err)

	promoted := make(chan struct{}, 1)
	probe := &refreshProbe{FSManager: fsm, onInitBranching: func() error {
		promoted <- struct{}{}
		return nil
	}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err = r.run(ctx, probe)
	require.ErrorIs(t, err, ErrSnapshotDeferred)
	require.ErrorIs(t, err, ErrPromotionHeld)
	assert.True(t, r.isHeldRunSkipped(err))
	assert.True(t, IsRefreshSkipped(err), "a deferred snapshot is not a failed refresh")

	select {
	case <-promoted:
		t.Fatal("the pool is promoted while the hold lasts")
	case <-time.After(50 * time.Millisecond):
	}

	released.Store(true)

	select {
	case <-promoted:
	case <-time.After(5 * time.Second):
		t.Fatal("the snapshot is not taken once the hold is released")
	}
}

func TestRetrieval_DeferredSnapshotStopsWithItsRun(t *testing.T) {
	const poolName = "dblab_pool"

	r, pm := newRunTestRetrieval(t, poolName)
	r.State.mode = models.Logical
	r.promotionRecheck = 10 * time.Millisecond

	var asked atomic.Int32

	r.SetPromotionGate(func(string) (bool, []string) { return asked.Add(1) > 1, nil })

	fsm, err := pm.GetFSManager(poolName)
	require.NoError(t, err)

	promoted := make(chan struct{}, 1)
	probe := &refreshProbe{FSManager: fsm, onInitBranching: func() error {
		promoted <- struct{}{}
		return nil
	}}

	ctx, cancel := context.WithCancel(context.Background())

	require.ErrorIs(t, r.run(ctx, probe), ErrSnapshotDeferred)

	cancel()

	checked := asked.Load()

	time.Sleep(50 * time.Millisecond)
	assert.LessOrEqual(t, asked.Load(), checked+1, "a cancelled wait stops asking the gate")
	assert.Empty(t, promoted)
}

type snapshotJobProbe struct {
	components.JobRunner
	ran bool
}

func (j *snapshotJobProbe) Run(context.Context) error {
	j.ran = true
	return nil
}

type snapshotReporterProbe struct {
	*snapshotJobProbe
	ids []string
}

func (j *snapshotReporterProbe) CreatedSnapshotIDs() []string {
	return j.ids
}

func TestCollectSnapshotIDsUsesOnlyCompletedJobReports(t *testing.T) {
	r := &Retrieval{}
	reporter := &snapshotReporterProbe{
		snapshotJobProbe: &snapshotJobProbe{},
		ids:              []string{"dblab_pool@new", "", "dblab_pool@new"},
	}
	scheduler := &snapshotJobProbe{}

	ids, err := r.collectSnapshotIDs(context.Background(), []components.JobRunner{reporter, scheduler})
	require.NoError(t, err)
	assert.True(t, reporter.ran)
	assert.True(t, scheduler.ran)
	assert.Equal(t, []string{"dblab_pool@new"}, ids)
}
