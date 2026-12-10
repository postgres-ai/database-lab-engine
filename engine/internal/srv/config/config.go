/*
2021 © Postgres.ai
*/

// Package config contains configuration options of HTTP server.
package config

import "time"

// SyncAlerts configures WAL replay lag/backlog thresholds and webhook notifications.
type SyncAlerts struct {
	WarnLagSeconds       float64 `yaml:"warnLagSeconds,omitempty" json:"-"`
	CriticalLagSeconds   float64 `yaml:"criticalLagSeconds,omitempty" json:"-"`
	WarnBacklogBytes     int64   `yaml:"warnBacklogBytes,omitempty" json:"-"`
	CriticalBacklogBytes int64   `yaml:"criticalBacklogBytes,omitempty" json:"-"`
	StallIntervals       int     `yaml:"stallIntervals,omitempty" json:"-"`
	WebhookURL           string  `yaml:"webhookUrl,omitempty" json:"-"`
}

// Joe configures the embedded Joe query API.
type Joe struct {
	// StatementTimeout bounds one statement run by /joe/explain or /joe/exec; zero keeps the default of 5 minutes.
	StatementTimeout time.Duration `yaml:"statementTimeout,omitempty" json:"-"`
	// MaxSessions bounds the Joe sessions the engine holds; zero keeps the default of 500.
	MaxSessions int `yaml:"maxSessions,omitempty" json:"-"`
	// MaxUserSessions bounds the Joe sessions one user holds; zero keeps the default of 50.
	MaxUserSessions int `yaml:"maxUserSessions,omitempty" json:"-"`
}

// Pull configures ZFS pull/push sync networking and environment options.
type Pull struct {
	// AllowPrivateRemotes permits syncing with RFC 1918, IPv6 ULA, and CGNAT/Tailscale (100.64.0.0/10) remotes.
	// It also permits plain HTTP to private IP literals. Cloud metadata and link-local ranges stay blocked.
	// Defaults to false.
	AllowPrivateRemotes bool `yaml:"allowPrivateRemotes,omitempty" json:"-"`
	// AllowLoopback permits syncing with loopback remotes (e.g. SSH tunnels on 127.0.0.1 / localhost). Defaults to false.
	AllowLoopback bool `yaml:"allowLoopback,omitempty" json:"-"`
	// GlibcVersion overrides host glibc detection (useful on Alpine/musl containers when dockerImage lacks a glibcNNN tag).
	GlibcVersion string `yaml:"glibcVersion,omitempty" json:"-"`
}

// Config provides configuration management via DLE API
type Config struct {
	VerificationToken         string     `yaml:"verificationToken" json:"-"`
	Host                      string     `yaml:"host"`
	Port                      uint       `yaml:"port"`
	DisableConfigModification bool       `yaml:"disableConfigModification" json:"-"`
	SyncAlerts                SyncAlerts `yaml:"syncAlerts,omitempty" json:"-"`
	Joe                       Joe        `yaml:"joe,omitempty" json:"-"`
	Pull                      Pull       `yaml:"pull,omitempty" json:"-"`
}

// Retention configures background auto-deletion of unused branches and snapshots.
// All fields are optional; a zero value disables the corresponding behavior, so an absent
// retention section leaves auto-deletion off.
type Retention struct {
	// UnusedSnapshotMinutes auto-deletes an unused snapshot after this many minutes; 0 disables it.
	UnusedSnapshotMinutes uint `yaml:"unusedSnapshotMinutes"`
	// UnusedBranchMinutes auto-deletes an unused branch after this many minutes; 0 disables it.
	UnusedBranchMinutes uint `yaml:"unusedBranchMinutes"`
	// CheckIntervalMinutes is the sweep cadence; 0 falls back to the default interval.
	CheckIntervalMinutes uint `yaml:"checkIntervalMinutes"`
	// ProtectionMaxDurationMinutes caps timed protection of branches/snapshots; 0 means no cap.
	ProtectionMaxDurationMinutes uint `yaml:"protectionMaxDurationMinutes"`
	// MaxDeletionsPerTick bounds how many entities the sweeper deletes per cycle.
	MaxDeletionsPerTick uint `yaml:"maxDeletionsPerTick"`
}

// LogicalCDC configures declarative startup of the continuous logical CDC + masking pipeline from
// server.yml. Passwords must not be embedded in sourceDSN or targetDSN; reference environment
// variables via sourcePasswordEnv (DBLAB_CDC_SOURCE_*) and targetPasswordEnv (DBLAB_CDC_TARGET_*).
type LogicalCDC struct {
	Enabled                bool    `yaml:"enabled,omitempty" json:"-"`
	SourceDSN              string  `yaml:"sourceDSN,omitempty" json:"-"`
	TargetDSN              string  `yaml:"targetDSN,omitempty" json:"-"`
	SourcePasswordEnv      string  `yaml:"sourcePasswordEnv,omitempty" json:"-"`
	TargetPasswordEnv      string  `yaml:"targetPasswordEnv,omitempty" json:"-"`
	SourceSSLPasswordEnv   string  `yaml:"sourceSSLPasswordEnv,omitempty" json:"-"`
	TargetSSLPasswordEnv   string  `yaml:"targetSSLPasswordEnv,omitempty" json:"-"`
	SlotName               string  `yaml:"slotName,omitempty" json:"-"`
	PublicationName        string  `yaml:"publicationName,omitempty" json:"-"`
	CreatePublication      bool    `yaml:"createPublication,omitempty" json:"-"`
	CreateSlot             bool    `yaml:"createSlot,omitempty" json:"-"`
	InstallDDLEventTrigger bool    `yaml:"installDDLEventTrigger,omitempty" json:"-"`
	RunInitialCopy         bool    `yaml:"runInitialCopy,omitempty" json:"-"`
	DDLCaptureMode         string  `yaml:"ddlCaptureMode,omitempty" json:"-"`
	MaskingConfigPath      string  `yaml:"maskingConfigPath,omitempty" json:"-"`
	SlotPollSeconds        int     `yaml:"slotPollSeconds,omitempty" json:"-"`
	CatalogPollSeconds     int     `yaml:"catalogPollSeconds,omitempty" json:"-"`
	WarnLagPercent         float64 `yaml:"warnLagPercent,omitempty" json:"-"`
	PauseLagPercent        float64 `yaml:"pauseLagPercent,omitempty" json:"-"`
	MaxLagBytes            int64   `yaml:"maxLagBytes,omitempty" json:"-"`
	Pool                   string  `yaml:"pool,omitempty" json:"-"`
}
