/*
2026 © Postgres.ai
*/

package models

import (
	"encoding/json"
	"time"
)

// UpgradeStrategy names how a clone moves between PostgreSQL majors.
type UpgradeStrategy string

const (
	// UpgradeStrategyPGUpgrade converts the data directory in place with pg_upgrade.
	UpgradeStrategyPGUpgrade UpgradeStrategy = "pg_upgrade"
	// UpgradeStrategyLogical dumps the old cluster and restores it into a fresh target cluster.
	UpgradeStrategyLogical UpgradeStrategy = "logical"
	// UpgradeStrategyAuto lets the preflight pick the cheapest strategy that is safe.
	UpgradeStrategyAuto UpgradeStrategy = "auto"
)

// TransferMode is the pg_upgrade file transfer mode.
type TransferMode string

const (
	// TransferModeLink hard-links data files into the new cluster.
	TransferModeLink TransferMode = "link"
	// TransferModeClone reflinks data files; it needs a filesystem with block cloning.
	TransferModeClone TransferMode = "clone"
)

// SkipReleaseUpgradeRequest describes an upgrade of one clone across one or more PostgreSQL majors.
type SkipReleaseUpgradeRequest struct {
	CloneID         string          `json:"cloneId"`
	SourcePGMajor   int             `json:"sourcePgMajor"`
	TargetPGMajor   int             `json:"targetPgMajor"`
	SourceGlibc     string          `json:"sourceGlibc,omitempty"`
	TargetGlibc     string          `json:"targetGlibc,omitempty"`
	Strategy        UpgradeStrategy `json:"strategy"`
	TransferMode    TransferMode    `json:"transferMode,omitempty"`
	Extensions      []string        `json:"extensions,omitempty"`
	RunVerification bool            `json:"runVerification"`
	DryRun          bool            `json:"dryRun"`
}

// ExtensionCheck is the verdict on one extension for a given major jump.
type ExtensionCheck struct {
	Name       string `json:"name"`
	Compatible bool   `json:"compatible"`
	Known      bool   `json:"known"`
	Reason     string `json:"reason,omitempty"`
	Action     string `json:"action,omitempty"`
}

// UpgradePreflightResult is the outcome of the checks run before a skip-release upgrade.
type UpgradePreflightResult struct {
	Ready           bool             `json:"ready"`
	Strategy        UpgradeStrategy  `json:"strategy"`
	ExtensionChecks []ExtensionCheck `json:"extensionChecks"`
	Warnings        []string         `json:"warnings"`
	Blockers        []string         `json:"blockers"`
	GlibcChanged    bool             `json:"glibcChanged"`
}

// AmcheckFinding is one B-tree index amcheck reported as corrupted.
type AmcheckFinding struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
	Index  string `json:"index"`
	Error  string `json:"error"`
}

// AmcheckResult summarizes the amcheck pass over one database.
type AmcheckResult struct {
	Database         string           `json:"database"`
	IndexesChecked   int              `json:"indexesChecked"`
	CorruptedIndexes []AmcheckFinding `json:"corruptedIndexes"`
	ReindexExecuted  bool             `json:"reindexExecuted"`
	DurationMs       int64            `json:"durationMs"`
}

// RegressionSeverity grades the difference between a baseline and an upgraded plan.
type RegressionSeverity string

const (
	// RegressionNone means no meaningful difference.
	RegressionNone RegressionSeverity = "none"
	// RegressionImproved means the upgraded plan is measurably better.
	RegressionImproved RegressionSeverity = "improved"
	// RegressionMinor means the plan changed or got moderately slower.
	RegressionMinor RegressionSeverity = "minor"
	// RegressionMajor means an access path flipped to a sequential scan or the query got much slower.
	RegressionMajor RegressionSeverity = "major"
)

// QueryPlanComparison is the side-by-side result for one representative query.
type QueryPlanComparison struct {
	QueryID            string             `json:"queryId"`
	Query              string             `json:"query"`
	Params             []string           `json:"params,omitempty"`
	BaselineCost       float64            `json:"baselineCost"`
	UpgradedCost       float64            `json:"upgradedCost"`
	BaselineTimeMs     float64            `json:"baselineTimeMs"`
	UpgradedTimeMs     float64            `json:"upgradedTimeMs"`
	BaselineBuffers    int64              `json:"baselineBuffers"`
	UpgradedBuffers    int64              `json:"upgradedBuffers"`
	PlanFlipped        bool               `json:"planFlipped"`
	RegressionSeverity RegressionSeverity `json:"regressionSeverity"`
	DiffSummary        string             `json:"diffSummary"`
	Error              string             `json:"error,omitempty"`
}

// UpgradeVerificationReport is the structured result of verifying an upgraded clone.
type UpgradeVerificationReport struct {
	CloneID         string                `json:"cloneId"`
	BaselineCloneID string                `json:"baselineCloneId,omitempty"`
	SourceVersion   int                   `json:"sourceVersion"`
	TargetVersion   int                   `json:"targetVersion"`
	GlibcChanged    bool                  `json:"glibcChanged"`
	Amcheck         *AmcheckResult        `json:"amcheck,omitempty"`
	PlanRegressions []QueryPlanComparison `json:"planRegressions"`
	HasRegressions  bool                  `json:"hasRegressions"`
	ExitCode        int                   `json:"exitCode"`
}

// CloudProvider names a supported cloud.
type CloudProvider string

// Supported cloud providers.
const (
	CloudAWS     CloudProvider = "aws"
	CloudGCP     CloudProvider = "gcp"
	CloudHetzner CloudProvider = "hetzner"
)

// CPUArch names a CPU architecture.
type CPUArch string

// Supported CPU architectures.
const (
	ArchAMD64 CPUArch = "amd64"
	ArchARM64 CPUArch = "arm64"
)

// NVMeMode names how local NVMe devices are used by the pool.
type NVMeMode string

const (
	// NVMeReseed puts the whole pool on ephemeral NVMe and reseeds it from backups after a stop.
	NVMeReseed NVMeMode = "reseed"
	// NVMeL2ARCSLOG keeps the pool on durable disks and uses NVMe as L2ARC and SLOG.
	NVMeL2ARCSLOG NVMeMode = "l2arc_slog"
	// NVMeNone does not use local NVMe.
	NVMeNone NVMeMode = "none"
)

// PrivateNetwork names how the customer reaches the instance without public exposure.
type PrivateNetwork string

// Supported private connectivity options.
const (
	PrivateLink    PrivateNetwork = "privatelink"
	PrivatePSC     PrivateNetwork = "psc"
	PrivateTunnel  PrivateNetwork = "tunnel"
	PrivateNetNone PrivateNetwork = ""
)

// VdevLayout names the redundancy of ZFS data vdevs.
type VdevLayout string

// Supported vdev layouts.
const (
	VdevStripe VdevLayout = "stripe"
	VdevMirror VdevLayout = "mirror"
	VdevRAIDZ1 VdevLayout = "raidz1"
	VdevRAIDZ2 VdevLayout = "raidz2"
)

// MultiDiskVdevs describes a pool built from several durable disks.
type MultiDiskVdevs struct {
	Layout      VdevLayout `json:"layout"`
	TargetTiB   float64    `json:"targetTiB"`
	DiskSizeTiB float64    `json:"diskSizeTiB,omitempty"`
	VdevWidth   int        `json:"vdevWidth,omitempty"`
}

// CloudProfileConfig is the deployment profile of a Cloud DBLab instance.
type CloudProfileConfig struct {
	Provider       CloudProvider  `json:"provider"`
	Region         string         `json:"region,omitempty"`
	Arch           CPUArch        `json:"arch"`
	MinVCPU        int            `json:"minVcpu,omitempty"`
	MinMemoryGiB   int            `json:"minMemoryGib,omitempty"`
	NVMeMode       NVMeMode       `json:"nvmeMode"`
	BackupTool     string         `json:"backupTool,omitempty"`
	DataSizeTiB    float64        `json:"dataSizeTiB,omitempty"`
	MultiDiskVdevs MultiDiskVdevs `json:"multiDiskVdevs"`
	PrivateNetwork PrivateNetwork `json:"privateNetwork"`
	NoCustomerSSH  bool           `json:"noCustomerSsh"`
}

// MonitoringMacroMetrics are the workload metrics a plan is linked to, taken from pg_stat_statements deltas.
type MonitoringMacroMetrics struct {
	CallsPerSec        float64 `json:"callsPerSec"`
	TotalTimeMs        float64 `json:"totalTimeMs"`
	MeanTimeMs         float64 `json:"meanTimeMs"`
	SharedBlksHit      int64   `json:"sharedBlksHit"`
	SharedBlksRead     int64   `json:"sharedBlksRead"`
	TopWaitEvent       string  `json:"topWaitEvent,omitempty"`
	PGSSRank           int     `json:"pgssRank,omitempty"`
	StatsResetDetected bool    `json:"stats_reset_detected,omitempty"`
}

// LinkedPlanEntry is one recorded before/after plan pair for a normalized query.
type LinkedPlanEntry struct {
	Fingerprint   string                  `json:"fingerprint"`
	NormalizedSQL string                  `json:"normalizedSql"`
	Owner         string                  `json:"owner,omitempty"`
	BeforePlan    json.RawMessage         `json:"beforePlan,omitempty"`
	AfterPlan     json.RawMessage         `json:"afterPlan,omitempty"`
	Label         string                  `json:"label,omitempty"`
	CapturedAt    time.Time               `json:"capturedAt"`
	Metrics       *MonitoringMacroMetrics `json:"metrics,omitempty"`
}
