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
	"os"
	"strconv"
	"strings"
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
	maxRecordedSamples        = 60

	syncGiB            = uint64(1 << 30)
	minHostRAMGiBFloor = 4
	smallHostMaxGiB    = 8
	mediumHostMaxGiB   = 32
	largeHostMaxGiB    = 128
	xlargeHostMaxGiB   = 256
	hugeHostMinGiB     = 512

	smallSharedBuffersGB   = 1
	mediumMinBuffersGB     = 2
	xlargeSharedBuffersGB  = 32
	highRAMSharedBuffersGB = 48
	hugeRAMSharedBuffersGB = 64
	sharedBuffersDivisor   = 4

	bgwriterPagesSmall  = 200
	bgwriterPagesMedium = 400
	bgwriterPagesLarge  = 600
	bgwriterPagesXLarge = 800
	bgwriterPagesHigh   = 1000

	ioWorkersSmall  = 2
	ioWorkersMedium = 4
	ioWorkersLarge  = 6
	ioWorkersHigh   = 8

	pgAsyncIOMinMajor = 18
	maxAlertsCap      = 4
	httpOKMin         = 200
	httpOKMax         = 300
)

// SyncAlertSeverity categorizes the severity of a sync health alert.
type SyncAlertSeverity string

const (
	// SyncSeverityOK indicates healthy WAL replay within all thresholds.
	SyncSeverityOK SyncAlertSeverity = "ok"

	// SyncSeverityWarning indicates lag or backlog crossed a warning threshold.
	SyncSeverityWarning SyncAlertSeverity = "warning"

	// SyncSeverityCritical indicates Postgres is down, stalled, or past a critical threshold.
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

// SyncLagAlertConfigFromEnv overlays DBLAB_SYNC_* environment variables onto base
// and applies defaults for any unset values.
func SyncLagAlertConfigFromEnv(base SyncLagAlertConfig) SyncLagAlertConfig {
	cfg := base

	if v := strings.TrimSpace(os.Getenv("DBLAB_SYNC_WEBHOOK_URL")); v != "" {
		cfg.WebhookURL = v
	}

	if v, ok := parsePositiveFloatEnv("DBLAB_SYNC_WARN_LAG_SECONDS"); ok {
		cfg.WarnLagSeconds = v
	}

	if v, ok := parsePositiveFloatEnv("DBLAB_SYNC_CRITICAL_LAG_SECONDS"); ok {
		cfg.CriticalLagSeconds = v
	}

	if v, ok := parsePositiveInt64Env("DBLAB_SYNC_WARN_BACKLOG_BYTES"); ok {
		cfg.WarnBacklogBytes = v
	}

	if v, ok := parsePositiveInt64Env("DBLAB_SYNC_CRITICAL_BACKLOG_BYTES"); ok {
		cfg.CriticalBacklogBytes = v
	}

	if v, ok := parsePositiveInt64Env("DBLAB_SYNC_STALL_INTERVALS"); ok {
		cfg.StallIntervals = int(v)
	}

	return cfg.withDefaults()
}

func parsePositiveFloatEnv(key string) (float64, bool) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, false
	}

	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v <= 0 {
		return 0, false
	}

	return v, true
}

func parsePositiveInt64Env(key string) (int64, bool) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, false
	}

	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0, false
	}

	return v, true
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
// periodic samples, updates Prometheus metrics, retains recent lag samples,
// and dispatches alerts.
type SyncLagMonitor struct {
	mu      sync.Mutex
	cfg     SyncLagAlertConfig
	metrics *SyncMetrics

	lastLSN    string
	stallCount int
	restarts   uint64
	lastStatus SyncHealthStatus
	samples    []SyncHealthSample
}

// NewSyncLagMonitor creates a new SyncLagMonitor with the supplied config.
func NewSyncLagMonitor(cfg SyncLagAlertConfig) *SyncLagMonitor {
	metrics := NewSyncMetrics()
	metrics.Healthy.Set(1)

	return &SyncLagMonitor{
		cfg:     cfg.withDefaults(),
		metrics: metrics,
		lastStatus: SyncHealthStatus{
			Healthy:      true,
			Severity:     SyncSeverityOK,
			ActiveAlerts: []SyncAlert{},
		},
		samples: make([]SyncHealthSample, 0, maxRecordedSamples),
	}
}

// Config returns a copy of the active alert configuration.
func (m *SyncLagMonitor) Config() SyncLagAlertConfig {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.cfg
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

// Samples returns a copy of the recently recorded sync health samples in chronological order.
func (m *SyncLagMonitor) Samples() []SyncHealthSample {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]SyncHealthSample, len(m.samples))
	copy(out, m.samples)

	return out
}

// Evaluate processes a new sync observation, updates Prometheus gauges, detects
// stalls (unchanged replay LSN across N intervals while backlog or lag is present),
// stores the sample in the bounded history, and fires callbacks/webhooks for any active alerts.
func (m *SyncLagMonitor) Evaluate(ctx context.Context, sample SyncHealthSample) SyncHealthStatus {
	now := sample.Timestamp
	if now.IsZero() {
		now = time.Now().UTC()
		sample.Timestamp = now
	}

	if sample.ReplayLagSeconds < 0 {
		sample.ReplayLagSeconds = 0
	}

	if sample.WALBacklogBytes < 0 {
		sample.WALBacklogBytes = 0
	}

	m.mu.Lock()

	m.recordSampleLocked(sample)
	m.updateStallLocked(sample)

	alerts, severity, stalled := m.evaluateAlertsLocked(sample, now)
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

	// update prometheus metrics outside lock.
	m.metrics.ReplayLagSeconds.Set(sample.ReplayLagSeconds)
	m.metrics.WALBacklogBytes.Set(float64(sample.WALBacklogBytes))

	if healthy {
		m.metrics.Healthy.Set(1)
	} else {
		m.metrics.Healthy.Set(0)
	}

	// dispatch alert callbacks and optional webhook.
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

func (m *SyncLagMonitor) recordSampleLocked(sample SyncHealthSample) {
	if len(m.samples) >= maxRecordedSamples {
		copy(m.samples, m.samples[1:])
		m.samples[len(m.samples)-1] = sample

		return
	}

	m.samples = append(m.samples, sample)
}

func (m *SyncLagMonitor) updateStallLocked(sample SyncHealthSample) {
	hasPendingWork := sample.WALBacklogBytes > 0 || sample.ReplayLagSeconds > 0
	if sample.LastReplayedLSN != "" && sample.LastReplayedLSN == m.lastLSN && hasPendingWork {
		m.stallCount++

		return
	}

	m.stallCount = 0

	if sample.LastReplayedLSN != "" {
		m.lastLSN = sample.LastReplayedLSN
	}
}

func (m *SyncLagMonitor) evaluateAlertsLocked(sample SyncHealthSample, now time.Time) ([]SyncAlert, SyncAlertSeverity, bool) {
	alerts := make([]SyncAlert, 0, maxAlertsCap)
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

	switch {
	case sample.ReplayLagSeconds >= m.cfg.CriticalLagSeconds:
		promoteSeverity(SyncSeverityCritical)
		alerts = append(alerts, SyncAlert{
			Severity: SyncSeverityCritical,
			Kind:     "lag",
			Message: fmt.Sprintf(
				"WAL replay lag %.1fs exceeded critical threshold %.1fs.",
				sample.ReplayLagSeconds, m.cfg.CriticalLagSeconds,
			),
			LagSeconds:      sample.ReplayLagSeconds,
			BacklogBytes:    sample.WALBacklogBytes,
			LastReplayedLSN: sample.LastReplayedLSN,
			Timestamp:       now,
		})
	case sample.ReplayLagSeconds >= m.cfg.WarnLagSeconds:
		promoteSeverity(SyncSeverityWarning)
		alerts = append(alerts, SyncAlert{
			Severity: SyncSeverityWarning,
			Kind:     "lag",
			Message: fmt.Sprintf(
				"WAL replay lag %.1fs exceeded warning threshold %.1fs.",
				sample.ReplayLagSeconds, m.cfg.WarnLagSeconds,
			),
			LagSeconds:      sample.ReplayLagSeconds,
			BacklogBytes:    sample.WALBacklogBytes,
			LastReplayedLSN: sample.LastReplayedLSN,
			Timestamp:       now,
		})
	}

	switch {
	case sample.WALBacklogBytes >= m.cfg.CriticalBacklogBytes:
		promoteSeverity(SyncSeverityCritical)
		alerts = append(alerts, SyncAlert{
			Severity: SyncSeverityCritical,
			Kind:     "backlog",
			Message: fmt.Sprintf(
				"WAL backlog %d bytes exceeded critical threshold %d bytes.",
				sample.WALBacklogBytes, m.cfg.CriticalBacklogBytes,
			),
			LagSeconds:      sample.ReplayLagSeconds,
			BacklogBytes:    sample.WALBacklogBytes,
			LastReplayedLSN: sample.LastReplayedLSN,
			Timestamp:       now,
		})
	case sample.WALBacklogBytes >= m.cfg.WarnBacklogBytes:
		promoteSeverity(SyncSeverityWarning)
		alerts = append(alerts, SyncAlert{
			Severity: SyncSeverityWarning,
			Kind:     "backlog",
			Message: fmt.Sprintf(
				"WAL backlog %d bytes exceeded warning threshold %d bytes.",
				sample.WALBacklogBytes, m.cfg.WarnBacklogBytes,
			),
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

	return alerts, severity, stalled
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

	if resp.StatusCode < httpOKMin || resp.StatusCode >= httpOKMax {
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
// Asynchronous I/O parameters (io_method=worker, io_workers) are emitted only
// when pgMajor >= 18; older versions (PG 14-17) or an undetected pgMajor (0)
// omit them so PostgreSQL startup never fails on unknown GUCs.
func RecommendSyncTuning(hostRAMBytes uint64, pgMajor int) SyncTuningRecommendation {
	ramGiB := hostRAMBytes / syncGiB
	if ramGiB == 0 {
		ramGiB = minHostRAMGiBFloor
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
	case ramGiB < smallHostMaxGiB:
		sharedBuffersGB = smallSharedBuffersGB
		bgwriterMaxPages = bgwriterPagesSmall
		bgwriterDelay = "100ms"
		maxWALSize = "8GB"
		minWALSize = "1GB"
		checkpointTimeout = "15min"
		ioWorkers = ioWorkersSmall
	case ramGiB < mediumHostMaxGiB:
		sharedBuffersGB = ramGiB / sharedBuffersDivisor
		if sharedBuffersGB < mediumMinBuffersGB {
			sharedBuffersGB = mediumMinBuffersGB
		}

		bgwriterMaxPages = bgwriterPagesMedium
		bgwriterDelay = "100ms"
		maxWALSize = "16GB"
		minWALSize = "2GB"
		checkpointTimeout = "15min"
		ioWorkers = ioWorkersMedium
	case ramGiB < largeHostMaxGiB:
		sharedBuffersGB = ramGiB / sharedBuffersDivisor
		bgwriterMaxPages = bgwriterPagesLarge
		bgwriterDelay = "50ms"
		maxWALSize = "32GB"
		minWALSize = "4GB"
		checkpointTimeout = "30min"
		ioWorkers = ioWorkersLarge
	case ramGiB < xlargeHostMaxGiB:
		sharedBuffersGB = xlargeSharedBuffersGB
		bgwriterMaxPages = bgwriterPagesXLarge
		bgwriterDelay = "50ms"
		maxWALSize = "48GB"
		minWALSize = "8GB"
		checkpointTimeout = "30min"
		ioWorkers = ioWorkersHigh
	default:
		// high-ram hosts (>= 256 gib): scale up to 48-64 gib shared_buffers while
		// leaving headroom for zfs arc and concurrent thin clones.
		sharedBuffersGB = highRAMSharedBuffersGB
		if ramGiB >= hugeHostMinGiB {
			sharedBuffersGB = hugeRAMSharedBuffersGB
		}

		bgwriterMaxPages = bgwriterPagesHigh
		bgwriterDelay = "50ms"
		maxWALSize = "64GB"
		minWALSize = "8GB"
		checkpointTimeout = "30min"
		ioWorkers = ioWorkersHigh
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
		fmt.Sprintf(
			"Sized shared_buffers=%s for %d GiB host RAM to keep hot replay pages resident and leave headroom for ZFS ARC and clones.",
			sharedBuffers, ramGiB,
		),
		"Match ZFS dataset recordsize=8K to PostgreSQL 8 KiB pages to prevent read-modify-write amplification during random WAL replay.",
	}

	ioMethod := ""

	switch {
	case pgMajor >= pgAsyncIOMinMajor:
		ioMethod = "worker"
		params["io_method"] = ioMethod
		params["io_workers"] = strconv.Itoa(ioWorkers)
		notes = append(notes, fmt.Sprintf(
			"Enabled PostgreSQL %d asynchronous I/O (io_method=worker, io_workers=%d) for faster WAL replay prefetch.",
			pgMajor, ioWorkers,
		))
	case pgMajor == 0:
		ioWorkers = 0
		notes = append(notes, "PostgreSQL major version was not detected; omitted PG18+ io_method/io_workers parameters.")
	default:
		ioWorkers = 0
		notes = append(notes, fmt.Sprintf(
			"Omitted io_method/io_workers because PostgreSQL %d does not support PG18+ asynchronous I/O GUCs.",
			pgMajor,
		))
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
			Notes: "Set recordsize=8K on the PGDATA dataset (matches 8 KiB Postgres pages), " +
				"recordsize=128K on pg_wal if separated, compression=lz4, and atime=off.",
		},
		PostgresParams: params,
		Notes:          notes,
	}
}
