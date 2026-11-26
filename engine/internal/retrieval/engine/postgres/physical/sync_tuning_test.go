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

func TestSyncLagAlertConfigFromEnv(t *testing.T) {
	t.Setenv("DBLAB_SYNC_WEBHOOK_URL", "https://alerts.example.com/hook")
	t.Setenv("DBLAB_SYNC_WARN_LAG_SECONDS", "15")
	t.Setenv("DBLAB_SYNC_CRITICAL_LAG_SECONDS", "90")
	t.Setenv("DBLAB_SYNC_WARN_BACKLOG_BYTES", "1048576")
	t.Setenv("DBLAB_SYNC_CRITICAL_BACKLOG_BYTES", "2097152")
	t.Setenv("DBLAB_SYNC_STALL_INTERVALS", "4")

	cfg := SyncLagAlertConfigFromEnv(SyncLagAlertConfig{})
	assert.Equal(t, "https://alerts.example.com/hook", cfg.WebhookURL)
	assert.Equal(t, 15.0, cfg.WarnLagSeconds)
	assert.Equal(t, 90.0, cfg.CriticalLagSeconds)
	assert.Equal(t, int64(1048576), cfg.WarnBacklogBytes)
	assert.Equal(t, int64(2097152), cfg.CriticalBacklogBytes)
	assert.Equal(t, 4, cfg.StallIntervals)

	t.Run("critical below warn clamps to warn and ignores invalid env", func(t *testing.T) {
		t.Setenv("DBLAB_SYNC_WARN_LAG_SECONDS", "invalid")
		t.Setenv("DBLAB_SYNC_CRITICAL_LAG_SECONDS", "-5")
		t.Setenv("DBLAB_SYNC_WARN_BACKLOG_BYTES", "0")
		t.Setenv("DBLAB_SYNC_CRITICAL_BACKLOG_BYTES", "abc")
		t.Setenv("DBLAB_SYNC_STALL_INTERVALS", "0")

		clamped := SyncLagAlertConfigFromEnv(SyncLagAlertConfig{
			WarnLagSeconds:       200,
			CriticalLagSeconds:   50,
			WarnBacklogBytes:     5000,
			CriticalBacklogBytes: 1000,
		})
		assert.Equal(t, 200.0, clamped.CriticalLagSeconds)
		assert.Equal(t, int64(5000), clamped.CriticalBacklogBytes)
		assert.Equal(t, defaultStallIntervals, clamped.StallIntervals)
	})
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
	assert.Equal(t, 30.0, mon.Config().WarnLagSeconds)

	reg := prometheus.NewRegistry()
	require.NoError(t, mon.Metrics().Register(reg))

	ctx := context.Background()
	now := time.Date(2026, 11, 26, 6, 0, 0, 0, time.UTC)

	st := mon.Evaluate(ctx, SyncHealthSample{
		ReplayLagSeconds: -5,
		WALBacklogBytes:  -10,
		LastReplayedLSN:  "0/1000000",
		PostgresUp:       true,
		Timestamp:        now,
	})
	assert.True(t, st.Healthy)
	assert.Equal(t, SyncSeverityOK, st.Severity)
	assert.Equal(t, 0.0, st.ReplayLagSeconds)
	assert.Equal(t, int64(0), st.WALBacklogBytes)
	assert.Empty(t, st.ActiveAlerts)
	assert.Equal(t, float64(1), gaugeValue(t, mon.Metrics().Healthy))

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

	mon.RecordRestart()
	st = mon.Evaluate(ctx, SyncHealthSample{
		ReplayLagSeconds: 200,
		WALBacklogBytes:  3 << 30,
		LastReplayedLSN:  "0/3000000",
		PostgresUp:       false,
		Timestamp:        now.Add(20 * time.Second),
	})
	assert.False(t, st.Healthy)
	assert.Equal(t, SyncSeverityCritical, st.Severity)
	assert.Equal(t, uint64(1), st.Restarts)
	assert.Equal(t, float64(0), gaugeValue(t, mon.Metrics().Healthy))
	assert.Equal(t, float64(1), counterValue(t, mon.Metrics().RestartsTotal))
	assert.Len(t, mon.Samples(), 3)
	assert.Equal(t, st, mon.Status())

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
	assert.GreaterOrEqual(t, len(received), 5)
	mu.Unlock()
}

func TestSyncLagMonitorSampleRingBuffer(t *testing.T) {
	mon := NewSyncLagMonitor(DefaultSyncLagAlertConfig())
	ctx := context.Background()

	for i := 0; i < maxRecordedSamples+10; i++ {
		mon.Evaluate(ctx, SyncHealthSample{
			ReplayLagSeconds: float64(i),
			PostgresUp:       true,
		})
	}

	samples := mon.Samples()
	require.Len(t, samples, maxRecordedSamples)
	assert.Equal(t, float64(10), samples[0].ReplayLagSeconds)
	assert.Equal(t, float64(maxRecordedSamples+9), samples[len(samples)-1].ReplayLagSeconds)
}

func TestSyncLagMonitorStallDetection(t *testing.T) {
	cfg := DefaultSyncLagAlertConfig()
	cfg.StallIntervals = 3

	mon := NewSyncLagMonitor(cfg)
	ctx := context.Background()
	ts := time.Date(2026, 11, 26, 6, 0, 0, 0, time.UTC)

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
	assert.Equal(t, 1, hits)
	assert.Equal(t, "lag", gotBody.Kind)
	assert.Equal(t, SyncSeverityCritical, gotBody.Severity)
	mu.Unlock()

	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errSrv.Close()

	errCfg := DefaultSyncLagAlertConfig()
	errCfg.WebhookURL = errSrv.URL
	errCfg.HTTPClient = errSrv.Client()
	errMon := NewSyncLagMonitor(errCfg)
	stErr := errMon.Evaluate(context.Background(), SyncHealthSample{ReplayLagSeconds: 600, PostgresUp: true})
	assert.False(t, stErr.Healthy)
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

		huge := RecommendSyncTuning(512*gib, 18)
		assert.Equal(t, "64GB", huge.SharedBuffers)
		assert.Equal(t, "worker", huge.IOMethod)
	})

	t.Run("PG14 through PG17 and undetected PG0 omit io_method", func(t *testing.T) {
		for _, major := range []int{0, 14, 15, 16, 17} {
			rec := RecommendSyncTuning(64*gib, major)
			assert.Equal(t, "16GB", rec.SharedBuffers)
			assert.Equal(t, 600, rec.BgwriterLRUMaxpages)
			assert.Equal(t, "32GB", rec.MaxWALSize)
			assert.Empty(t, rec.IOMethod, "pg %d must not set io_method", major)
			assert.Zero(t, rec.IOWorkers, "pg %d must not set io_workers", major)
			_, hasIOMethod := rec.PostgresParams["io_method"]
			assert.False(t, hasIOMethod, "pg %d must omit io_method from params", major)
		}
	})

	t.Run("RAM tiers scale cleanly", func(t *testing.T) {
		tiny := RecommendSyncTuning(0, 18)
		assert.Equal(t, uint64(4), tiny.HostRAMGiB)
		assert.Equal(t, "1GB", tiny.SharedBuffers)
		assert.Equal(t, "worker", tiny.IOMethod)

		med := RecommendSyncTuning(16*gib, 17)
		assert.Equal(t, "4GB", med.SharedBuffers)
		assert.Empty(t, med.IOMethod)

		xl := RecommendSyncTuning(192*gib, 18)
		assert.Equal(t, "32GB", xl.SharedBuffers)
		assert.Equal(t, 8, xl.IOWorkers)
	})
}
