/*
2026 © Postgres.ai
*/

package models

import "encoding/json"

// Migration verdict statuses, hazard severities, defaults, and CLI-compatible exit codes.
const (
	// VerdictPass indicates the migration succeeded with no policy failures or warnings.
	VerdictPass = "pass"
	// VerdictWarn indicates the migration succeeded with non-blocking warning hazards.
	VerdictWarn = "warn"
	// VerdictFail indicates the migration failed execution, post-checks, or a blocking policy check.
	VerdictFail = "fail"

	// ExitCodeOK (0) indicates the verdict is pass or warn.
	ExitCodeOK = 0
	// ExitCodeInvalidRequest (2) indicates the request payload or timeout setting is invalid.
	ExitCodeInvalidRequest = 2
	// ExitCodePolicyFailed (4) indicates a policy violation, lock threshold breach, SQL error, or post-check failure.
	ExitCodePolicyFailed = 4

	// HazardSeverityError marks a blocking hazard that forces VerdictFail and ExitCodePolicyFailed.
	HazardSeverityError = "error"
	// HazardSeverityWarning marks a non-blocking warning that produces VerdictWarn when no errors exist.
	HazardSeverityWarning = "warning"
	// HazardSeverityInfo marks an informational finding that does not affect pass/warn/fail status.
	HazardSeverityInfo = "info"

	// DefaultLockTimeout is the default PostgreSQL lock_timeout applied to the migration session.
	DefaultLockTimeout = "2s"
	// DefaultStatementTimeout is the default PostgreSQL statement_timeout applied to the migration session.
	DefaultStatementTimeout = "5m"
	// DefaultMaxAccessExclusiveMS is the default maximum AccessExclusiveLock duration before failing.
	DefaultMaxAccessExclusiveMS = int64(500)
)

// VerifyMigrationRequest describes a request to analyze or execute and verify a migration.
type VerifyMigrationRequest struct {
	SQL                      string   `json:"sql,omitempty"`
	Statements               []string `json:"statements,omitempty"`
	DBName                   string   `json:"db_name,omitempty"`
	LockTimeout              string   `json:"lock_timeout,omitempty"`
	StatementTimeout         string   `json:"statement_timeout,omitempty"`
	MaxAccessExclusiveMS     int64    `json:"max_access_exclusive_ms,omitempty"`
	FailOnRewrite            *bool    `json:"fail_on_rewrite,omitempty"`
	FailOnDataLoss           *bool    `json:"fail_on_data_loss,omitempty"`
	FailOnNonConcurrentIndex *bool    `json:"fail_on_non_concurrent_index,omitempty"`
	FailOnInvalidConstraint  *bool    `json:"fail_on_invalid_constraint,omitempty"`
	ResetAfter               bool     `json:"reset_after,omitempty"`
}

// UnmarshalJSON accepts both canonical max_access_exclusive_ms and the legacy max_lock_ms alias.
func (r *VerifyMigrationRequest) UnmarshalJSON(data []byte) error {
	type alias VerifyMigrationRequest

	if err := json.Unmarshal(data, (*alias)(r)); err != nil {
		return err
	}

	var legacy struct {
		MaxLockMS int64 `json:"max_lock_ms"`
	}

	if err := json.Unmarshal(data, &legacy); err != nil {
		return err
	}

	if r.MaxAccessExclusiveMS == 0 && legacy.MaxLockMS != 0 {
		r.MaxAccessExclusiveMS = legacy.MaxLockMS
	}

	return nil
}

// EffectiveLockTimeout returns the configured lock timeout or the default ("2s").
func (r VerifyMigrationRequest) EffectiveLockTimeout() string {
	if r.LockTimeout == "" {
		return DefaultLockTimeout
	}

	return r.LockTimeout
}

// EffectiveStatementTimeout returns the configured statement timeout or the default ("5m").
func (r VerifyMigrationRequest) EffectiveStatementTimeout() string {
	if r.StatementTimeout == "" {
		return DefaultStatementTimeout
	}

	return r.StatementTimeout
}

// EffectiveMaxAccessExclusiveMS returns the AccessExclusiveLock duration threshold in milliseconds.
func (r VerifyMigrationRequest) EffectiveMaxAccessExclusiveMS() int64 {
	if r.MaxAccessExclusiveMS <= 0 {
		return DefaultMaxAccessExclusiveMS
	}

	return r.MaxAccessExclusiveMS
}

// ShouldFailOnRewrite reports whether table rewrites fail the verdict (default true).
func (r VerifyMigrationRequest) ShouldFailOnRewrite() bool {
	if r.FailOnRewrite == nil {
		return true
	}

	return *r.FailOnRewrite
}

// ShouldFailOnDataLoss reports whether data-loss hazards fail the verdict (default true).
func (r VerifyMigrationRequest) ShouldFailOnDataLoss() bool {
	if r.FailOnDataLoss == nil {
		return true
	}

	return *r.FailOnDataLoss
}

// ShouldFailOnNonConcurrentIndex reports whether non-concurrent index creation fails the verdict (default true).
func (r VerifyMigrationRequest) ShouldFailOnNonConcurrentIndex() bool {
	if r.FailOnNonConcurrentIndex == nil {
		return true
	}

	return *r.FailOnNonConcurrentIndex
}

// ShouldFailOnInvalidConstraint reports whether invalid constraints fail the verdict (default false -> warn).
func (r VerifyMigrationRequest) ShouldFailOnInvalidConstraint() bool {
	if r.FailOnInvalidConstraint == nil {
		return false
	}

	return *r.FailOnInvalidConstraint
}

// MigrationVerdict is the machine-readable result of migration verification or static analysis.
type MigrationVerdict struct {
	Verdict            string              `json:"verdict"`
	ExitCode           int                 `json:"exit_code"`
	ExecutionTimeMS    int64               `json:"execution_time_ms"`
	Succeeded          bool                `json:"succeeded"`
	Error              *MigrationError     `json:"error,omitempty"`
	Locks              []MigrationLock     `json:"locks"`
	Rewrites           []TableRewrite      `json:"rewrites"`
	Hazards            []MigrationHazard   `json:"hazards"`
	InvalidConstraints []InvalidConstraint `json:"invalid_constraints"`
	Summary            string              `json:"summary"`
}

// MigrationError captures details of a failed SQL statement during migration execution.
type MigrationError struct {
	StatementIndex int    `json:"statement_index"`
	SQLState       string `json:"sqlstate,omitempty"`
	Message        string `json:"message"`
	Detail         string `json:"detail,omitempty"`
	Hint           string `json:"hint,omitempty"`
}

// MigrationLock reports observed lock duration on a relation during migration execution.
type MigrationLock struct {
	Relation      string `json:"relation"`
	LockMode      string `json:"lock_mode"`
	DurationMS    int64  `json:"duration_ms"`
	MaxDurationMS int64  `json:"max_duration_ms"`
}

// TableRewrite reports a relation whose pg_class.relfilenode changed during migration execution
// (for example, a full table rewrite or TRUNCATE).
type TableRewrite struct {
	Schema         string `json:"schema"`
	Table          string `json:"table"`
	OldRelfilenode uint32 `json:"old_relfilenode"`
	NewRelfilenode uint32 `json:"new_relfilenode"`
	SizeBytes      int64  `json:"size_bytes"`
}

// MigrationHazard describes a static or runtime safety finding for a migration.
type MigrationHazard struct {
	Code           string `json:"code"`
	Severity       string `json:"severity"`
	StatementIndex int    `json:"statement_index"`
	Message        string `json:"message"`
	Relation       string `json:"relation,omitempty"`
	Suggestion     string `json:"suggestion,omitempty"`
}

// InvalidConstraint reports a constraint newly created or transitioned to convalidated = false by the migration.
type InvalidConstraint struct {
	Schema         string `json:"schema"`
	Table          string `json:"table"`
	ConstraintName string `json:"constraint_name"`
}
