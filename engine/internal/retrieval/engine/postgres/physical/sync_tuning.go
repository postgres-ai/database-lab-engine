/*
2026 © Postgres.ai
*/

package physical

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
)

const (
	defaultWarnLagSeconds     = 60.0
	defaultCriticalLagSeconds = 300.0
	defaultWarnBacklogBytes   = 1 << 30  // 1 GiB
	defaultCriticalBacklog    = 10 << 30 // 10 GiB
	defaultStallIntervals     = 6
	defaultWebhookTimeout     = 5 * time.Second

	syncGiB = uint64(1 << 30)
)

// SyncAlertSeverity categorizes the severity of a sync health alert.
type SyncAlertSeverity string

const (
	SyncSeverityOK       SyncAlertSeverity = "ok"
	SyncSeverityWarning  SyncAlertSeverity = "warning"
	SyncSeverityCritical SyncAlertSeverity = "critical"
)

// SyncLagAlertConfig configures thresholds, stall detection, and alert targets
// for physical WAL replay monitoring.
type SyncLagAlertConfig struct {
	WarnLagSeconds       float64         `json:"warn_lag_seconds" yaml:"warnLagSeconds"`
	CriticalLagSeconds   float64         `json:"critical_lag_seconds" yaml:"criticalLagSeconds"`
	WarnBacklogBytes     int64           `json:"warn_backlog_bytes" yaml:"warnBacklogBytes"`
	CriticalBacklogBytes int64           `json:"critical_backlog_bytes" yaml:"criticalBacklogBytes"`
	StallIntervals       int             `json:"stall_intervals" yaml:"stallIntervals"`
	WebhookURL           string          `json:"webhook_url,omitempty" yaml:"webhookUrl"`
	OnAlert              func(SyncAlert) `json:"-" yaml:"-"`
	HTTPClient           *http.Client    `json:"-" yaml:"-"`
}

// DefaultSyncLagAlertConfig returns production-ready defaults for WAL replay monitoring.
func DefaultSyncLagAlertConfig() SyncLagAlertConfig {
	return SyncLagAlertConfig{
		WarnLagSeconds:       defaultWarnLagSeconds,
		CriticalLagSeconds:   defaultCriticalLagSeconds,
		WarnBacklogBytes:     defaultWarnBacklogBytes,
		CriticalBacklogBytes: defaultCriticalBacklog,
		StallIntervals:       defaultStallIntervals,
	}
}

func (c SyncLagAlertConfig) withDefaults() SyncLagAlertConfig {
	if c.WarnLagSeconds <= 0 {
		c.WarnLagSeconds = defaultWarnLagSeconds
	}

	if c.CriticalLagSeconds <= 0 {
		c.CriticalLagSeconds = defaultCriticalLagSeconds
	}

	if c.CriticalLagSeconds < c.WarnLagSeconds {
		c.CriticalLagSeconds = c.WarnLagSeconds
	}

	if c.WarnBacklogBytes <= 0 {
		c.WarnBacklogBytes = defaultWarnBacklogBytes
	}

	if c.CriticalBacklogBytes <= 0 {
		c.CriticalBacklogBytes = defaultCriticalBacklog
	}

	if c.CriticalBacklogBytes < c.WarnBacklogBytes {
		c.CriticalBacklogBytes = c.WarnBacklogBytes
	}

	if c.StallIntervals <= 0 {
		c.StallIntervals = defaultStallIntervals
	}

	if c.HTTPClient == nil {
		c.HTTPClient = &http.Client{Timeout: defaultWebhookTimeout}
	}

	return c
}

// SyncAlert represents an alert emitted when replay lag, WAL backlog, or a replay
// stall crosses configured thresholds.
type SyncAlert struct {
	Severity        SyncAlertSeverity `json:"severity"`
	Kind            string            `json:"kind"` // "lag", "backlog", "stall", "down"
	Message         string            `json:"message"`
	LagSeconds      float64           `json:"lag_seconds"`
	BacklogBytes    int64             `json:"backlog_bytes"`
	LastReplayedLSN string            `json:"last_replayed_lsn,omitempty"`
	StallIntervals  int               `json:"stall_intervals,omitempty"`
	Timestamp       time.Time         `json:"timestamp"`
}

// SyncHealthSample is a single point-in-time observation of the physical sync instance.
type SyncHealthSample struct {
	ReplayLagSeconds float64   `json:"replay_lag_seconds"`
	WALBacklogBytes  int64     `json:"wal_backlog_bytes"`
	LastReplayedLSN  string    `json:"last_replayed_lsn"`
	PostgresUp       bool      `json:"postgres_up"`
	Timestamp        time.Time `json:"timestamp"`
}

// SyncHealthStatus is the evaluated state of the physical sync instance.
type SyncHealthStatus struct {
	Healthy          bool              `json:"healthy"`
	Severity         SyncAlertSeverity `json:"severity"`
	ReplayLagSeconds float64           `json:"replay_lag_seconds"`
	WALBacklogBytes  int64             `json:"wal_backlog_bytes"`
	LastReplayedLSN  string            `json:"last_replayed_lsn,omitempty"`
	Stalled          bool              `json:"stalled"`
	StallCount       int               `json:"stall_count"`
	Restarts         uint64            `json:"restarts"`
	ActiveAlerts     []SyncAlert       `json:"active_alerts"`
	LastCheckedAt    time.Time         `json:"last_checked_at"`
}

// SyncMetrics holds the Prometheus metrics for physical WAL replay reliability.
type SyncMetrics struct {
	ReplayLagSeconds prometheus.Gauge
	WALBacklogBytes  prometheus.Gauge
	RestartsTotal    prometheus.Counter
	Healthy          prometheus.Gauge
}

// NewSyncMetrics constructs the physical sync reliability Prometheus collectors.
func NewSyncMetrics() *SyncMetrics {
	return &SyncMetrics{
		ReplayLagSeconds: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dblab_sync_replay_lag_seconds",
			Help: "Current WAL replay lag of the physical sync instance in seconds.",
		}),
		WALBacklogBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dblab_sync_wal_backlog_bytes",
			Help: "Estimated un-replayed WAL backlog of the physical sync instance in bytes.",
		}),
		RestartsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dblab_sync_restarts_total",
			Help: "Total number of automatic restarts triggered for the physical sync instance.",
		}),
		Healthy: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dblab_sync_healthy",
			Help: "Health indicator of the physical sync instance (1 = healthy, 0 = unhealthy).",
		}),
	}
}

// Register registers all sync reliability metrics with reg.
func (m *SyncMetrics) Register(reg prometheus.Registerer) error {
	collectors := []prometheus.Collector{
		m.ReplayLagSeconds,
		m.WALBacklogBytes,
		m.RestartsTotal,
		m.Healthy,
	}

	for _, c := range collectors {
		if err := reg.Register(c); err != nil {
			return err
		}
	}

	return nil
}

// SyncLagMonitor tracks WAL replay lag, backlog, and stall detection across
// periodic samples, updates Prometheus metrics, and dispatches alerts.
type SyncLagMonitor struct {
	mu      sync.Mutex
	cfg     SyncLagAlertConfig
	metrics *SyncMetrics

	lastLSN    string
	stallCount int
	restarts   uint64
	lastStatus SyncHealthStatus
}

// NewSyncLagMonitor creates a new SyncLagMonitor with the supplied config.
func NewSyncLagMonitor(cfg SyncLagAlertConfig) *SyncLagMonitor {
	return &SyncLagMonitor{
		cfg:     cfg.withDefaults(),
		metrics: NewSyncMetrics(),
		lastStatus: SyncHealthStatus{
			Healthy:      true,
			Severity:     SyncSeverityOK,
			ActiveAlerts: []SyncAlert{},
		},
	}
}

// Metrics returns the Prometheus metrics owned by this monitor.
func (m *SyncLagMonitor) Metrics() *SyncMetrics {
	return m.metrics
}

// RecordRestart increments the sync restart counter and metric.
func (m *SyncLagMonitor) RecordRestart() {
	m.mu.Lock()
	m.restarts++
	m.lastStatus.Restarts = m.restarts
	m.mu.Unlock()

	m.metrics.RestartsTotal.Inc()
}

// Status returns a snapshot of the most recently evaluated sync health status.
func (m *SyncLagMonitor) Status() SyncHealthStatus {
	m.mu.Lock()
	defer m.mu.Unlock()

	cp := m.lastStatus
	cp.ActiveAlerts = append([]SyncAlert(nil), m.lastStatus.ActiveAlerts...)

	return cp
}

// Evaluate processes a new sync observation, updates Prometheus gauges, detects
// stalls (unchanged replay LSN across N intervals while backlog or lag is present),
// and fires callbacks/webhooks for any active alerts.
func (m *SyncLagMonitor) Evaluate(ctx context.Context, sample SyncHealthSample) SyncHealthStatus {
	now := sample.Timestamp
	if now.IsZero() {
		now = time.Now().UTC()
	}

	if sample.ReplayLagSeconds < 0 {
		sample.ReplayLagSeconds = 0
	}

	if sample.WALBacklogBytes < 0 {
		sample.WALBacklogBytes = 0
	}

	m.mu.Lock()

	// Update stall tracking.
	hasPendingWork := sample.WALBacklogBytes > 0 || sample.ReplayLagSeconds > 0
	if sample.LastReplayedLSN != "" && sample.LastReplayedLSN == m.lastLSN && hasPendingWork {
		m.stallCount++
	} else {
		m.stallCount = 0
		if sample.LastReplayedLSN != "" {
			m.lastLSN = sample.LastReplayedLSN
		}
	}

	alerts := make([]SyncAlert, 0, 4)
	severity := SyncSeverityOK
	stalled := false

	promoteSeverity := func(s SyncAlertSeverity) {
		if s == SyncSeverityCritical || (s == SyncSeverityWarning && severity == SyncSeverityOK) {
			severity = s
		}
	}

	if !sample.PostgresUp {
		promoteSeverity(SyncSeverityCritical)
		alerts = append(alerts, SyncAlert{
			Severity:        SyncSeverityCritical,
			Kind:            "down",
			Message:         "Sync PostgreSQL instance is not accepting connections or exited.",
			LagSeconds:      sample.ReplayLagSeconds,
			BacklogBytes:    sample.WALBacklogBytes,
			LastReplayedLSN: sample.LastReplayedLSN,
			Timestamp:       now,
		})
	}

	if sample.ReplayLagSeconds >= m.cfg.CriticalLagSeconds {
		promoteSeverity(SyncSeverityCritical)
		alerts = append(alerts, SyncAlert{
			Severity:        SyncSeverityCritical,
			Kind:            "lag",
			Message:         fmt.Sprintf("WAL replay lag %.1fs exceeded critical threshold %.1fs.", sample.ReplayLagSeconds, m.cfg.CriticalLagSeconds),
			LagSeconds:      sample.ReplayLagSeconds,
			BacklogBytes:    sample.WALBacklogBytes,
			LastReplayedLSN: sample.LastReplayedLSN,
			Timestamp:       now,
		})
	} else if sample.ReplayLagSeconds >= m.cfg.WarnLagSeconds {
		promoteSeverity(SyncSeverityWarning)
		alerts = append(alerts, SyncAlert{
			Severity:        SyncSeverityWarning,
			Kind:            "lag",
			Message:         fmt.Sprintf("WAL replay lag %.1fs exceeded warning threshold %.1fs.", sample.ReplayLagSeconds, m.cfg.WarnLagSeconds),
			LagSeconds:      sample.ReplayLagSeconds,
			BacklogBytes:    sample.WALBacklogBytes,
			LastReplayedLSN: sample.LastReplayedLSN,
			Timestamp:       now,
		})
	}

	if sample.WALBacklogBytes >= m.cfg.CriticalBacklogBytes {
		promoteSeverity(SyncSeverityCritical)
		alerts = append(alerts, SyncAlert{
			Severity:        SyncSeverityCritical,
			Kind:            "backlog",
			Message:         fmt.Sprintf("WAL backlog %d bytes exceeded critical threshold %d bytes.", sample.WALBacklogBytes, m.cfg.CriticalBacklogBytes),
			LagSeconds:      sample.ReplayLagSeconds,
			BacklogBytes:    sample.WALBacklogBytes,
			LastReplayedLSN: sample.LastReplayedLSN,
			Timestamp:       now,
		})
	} else if sample.WALBacklogBytes >= m.cfg.WarnBacklogBytes {
		promoteSeverity(SyncSeverityWarning)
		alerts = append(alerts, SyncAlert{
			Severity:        SyncSeverityWarning,
			Kind:            "backlog",
			Message:         fmt.Sprintf("WAL backlog %d bytes exceeded warning threshold %d bytes.", sample.WALBacklogBytes, m.cfg.WarnBacklogBytes),
			LagSeconds:      sample.ReplayLagSeconds,
			BacklogBytes:    sample.WALBacklogBytes,
			LastReplayedLSN: sample.LastReplayedLSN,
			Timestamp:       now,
		})
	}

	if m.stallCount >= m.cfg.StallIntervals {
		stalled = true
		promoteSeverity(SyncSeverityCritical)
		alerts = append(alerts, SyncAlert{
			Severity:        SyncSeverityCritical,
			Kind:            "stall",
			Message:         fmt.Sprintf("WAL replay LSN %s has not advanced for %d consecutive intervals.", sample.LastReplayedLSN, m.stallCount),
			LagSeconds:      sample.ReplayLagSeconds,
			BacklogBytes:    sample.WALBacklogBytes,
			LastReplayedLSN: sample.LastReplayedLSN,
			StallIntervals:  m.stallCount,
			Timestamp:       now,
		})
	}

	healthy := sample.PostgresUp && severity != SyncSeverityCritical && !stalled

	status := SyncHealthStatus{
		Healthy:          healthy,
		Severity:         severity,
		ReplayLagSeconds: sample.ReplayLagSeconds,
		WALBacklogBytes:  sample.WALBacklogBytes,
		LastReplayedLSN:  sample.LastReplayedLSN,
		Stalled:          stalled,
		StallCount:       m.stallCount,
		Restarts:         m.restarts,
		ActiveAlerts:     alerts,
		LastCheckedAt:    now,
	}

	m.lastStatus = status

	onAlert := m.cfg.OnAlert
	webhookURL := m.cfg.WebhookURL
	httpClient := m.cfg.HTTPClient

	m.mu.Unlock()

	// Update Prometheus metrics outside lock.
	m.metrics.ReplayLagSeconds.Set(sample.ReplayLagSeconds)
	m.metrics.WALBacklogBytes.Set(float64(sample.WALBacklogBytes))

	if healthy {
		m.metrics.Healthy.Set(1)
	} else {
		m.metrics.Healthy.Set(0)
	}

	// Dispatch alert callbacks and optional webhook.
	for _, alert := range alerts {
		if onAlert != nil {
			onAlert(alert)
		}

		if webhookURL != "" {
			if err := postSyncAlertWebhook(ctx, httpClient, webhookURL, alert); err != nil {
				log.Warn(fmt.Sprintf("sync alert webhook delivery failed: %v", err))
			}
		}
	}

	return status
}

func postSyncAlertWebhook(ctx context.Context, client *http.Client, url string, alert SyncAlert) error {
	body, err := json.Marshal(alert)
	if err != nil {
		return err
	}

	reqCtx, cancel := context.WithTimeout(ctx, defaultWebhookTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}

	return nil
}

// ZFSGuidance captures ZFS dataset tuning for high-write PostgreSQL WAL replay.
type ZFSGuidance struct {
	DataRecordsize string `json:"data_recordsize"`
	WALRecordsize  string `json:"wal_recordsize"`
	Logbias        string `json:"logbias"`
	Compression    string `json:"compression"`
	Notes          string `json:"notes"`
}

// SyncTuningRecommendation holds high-write WAL replay PostgreSQL and ZFS tuning
// recommendations derived from host RAM and PostgreSQL major version (#799).
type SyncTuningRecommendation struct {
	HostRAMGiB                 uint64            `json:"host_ram_gib"`
	PGMajor                    int               `json:"pg_major"`
	SharedBuffers              string            `json:"shared_buffers"`
	BgwriterLRUMaxpages        int               `json:"bgwriter_lru_maxpages"`
	BgwriterDelay              string            `json:"bgwriter_delay"`
	MaxWALSize                 string            `json:"max_wal_size"`
	MinWALSize                 string            `json:"min_wal_size"`
	CheckpointTimeout          string            `json:"checkpoint_timeout"`
	CheckpointCompletionTarget string            `json:"checkpoint_completion_target"`
	IOMethod                   string            `json:"io_method,omitempty"`
	IOWorkers                  int               `json:"io_workers,omitempty"`
	ZFS                        ZFSGuidance       `json:"zfs"`
	PostgresParams             map[string]string `json:"postgres_params"`
	Notes                      []string          `json:"notes"`
}

// RecommendSyncTuning computes high-write WAL replay tuning parameters for a
// physical sync instance based on host RAM (in bytes) and PostgreSQL major version.
//
// Scaling shared_buffers and bgwriter_lru_maxpages on high-RAM hosts avoids the
// replay bottleneck documented in #799, where a tiny buffer pool caused constant
// buffer eviction and checkpoint I/O storms under sustained production WAL rates.
func RecommendSyncTuning(hostRAMBytes uint64, pgMajor int) SyncTuningRecommendation {
	ramGiB := hostRAMBytes / syncGiB
	if ramGiB == 0 {
		ramGiB = 4 // conservative floor when host memory could not be probed
	}

	var (
		sharedBuffersGB   uint64
		bgwriterMaxPages  int
		bgwriterDelay     string
		maxWALSize        string
		minWALSize        string
		checkpointTimeout string
		ioWorkers         int
	)

	switch {
	case ramGiB < 8:
		sharedBuffersGB = 1
		bgwriterMaxPages = 200
		bgwriterDelay = "100ms"
		maxWALSize = "8GB"
		minWALSize = "1GB"
		checkpointTimeout = "15min"
		ioWorkers = 2
	case ramGiB < 32:
		sharedBuffersGB = ramGiB / 4
		if sharedBuffersGB < 2 {
			sharedBuffersGB = 2
		}

		bgwriterMaxPages = 400
		bgwriterDelay = "100ms"
		maxWALSize = "16GB"
		minWALSize = "2GB"
		checkpointTimeout = "15min"
		ioWorkers = 4
	case ramGiB < 128:
		sharedBuffersGB = ramGiB / 4
		bgwriterMaxPages = 600
		bgwriterDelay = "50ms"
		maxWALSize = "32GB"
		minWALSize = "4GB"
		checkpointTimeout = "30min"
		ioWorkers = 6
	case ramGiB < 256:
		sharedBuffersGB = 32
		bgwriterMaxPages = 800
		bgwriterDelay = "50ms"
		maxWALSize = "48GB"
		minWALSize = "8GB"
		checkpointTimeout = "30min"
		ioWorkers = 8
	default:
		// High-RAM hosts (>= 256 GiB): scale up to 48–64 GiB shared_buffers (#799)
		// while leaving ample memory for ZFS ARC and concurrent thin clones.
		sharedBuffersGB = 48
		if ramGiB >= 512 {
			sharedBuffersGB = 64
		}

		bgwriterMaxPages = 1000
		bgwriterDelay = "50ms"
		maxWALSize = "64GB"
		minWALSize = "8GB"
		checkpointTimeout = "30min"
		ioWorkers = 8
	}

	sharedBuffers := fmt.Sprintf("%dGB", sharedBuffersGB)

	params := map[string]string{
		"shared_buffers":               sharedBuffers,
		"bgwriter_lru_maxpages":        strconv.Itoa(bgwriterMaxPages),
		"bgwriter_delay":               bgwriterDelay,
		"max_wal_size":                 maxWALSize,
		"min_wal_size":                 minWALSize,
		"checkpoint_timeout":           checkpointTimeout,
		"checkpoint_completion_target": "0.9",
	}

	notes := []string{
		fmt.Sprintf("Sized shared_buffers=%s for %d GiB host RAM to keep hot replay pages resident and leave headroom for ZFS ARC and clones.", sharedBuffers, ramGiB),
		"Match ZFS dataset recordsize=8K to PostgreSQL 8 KiB pages to prevent read-modify-write amplification during random WAL replay.",
	}

	ioMethod := ""
	if pgMajor >= 18 {
		ioMethod = "worker"
		params["io_method"] = ioMethod
		params["io_workers"] = strconv.Itoa(ioWorkers)
		notes = append(notes, fmt.Sprintf("Enabled PostgreSQL %d asynchronous I/O (io_method=worker, io_workers=%d) for faster WAL replay prefetch.", pgMajor, ioWorkers))
	} else {
		ioWorkers = 0
	}

	return SyncTuningRecommendation{
		HostRAMGiB:                 ramGiB,
		PGMajor:                    pgMajor,
		SharedBuffers:              sharedBuffers,
		BgwriterLRUMaxpages:        bgwriterMaxPages,
		BgwriterDelay:              bgwriterDelay,
		MaxWALSize:                 maxWALSize,
		MinWALSize:                 minWALSize,
		CheckpointTimeout:          checkpointTimeout,
		CheckpointCompletionTarget: "0.9",
		IOMethod:                   ioMethod,
		IOWorkers:                  ioWorkers,
		ZFS: ZFSGuidance{
			DataRecordsize: "8K",
			WALRecordsize:  "128K",
			Logbias:        "throughput",
			Compression:    "lz4",
			Notes:          "Set recordsize=8K on the PGDATA dataset (matches 8 KiB Postgres pages), recordsize=128K on pg_wal if separated, compression=lz4, and atime=off.",
		},
		PostgresParams: params,
		Notes:          notes,
	}
}
