/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgconn"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// ErrReplicationPaused is returned when SlotGuard has paused logical replication
// to prevent replication slot WAL retention from filling the source disk.
var ErrReplicationPaused = errors.New("logical replication paused by slot lag guard")

// LockTimeoutRetryConfig configures low lock_timeout execution with exponential backoff (C2).
type LockTimeoutRetryConfig struct {
	LockTimeout    time.Duration
	MaxAttempts    int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	BackoffFactor  float64
	Sleep          func(ctx context.Context, d time.Duration) error
}

func (c LockTimeoutRetryConfig) withDefaults() LockTimeoutRetryConfig {
	if c.LockTimeout <= 0 {
		c.LockTimeout = 2 * time.Second
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 5
	}
	if c.InitialBackoff <= 0 {
		c.InitialBackoff = 100 * time.Millisecond
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = 2 * time.Second
	}
	if c.BackoffFactor <= 1.0 {
		c.BackoffFactor = 2.0
	}
	if c.Sleep == nil {
		c.Sleep = sleepWithContext
	}
	return c
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// IsLockTimeoutError reports whether err represents PostgreSQL SQLSTATE 55P03 (lock_not_available)
// or a lock_timeout cancellation.
func IsLockTimeoutError(err error) bool {
	if err == nil {
		return false
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return true
	}

	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "55p03") ||
		strings.Contains(msg, "lock timeout") ||
		strings.Contains(msg, "lock_not_available")
}

// RunWithLockTimeoutRetry executes fn with a bounded lock_timeout and exponential backoff
// on lock_timeout errors so DDL/slot/publication setup never queues behind long production
// transactions and blocks production traffic (C2).
func RunWithLockTimeoutRetry(
	ctx context.Context,
	cfg LockTimeoutRetryConfig,
	fn func(ctx context.Context, lockTimeout time.Duration) error,
) (int, error) {
	if fn == nil {
		return 0, fmt.Errorf("retry callback is nil")
	}

	c := cfg.withDefaults()
	backoff := c.InitialBackoff

	for attempt := 1; attempt <= c.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return attempt - 1, err
		}

		err := fn(ctx, c.LockTimeout)
		if err == nil {
			return attempt, nil
		}

		if !IsLockTimeoutError(err) || attempt == c.MaxAttempts {
			return attempt, err
		}

		wait := backoff
		if wait > c.MaxBackoff {
			wait = c.MaxBackoff
		}

		if sleepErr := c.Sleep(ctx, wait); sleepErr != nil {
			return attempt, sleepErr
		}

		next := time.Duration(float64(backoff) * c.BackoffFactor)
		if next > c.MaxBackoff {
			next = c.MaxBackoff
		}
		backoff = next
	}

	return c.MaxAttempts, fmt.Errorf("exceeded max lock_timeout retry attempts (%d)", c.MaxAttempts)
}

// ReplicaIdentityIssue reports a table whose replica identity configuration can cause
// missing unchanged TOAST values in logical CDC UPDATE records (C2).
type ReplicaIdentityIssue struct {
	Table           string   `json:"table"`
	ReplicaIdentity string   `json:"replica_identity"`
	Severity        string   `json:"severity"` // "error" | "warning"
	TOASTColumns    []string `json:"toast_columns"`
	MaskedColumns   []string `json:"masked_columns,omitempty"`
	Message         string   `json:"message"`
	RemediationSQL  string   `json:"remediation_sql"`
}

// CheckReplicaIdentity inspects schema tables for TOASTable columns under replica identity
// default/nothing, where PostgreSQL omits unchanged TOAST values from logical WAL UPDATE records
// and can break production-boundary masking transforms (C2).
func CheckReplicaIdentity(schema *models.DatabaseSchema, maskedColsByTable map[string][]string) []ReplicaIdentityIssue {
	if schema == nil {
		return nil
	}

	normMasked := make(map[string]map[string]bool, len(maskedColsByTable))
	for tbl, cols := range maskedColsByTable {
		qn := models.NormalizeTableName("", tbl)
		colSet := make(map[string]bool, len(cols))
		for _, c := range cols {
			colSet[strings.ToLower(strings.TrimSpace(c))] = true
		}
		normMasked[qn] = colSet
	}

	var issues []ReplicaIdentityIssue

	for _, tbl := range schema.Tables {
		qn := tbl.QualifiedName()
		ri := normalizeReplicaIdentity(tbl.ReplicaIdentity)
		if ri == "full" {
			continue
		}

		var toastCols []string
		var maskedToastCols []string

		for _, col := range tbl.Columns {
			if !isColumnTOASTable(col) {
				continue
			}
			colLower := strings.ToLower(col.Name)
			toastCols = append(toastCols, col.Name)
			if normMasked[qn][colLower] {
				maskedToastCols = append(maskedToastCols, col.Name)
			}
		}

		if len(toastCols) == 0 {
			continue
		}

		severity := "warning"
		if len(maskedToastCols) > 0 || ri == "nothing" {
			severity = "error"
		}

		s, t := models.SplitTableName(qn)
		remediation := fmt.Sprintf(`alter table "%s"."%s" replica identity full;`, s, t)

		msg := fmt.Sprintf(
			"table %s has replica identity %q with TOASTable column(s) [%s]; unchanged TOAST values are omitted from logical UPDATE records and may break masking transforms",
			qn, ri, strings.Join(toastCols, ", "),
		)

		issues = append(issues, ReplicaIdentityIssue{
			Table:           qn,
			ReplicaIdentity: ri,
			Severity:        severity,
			TOASTColumns:    toastCols,
			MaskedColumns:   maskedToastCols,
			Message:         msg,
			RemediationSQL:  remediation,
		})
	}

	return issues
}

func isColumnTOASTable(col models.ColumnSchema) bool {
	if col.IsTOASTable {
		return true
	}

	dt := strings.ToLower(strings.TrimSpace(col.DataType))
	switch {
	case dt == "text",
		strings.HasPrefix(dt, "varchar"),
		strings.HasPrefix(dt, "character varying"),
		dt == "bytea",
		dt == "json",
		dt == "jsonb",
		dt == "xml",
		strings.HasSuffix(dt, "[]"),
		strings.HasPrefix(dt, "numeric"):
		return true
	default:
		return false
	}
}

// SlotAction is the operational action emitted by SlotGuard.
type SlotAction string

const (
	SlotActionOK    SlotAction = "ok"
	SlotActionWarn  SlotAction = "warn"
	SlotActionPause SlotAction = "pause"
)

// SlotGuardConfig configures replication slot lag monitoring and auto-pause thresholds (C2).
type SlotGuardConfig struct {
	SlotName    string
	WarnPct     float64 // default 60.0
	PausePct    float64 // default 80.0
	MaxLagBytes int64   // optional fallback ceiling when max_slot_wal_keep_size is -1
}

// SlotLagSnapshot is a point-in-time observation from pg_replication_slots.
type SlotLagSnapshot struct {
	SlotName            string
	Active              bool
	LagBytes            int64
	MaxSlotWALKeepBytes int64 // <= 0 means PostgreSQL max_slot_wal_keep_size is disabled (-1)
	ObservedAt          time.Time
}

// SlotGuardDecision reports the evaluation result for a SlotLagSnapshot.
type SlotGuardDecision struct {
	Action              SlotAction `json:"action"`
	Paused              bool       `json:"paused"`
	LagBytes            int64      `json:"lag_bytes"`
	EffectiveLimitBytes int64      `json:"effective_limit_bytes"`
	LagPercent          float64    `json:"lag_percent"`
	Alert               string     `json:"alert,omitempty"`
}

// SlotGuard monitors logical replication slot lag vs max_slot_wal_keep_size and automatically
// pauses replication before WAL accumulation can exhaust source disk space (C2).
type SlotGuard struct {
	mu          sync.RWMutex
	cfg         SlotGuardConfig
	paused      bool
	pauseReason string
	lastLag     int64
	lastLimit   int64
	lastPct     float64
	lastAction  SlotAction
}

// NewSlotGuard creates a SlotGuard with safe defaults (warn at 60%, pause at 80%).
func NewSlotGuard(cfg SlotGuardConfig) *SlotGuard {
	if cfg.WarnPct <= 0 {
		cfg.WarnPct = 60.0
	}
	if cfg.PausePct <= 0 {
		cfg.PausePct = 80.0
	}
	if cfg.WarnPct >= cfg.PausePct {
		cfg.WarnPct = cfg.PausePct * 0.75
	}

	return &SlotGuard{
		cfg:        cfg,
		lastAction: SlotActionOK,
	}
}

// BuildSlotLagQuery returns a lowercase PostgreSQL query to inspect slot WAL lag and
// max_slot_wal_keep_size safely.
func BuildSlotLagQuery(slotName string) string {
	escaped := strings.ReplaceAll(slotName, "'", "''")
	return fmt.Sprintf(`select
    slot_name,
    active,
    coalesce(pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn), 0)::bigint as lag_bytes,
    pg_size_bytes(nullif(current_setting('max_slot_wal_keep_size'), '-1'))::bigint as max_slot_wal_keep_bytes
from pg_replication_slots
where slot_name = '%s';`, escaped)
}

// Evaluate updates internal state from snap and returns whether replication should continue,
// warn, or auto-pause to protect source disk.
func (g *SlotGuard) Evaluate(snap SlotLagSnapshot) SlotGuardDecision {
	g.mu.Lock()
	defer g.mu.Unlock()

	limit := effectiveSlotLimit(snap.MaxSlotWALKeepBytes, g.cfg.MaxLagBytes)
	lag := snap.LagBytes
	if lag < 0 {
		lag = 0
	}

	var pct float64
	if limit > 0 {
		pct = math.Round((float64(lag)/float64(limit))*10000) / 100
	}

	g.lastLag = lag
	g.lastLimit = limit
	g.lastPct = pct

	decision := SlotGuardDecision{
		Action:              SlotActionOK,
		LagBytes:            lag,
		EffectiveLimitBytes: limit,
		LagPercent:          pct,
	}

	if limit > 0 && pct >= g.cfg.PausePct {
		g.paused = true
		g.pauseReason = fmt.Sprintf(
			"replication slot %q lag reached %.2f%% (%d / %d bytes), exceeding pause threshold %.1f%%; paused to protect source disk",
			g.slotNameLocked(snap.SlotName), pct, lag, limit, g.cfg.PausePct,
		)
		g.lastAction = SlotActionPause
		decision.Action = SlotActionPause
		decision.Paused = true
		decision.Alert = g.pauseReason
		return decision
	}

	if limit > 0 && pct >= g.cfg.WarnPct {
		// Hysteresis: if already paused, stay paused until lag drops below WarnPct.
		if g.paused {
			g.lastAction = SlotActionPause
			decision.Action = SlotActionPause
			decision.Paused = true
			decision.Alert = g.pauseReason
			return decision
		}

		g.lastAction = SlotActionWarn
		decision.Action = SlotActionWarn
		decision.Alert = fmt.Sprintf(
			"replication slot %q lag reached %.2f%% (%d / %d bytes), exceeding warning threshold %.1f%%",
			g.slotNameLocked(snap.SlotName), pct, lag, limit, g.cfg.WarnPct,
		)
		return decision
	}

	// Lag is safely below WarnPct; clear any prior pause.
	g.paused = false
	g.pauseReason = ""
	g.lastAction = SlotActionOK
	return decision
}

// IsPaused reports whether SlotGuard currently blocks CDC processing.
func (g *SlotGuard) IsPaused() (bool, string) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.paused, g.pauseReason
}

// Status returns a models.CDCStatus snapshot populated with current slot lag metrics.
func (g *SlotGuard) Status() models.CDCStatus {
	g.mu.RLock()
	defer g.mu.RUnlock()

	state := "streaming"
	if g.paused {
		state = "paused"
	} else if g.lastAction == SlotActionWarn {
		state = "warning"
	}

	return models.CDCStatus{
		SlotName:            g.cfg.SlotName,
		State:               state,
		LagBytes:            g.lastLag,
		MaxSlotWALKeepBytes: g.lastLimit,
		LagPercent:          g.lastPct,
		Paused:              g.paused,
		PauseReason:         g.pauseReason,
	}
}

func (g *SlotGuard) slotNameLocked(observed string) string {
	if observed != "" {
		return observed
	}
	return g.cfg.SlotName
}

func effectiveSlotLimit(pgKeepBytes, cfgMaxLagBytes int64) int64 {
	switch {
	case pgKeepBytes > 0 && cfgMaxLagBytes > 0:
		if pgKeepBytes < cfgMaxLagBytes {
			return pgKeepBytes
		}
		return cfgMaxLagBytes
	case pgKeepBytes > 0:
		return pgKeepBytes
	case cfgMaxLagBytes > 0:
		return cfgMaxLagBytes
	default:
		return 0
	}
}
