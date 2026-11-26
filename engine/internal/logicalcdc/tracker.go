/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"sync"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// MaxTrackerAlerts caps the number of recent slot/CDC alerts retained in memory.
const MaxTrackerAlerts = 50

// StatusTracker is a persistent, thread-safe CDC status and slot-guard tracker owned by the
// server. It records slot lag samples, retains bounded pause/alert history, and optionally
// integrates a live masking Pipeline so /cdc/status reflects real operational state.
type StatusTracker struct {
	mu              sync.RWMutex
	guard           *SlotGuard
	pipeline        *Pipeline
	ddlCaptureMode  string
	samplesRecorded int
	lastSampleAt    *time.Time
	alerts          []string
}

// NewStatusTracker creates a persistent CDC StatusTracker with an initialized SlotGuard.
func NewStatusTracker(guardCfg SlotGuardConfig, ddlCaptureMode string) *StatusTracker {
	if ddlCaptureMode == "" {
		ddlCaptureMode = DDLCaptureModeEventTrigger
	}

	return &StatusTracker{
		guard:          NewSlotGuard(guardCfg),
		ddlCaptureMode: ddlCaptureMode,
	}
}

// ConfigureGuard replaces the tracker's SlotGuard with a new configuration while preserving
// the tracker instance owned by the server.
func (t *StatusTracker) ConfigureGuard(cfg SlotGuardConfig) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.guard = NewSlotGuard(cfg)
	t.samplesRecorded = 0
	t.lastSampleAt = nil
	t.alerts = nil
}

// AttachPipeline binds a live masking/CDC Pipeline to the tracker.
func (t *StatusTracker) AttachPipeline(p *Pipeline) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.pipeline = p
}

// Guard returns the current SlotGuard managed by this tracker.
func (t *StatusTracker) Guard() *SlotGuard {
	t.mu.RLock()
	defer t.mu.RUnlock()

	return t.guard
}

// RecordSample evaluates a pg_replication_slots snapshot against the tracker's SlotGuard,
// updates sample telemetry, and records any warning/pause/critical alerts in a bounded buffer.
func (t *StatusTracker) RecordSample(snap SlotLagSnapshot) SlotGuardDecision {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.guard == nil {
		t.guard = NewSlotGuard(SlotGuardConfig{SlotName: snap.SlotName})
	}

	decision := t.guard.Evaluate(snap)
	t.samplesRecorded++

	ts := snap.ObservedAt
	if ts.IsZero() {
		ts = time.Now().UTC().Truncate(time.Second)
	}

	t.lastSampleAt = &ts

	if decision.Alert != "" {
		t.recordAlertLocked(decision.Alert)
	}

	return decision
}

// Status returns the consolidated persistent CDCStatus reflecting live guard evaluation,
// recorded samples, alert history, and attached pipeline state.
func (t *StatusTracker) Status() models.CDCStatus {
	t.mu.RLock()
	pipeline := t.pipeline
	guard := t.guard
	ddlMode := t.ddlCaptureMode
	samples := t.samplesRecorded
	lastSample := t.lastSampleAt
	alerts := append([]string(nil), t.alerts...)
	t.mu.RUnlock()

	var st models.CDCStatus

	switch {
	case pipeline != nil:
		st = pipeline.Status()

		if guard != nil && samples > 0 {
			gst := guard.Status()
			st.SlotName = gst.SlotName
			st.State = gst.State
			st.RestartLSN = gst.RestartLSN
			st.SlotLost = gst.SlotLost
			st.LagBytes = gst.LagBytes
			st.MaxSlotWALKeepBytes = gst.MaxSlotWALKeepBytes
			st.LagPercent = gst.LagPercent
			st.Paused = gst.Paused
			st.PauseReason = gst.PauseReason
		}

	case guard != nil && samples > 0:
		st = guard.Status()
		st.DDLCaptureMode = ddlMode

	default:
		slotName := ""
		if guard != nil {
			slotName = guard.Status().SlotName
		}

		st = models.CDCStatus{
			SlotName:       slotName,
			State:          "awaiting_samples",
			DDLCaptureMode: ddlMode,
		}
	}

	st.SamplesRecorded = samples
	st.LastSampleAt = lastSample

	if len(alerts) > 0 {
		st.Alerts = alerts
	}

	return st
}

func (t *StatusTracker) recordAlertLocked(alert string) {
	if len(t.alerts) >= MaxTrackerAlerts {
		copy(t.alerts, t.alerts[1:])
		t.alerts[len(t.alerts)-1] = alert

		return
	}

	t.alerts = append(t.alerts, alert)
}
