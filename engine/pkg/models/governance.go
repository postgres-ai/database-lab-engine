/*
2026 © Postgres.ai
*/

package models

import "time"

// Provenance describes where the data of a snapshot, branch, or clone comes from. It is stamped
// once and never rewritten, so a consumer can trust it as the origin record of the data.
type Provenance struct {
	SourceDataStateAt *LocalTime `json:"sourceDataStateAt,omitempty"`
	LagSeconds        int64      `json:"lagSeconds"`
	MaskingPolicySHA  string     `json:"maskingPolicySha,omitempty"`
	Masked            bool       `json:"masked"`
	PGVersion         string     `json:"pgVersion,omitempty"`
	GlibcVersion      string     `json:"glibcVersion,omitempty"`
	CollationVersion  string     `json:"collationVersion,omitempty"`
	ParentBranch      string     `json:"parentBranch,omitempty"`
	SnapshotID        string     `json:"snapshotId,omitempty"`
	CreatedAt         *LocalTime `json:"createdAt,omitempty"`
}

// QuotaPolicy defines per-user and per-agent limits plus masking guardrails. A zero limit means
// the limit is not enforced.
type QuotaPolicy struct {
	MaxClonesPerUser              int      `json:"maxClonesPerUser"`
	MaxClonesPerAgent             int      `json:"maxClonesPerAgent"`
	MaxStorageBytesPerUser        uint64   `json:"maxStorageBytesPerUser"`
	DefaultIdleTTLMinutes         uint     `json:"defaultIdleTTLMinutes"`
	RequireMaskedForAgents        bool     `json:"requireMaskedForAgents"`
	RequireMaskedForPull          bool     `json:"requireMaskedForPull"`
	RequireNetworkIsolationForPII bool     `json:"require_network_isolation_for_pii"`
	AllowedMaskingSHAs            []string `json:"allowedMaskingShas,omitempty"`
}

// SubcloneConfig describes a request to mint logical database subclones inside a clone.
type SubcloneConfig struct {
	// TargetDB is the database inside the clone used as the immutable template.
	TargetDB string `json:"targetDb,omitempty"`
	// TemplateDB is an alias for TargetDB naming the explicit immutable template database.
	TemplateDB string `json:"templateDb,omitempty"`
	// Count is how many subclones db_1..db_N to pre-create.
	Count int `json:"count"`
	// MaxRelationFiles bounds the total number of relation files all subclones may add.
	MaxRelationFiles int `json:"maxRelationFiles,omitempty"`
	// RecordSize is the ZFS recordsize of the clone dataset in bytes, used as a hint for the
	// block-cloning budget; zero means unknown.
	RecordSize int `json:"recordSize,omitempty"`
}

// SubcloneInfo describes a logical database subclone inside a clone.
type SubcloneInfo struct {
	Name       string    `json:"name"`
	CloneID    string    `json:"cloneId"`
	TemplateDB string    `json:"templateDb"`
	CreatedAt  time.Time `json:"createdAt"`
	DSN        string    `json:"dsn"`
	Status     string    `json:"status"`
}
