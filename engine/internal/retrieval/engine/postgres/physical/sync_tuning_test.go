/*
2026 © Postgres.ai
*/

package physical

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func gaugeValue(t *testing.T, g prometheus.Gauge) float64 {
	t.Helper()

	var m dto.Metric
	require.NoError(t, g.Write(&m))

	return m.GetGauge().GetValue()
}

func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()

	var m dto.Metric
	require.NoError(t, c.Write(&m))

	return m.GetCounter().GetValue()
}

func TestSyncLagMonitorAlertsAndMetrics(t *testing.T) {
	var (
		mu       sync.Mutex
		received []SyncAlert
	)

	cfg := SyncLagAlertConfig{
		WarnLagSeconds:       30,
		CriticalLagSeconds:   120,
		WarnBacklogBytes:     512 << 20,
		CriticalBacklogBytes: 2 << 30,
		StallIntervals:       3,
		OnAlert: func(a SyncAlert) {
			mu.Lock()
			received = append(received, a)
			mu.Unlock()
		},
	}

	mon := NewSyncLagMonitor(cfg)
	reg := prometheus.NewRegistry()
	require.NoError(t, mon.Metrics().Register(reg))

	ctx := context.Background()
	now := time.Date(2026, 11, 26, 6, 0, 0, 0, time.UTC)

	// 1. Healthy sample.
	st := mon.Evaluate(ctx, SyncHealthSample{
		ReplayLagSeconds: 5,
		WALBacklogBytes:  16 << 20,
		LastReplayedLSN:  "0/1000000",
		PostgresUp:       true,
		Timestamp:        now,
	})
	assert.True(t, st.Healthy)
	assert.Equal(t, SyncSeverityOK, st.Severity)
	assert.Empty(t, st.ActiveAlerts)
	assert.Equal(t, float64(5), gaugeValue(t, mon.Metrics().ReplayLagSeconds))
	assert.Equal(t, float64(16<<20), gaugeValue(t, mon.Metrics().WALBacklogBytes))
	assert.Equal(t, float64(1), gaugeValue(t, mon.Metrics().Healthy))

	// 2. Warning lag & backlog.
	st = mon.Evaluate(ctx, SyncHealthSample{
		ReplayLagSeconds: 45,
		WALBacklogBytes:  1 << 30,
		LastReplayedLSN:  "0/2000000",
		PostgresUp:       true,
		Timestamp:        now.Add(10 * time.Second),
	})
	assert.True(t, st.Healthy)
	assert.Equal(t, SyncSeverityWarning, st.Severity)
	assert.Len(t, st.ActiveAlerts, 2)

	// 3. Critical lag & restart recorded.
	mon.RecordRestart()
	st = mon.Evaluate(ctx, SyncHealthSample{
		ReplayLagSeconds: 200,
		WALBacklogBytes:  3 << 30,
		LastReplayedLSN:  "0/3000000",
		PostgresUp:       true,
		Timestamp:        now.Add(20 * time.Second),
	})
	assert.False(t, st.Healthy)
	assert.Equal(t, SyncSeverityCritical, st.Severity)
	assert.Equal(t, uint64(1), st.Restarts)
	assert.Equal(t, float64(0), gaugeValue(t, mon.Metrics().Healthy))
	assert.Equal(t, float64(1), counterValue(t, mon.Metrics().RestartsTotal))

	// Verify exact metric names exist in Prometheus gather output.
	families, err := reg.Gather()
	require.NoError(t, err)

	names := make(map[string]bool, len(families))
	for _, mf := range families {
		names[mf.GetName()] = true
	}

	assert.True(t, names["dblab_sync_replay_lag_seconds"])
	assert.True(t, names["dblab_sync_wal_backlog_bytes"])
	assert.True(t, names["dblab_sync_restarts_total"])
	assert.True(t, names["dblab_sync_healthy"])

	mu.Lock()
	assert.GreaterOrEqual(t, len(received), 4)
	mu.Unlock()
}

func TestSyncLagMonitorStallDetection(t *testing.T) {
	cfg := DefaultSyncLagAlertConfig()
	cfg.StallIntervals = 3

	mon := NewSyncLagMonitor(cfg)
	ctx := context.Background()
	ts := time.Date(2026, 11, 26, 6, 0, 0, 0, time.UTC)

	// Idle database (no lag, no backlog, unchanged LSN) must not trigger a stall.
	for i := 0; i < 5; i++ {
		st := mon.Evaluate(ctx, SyncHealthSample{
			ReplayLagSeconds: 0,
			WALBacklogBytes:  0,
			LastReplayedLSN:  "0/5000000",
			PostgresUp:       true,
			Timestamp:        ts.Add(time.Duration(i) * 10 * time.Second),
		})
		assert.False(t, st.Stalled)
		assert.True(t, st.Healthy)
	}

	// Now lag > 0 while LSN stops advancing: stall fires on the 3rd unchanged interval.
	for i := 1; i <= 3; i++ {
		st := mon.Evaluate(ctx, SyncHealthSample{
			ReplayLagSeconds: 15,
			WALBacklogBytes:  64 << 20,
			LastReplayedLSN:  "0/5000000",
			PostgresUp:       true,
			Timestamp:        ts.Add(time.Duration(5+i) * 10 * time.Second),
		})
		if i < 3 {
			assert.False(t, st.Stalled, "interval %d should not stall yet", i)
		} else {
			assert.True(t, st.Stalled)
			assert.False(t, st.Healthy)
			assert.Equal(t, SyncSeverityCritical, st.Severity)
			require.NotEmpty(t, st.ActiveAlerts)
			assert.Equal(t, "stall", st.ActiveAlerts[len(st.ActiveAlerts)-1].Kind)
		}
	}

	// Advancing LSN clears the stall immediately.
	st := mon.Evaluate(ctx, SyncHealthSample{
		ReplayLagSeconds: 5,
		WALBacklogBytes:  0,
		LastReplayedLSN:  "0/6000000",
		PostgresUp:       true,
		Timestamp:        ts.Add(90 * time.Second),
	})
	assert.False(t, st.Stalled)
	assert.Equal(t, 0, st.StallCount)
	assert.True(t, st.Healthy)
}

func TestSyncLagMonitorWebhookDelivery(t *testing.T) {
	var (
		mu      sync.Mutex
		gotBody SyncAlert
		hits    int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()

		var payload SyncAlert
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		mu.Lock()
		gotBody = payload
		hits++
		mu.Unlock()

		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := DefaultSyncLagAlertConfig()
	cfg.WebhookURL = srv.URL
	cfg.HTTPClient = srv.Client()

	mon := NewSyncLagMonitor(cfg)
	st := mon.Evaluate(context.Background(), SyncHealthSample{
		ReplayLagSeconds: 600,
		WALBacklogBytes:  0,
		LastReplayedLSN:  "0/A000000",
		PostgresUp:       true,
	})
	assert.False(t, st.Healthy)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, hits)
	assert.Equal(t, "lag", gotBody.Kind)
	assert.Equal(t, SyncSeverityCritical, gotBody.Severity)
}

func TestSyncTuningRecommendations(t *testing.T) {
	const gib = uint64(1 << 30)

	t.Run("high-RAM host PG19 enables io_method=worker and scales shared_buffers", func(t *testing.T) {
		rec := RecommendSyncTuning(256*gib, 19)
		assert.Equal(t, "48GB", rec.SharedBuffers)
		assert.Equal(t, 1000, rec.BgwriterLRUMaxpages)
		assert.Equal(t, "64GB", rec.MaxWALSize)
		assert.Equal(t, "30min", rec.CheckpointTimeout)
		assert.Equal(t, "worker", rec.IOMethod)
		assert.Equal(t, 8, rec.IOWorkers)
		assert.Equal(t, "8K", rec.ZFS.DataRecordsize)
		assert.Equal(t, "worker", rec.PostgresParams["io_method"])
		assert.Equal(t, "48GB", rec.PostgresParams["shared_buffers"])
	})

	t.Run("PG17 omits io_method", func(t *testing.T) {
		rec := RecommendSyncTuning(64*gib, 17)
		assert.Equal(t, "16GB", rec.SharedBuffers)
		assert.Equal(t, 600, rec.BgwriterLRUMaxpages)
		assert.Equal(t, "32GB", rec.MaxWALSize)
		assert.Empty(t, rec.IOMethod)
		_, hasIOMethod := rec.PostgresParams["io_method"]
		assert.False(t, hasIOMethod)
	})

	t.Run("small host stays conservative", func(t *testing.T) {
		rec := RecommendSyncTuning(4*gib, 18)
		assert.Equal(t, "1GB", rec.SharedBuffers)
		assert.Equal(t, 200, rec.BgwriterLRUMaxpages)
		assert.Equal(t, "worker", rec.IOMethod)
		assert.Equal(t, "8K", rec.ZFS.DataRecordsize)
	})
}
