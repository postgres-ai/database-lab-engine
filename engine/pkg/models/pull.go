/*
2026 © Postgres.ai
*/

package models

import "time"

// PullMode describes how a ZFS pull transfer will be performed.
type PullMode string

const (
	// PullModeFull sends a full snapshot stream (zfs send -c <target>).
	PullModeFull PullMode = "full"
	// PullModeIncremental sends an incremental stream from a common GUID base (zfs send -c -I <base> <target>).
	PullModeIncremental PullMode = "incremental"
	// PullModeResume resumes an interrupted receive using a ZFS receive_resume_token (zfs send -t <token>).
	PullModeResume PullMode = "resume"
	// PullModeNoop indicates the target snapshot GUID is already present locally.
	PullModeNoop PullMode = "noop"
)

// RemoteConfig defines a configured cloud/upstream DBLab remote for ZFS pull.
type RemoteConfig struct {
	Name     string    `json:"name"`
	URL      string    `json:"url"`
	TokenEnv string    `json:"token_env,omitempty"`
	AddedAt  time.Time `json:"added_at"`
}

// SnapshotEntry identifies an available snapshot by its portable ZFS GUID.
type SnapshotEntry struct {
	GUID             string `json:"guid"`
	SnapshotName     string `json:"snapshot_name"`
	DataStateAt      string `json:"data_state_at,omitempty"`
	Creation         int64  `json:"creation,omitempty"`
	MaskedOnly       *bool  `json:"masked_only,omitempty"`
	MaskingPolicySHA string `json:"masking_policy_sha,omitempty"`
	OriginSnapshot   string `json:"origin_snapshot,omitempty"`
}

// SnapshotManifest describes a remote snapshot along with compatibility, provenance, and DLE metadata.
type SnapshotManifest struct {
	GUID               string            `json:"guid"`
	SnapshotName       string            `json:"snapshot_name"`
	OriginSnapshot     string            `json:"origin_snapshot,omitempty"`
	Branch             string            `json:"branch"`
	DataStateAt        string            `json:"data_state_at"`
	Arch               string            `json:"arch"`
	PGMajor            int               `json:"pg_major"`
	PGMinor            int               `json:"pg_minor"`
	GlibcVersion       string            `json:"glibc_version"`
	CollationVersion   string            `json:"collation_version"`
	ZFSFeatures        []string          `json:"zfs_features,omitempty"`
	MaskingPolicySHA   string            `json:"masking_policy_sha,omitempty"`
	MaskedOnly         bool              `json:"masked_only"`
	HasBRTSubclones    bool              `json:"has_brt_subclones"`
	DLEProperties      map[string]string `json:"dle_properties,omitempty"`
	RepoMetadata       *Repo             `json:"repo_metadata,omitempty"`
	AvailableSnapshots []SnapshotEntry   `json:"available_snapshots,omitempty"`
}

// CompatibilityIssue describes a single compatibility or provenance check finding.
type CompatibilityIssue struct {
	Check    string `json:"check"`
	Severity string `json:"severity"`
	Local    string `json:"local,omitempty"`
	Remote   string `json:"remote,omitempty"`
	Message  string `json:"message"`
}

// CompatibilityReport summarizes all pre-transfer compatibility checks.
type CompatibilityReport struct {
	Compatible bool                 `json:"compatible"`
	Issues     []CompatibilityIssue `json:"issues,omitempty"`
}

// PullRequest requests a pull sync from a configured remote.
type PullRequest struct {
	Remote             string `json:"remote"`
	Branch             string `json:"branch"`
	Snapshot           string `json:"snapshot,omitempty"`
	TargetGUID         string `json:"target_guid,omitempty"`
	TargetDataset      string `json:"target_dataset,omitempty"`
	RequireMasked      bool   `json:"require_masked,omitempty"`
	Resume             *bool  `json:"resume,omitempty"`
	Force              bool   `json:"force,omitempty"`
	SkipIntermediaries bool   `json:"skip_intermediaries,omitempty"`
	DryRun             bool   `json:"dry_run,omitempty"`
}

// PullPlan describes the negotiated transfer strategy before streaming bytes.
type PullPlan struct {
	Remote             string              `json:"remote"`
	Branch             string              `json:"branch"`
	Mode               PullMode            `json:"mode"`
	BaseGUID           string              `json:"base_guid,omitempty"`
	BaseSnapshot       string              `json:"base_snapshot,omitempty"`
	TargetGUID         string              `json:"target_guid"`
	TargetSnapshot     string              `json:"target_snapshot"`
	TargetOrigin       string              `json:"target_origin,omitempty"`
	ResumeToken        string              `json:"resume_token,omitempty"`
	SkipIntermediaries bool                `json:"skip_intermediaries,omitempty"`
	Compatibility      CompatibilityReport `json:"compatibility"`
}

// PullResult summarizes the outcome of a pull operation.
type PullResult struct {
	Remote            string    `json:"remote"`
	Branch            string    `json:"branch"`
	Mode              PullMode  `json:"mode"`
	BaseGUID          string    `json:"base_guid,omitempty"`
	TargetGUID        string    `json:"target_guid"`
	LocalSnapshot     string    `json:"local_snapshot"`
	BytesTransferred  int64     `json:"bytes_transferred"`
	Resumed           bool      `json:"resumed"`
	PropertiesApplied int       `json:"properties_applied"`
	HoldTag           string    `json:"hold_tag,omitempty"`
	DurationMS        int64     `json:"duration_ms"`
	Plan              *PullPlan `json:"plan,omitempty"`
}

// PushPlanRequest requests a dry-run compatibility and receive plan before pushing a ZFS stream.
type PushPlanRequest struct {
	Branch           string            `json:"branch"`
	TargetDataset    string            `json:"target_dataset,omitempty"`
	SnapshotName     string            `json:"snapshot_name,omitempty"`
	SnapshotGUID     string            `json:"snapshot_guid,omitempty"`
	BaseGUID         string            `json:"base_guid,omitempty"`
	ResumeToken      string            `json:"resume_token,omitempty"`
	Force            bool              `json:"force,omitempty"`
	Arch             string            `json:"arch"`
	PGMajor          int               `json:"pg_major"`
	PGMinor          int               `json:"pg_minor,omitempty"`
	GlibcVersion     string            `json:"glibc_version,omitempty"`
	CollationVersion string            `json:"collation_version,omitempty"`
	ZFSFeatures      []string          `json:"zfs_features,omitempty"`
	MaskedOnly       bool              `json:"masked_only,omitempty"`
	MaskingPolicySHA string            `json:"masking_policy_sha,omitempty"`
	HasBRTSubclones  bool              `json:"has_brt_subclones,omitempty"`
	DataStateAt      string            `json:"data_state_at,omitempty"`
	DLEProperties    map[string]string `json:"dle_properties,omitempty"`
	Manifest         *SnapshotManifest `json:"manifest,omitempty"`
}

// PushReceiveResult summarizes the outcome of a ZFS push receive or dry-run push plan.
type PushReceiveResult struct {
	Branch            string              `json:"branch"`
	Dataset           string              `json:"dataset"`
	Snapshot          string              `json:"snapshot,omitempty"`
	BytesReceived     int64               `json:"bytes_received"`
	Resumed           bool                `json:"resumed"`
	ResumeToken       string              `json:"resume_token,omitempty"`
	DryRun            bool                `json:"dry_run"`
	Compatible        bool                `json:"compatible"`
	PropertiesApplied int                 `json:"properties_applied,omitempty"`
	Compatibility     CompatibilityReport `json:"compatibility"`
	RemoteSnapshots   []SnapshotEntry     `json:"remote_snapshots,omitempty"`
}

// PullCodeResumeEndedBeforeHead is the code of the response to a pull or a push receive whose resumed
// stream delivered a snapshot older than the branch head: the delivered snapshot is kept, the branch is
// not advanced, and repeating the pull or the push sends the rest.
const PullCodeResumeEndedBeforeHead = "RESUME_ENDED_BEFORE_HEAD"

// PullCodeReceiveInProgress is the code of the response to a pull, a push receive or an abort-receive for
// a target dataset that another request is receiving into: nothing was changed, and the request is to be
// repeated when that receive has finished.
const PullCodeReceiveInProgress = "RECEIVE_IN_PROGRESS"

// PullCodeBranchOwnedLocally identifies a branch name conflict that cannot be resumed.
const PullCodeBranchOwnedLocally = "BRANCH_OWNED_LOCALLY"

// PullCodePartialReceiveExists identifies a fresh push blocked by an earlier partial receive.
const PullCodePartialReceiveExists = "PARTIAL_RECEIVE_EXISTS"

// PushReceiveError is the structured error returned when a streaming ZFS receive ends short of the
// pushed snapshot. With a ResumeToken the receive was interrupted after persisting a
// receive_resume_token, and callers resume with `zfs send -t <token>`. With the code
// PullCodeResumeEndedBeforeHead a resumed stream completed at Snapshot, an older snapshot than the
// branch head, and callers push again without a token.
type PushReceiveError struct {
	Code          string `json:"code"`
	Message       string `json:"message"`
	Branch        string `json:"branch,omitempty"`
	Dataset       string `json:"dataset,omitempty"`
	Snapshot      string `json:"snapshot,omitempty"`
	BytesReceived int64  `json:"bytes_received"`
	ResumeToken   string `json:"resume_token,omitempty"`
}

// PullIncompleteError is the structured error returned when a pull ends short of the branch head and
// repeating it delivers the rest. Result describes what the pull did deliver.
type PullIncompleteError struct {
	Code    string      `json:"code"`
	Message string      `json:"message"`
	Result  *PullResult `json:"result,omitempty"`
}

// PushIncompleteError is the structured error returned when a push ends short of the pushed snapshot and
// repeating it delivers the rest. Result describes what the push did deliver.
type PushIncompleteError struct {
	Code    string      `json:"code"`
	Message string      `json:"message"`
	Result  *PushResult `json:"result,omitempty"`
}

// PushRequest requests pushing a local branch snapshot to a configured remote over ZFS send/receive.
type PushRequest struct {
	Remote             string `json:"remote"`
	Branch             string `json:"branch"`
	DryRun             bool   `json:"dry_run,omitempty"`
	TargetDataset      string `json:"target_dataset,omitempty"`
	Snapshot           string `json:"snapshot,omitempty"`
	BaseGUID           string `json:"base_guid,omitempty"`
	ResumeToken        string `json:"resume_token,omitempty"`
	RequireMasked      bool   `json:"require_masked,omitempty"`
	Force              bool   `json:"force,omitempty"`
	SkipIntermediaries bool   `json:"skip_intermediaries,omitempty"`
}

// PushResult summarizes the outcome of a local-to-remote push operation (or dry-run push plan).
type PushResult struct {
	Remote           string               `json:"remote"`
	Branch           string               `json:"branch"`
	Mode             PullMode             `json:"mode"`
	BaseGUID         string               `json:"base_guid,omitempty"`
	TargetGUID       string               `json:"target_guid,omitempty"`
	LocalSnapshot    string               `json:"local_snapshot,omitempty"`
	RemoteSnapshot   string               `json:"remote_snapshot,omitempty"`
	Dataset          string               `json:"dataset,omitempty"`
	BytesTransferred int64                `json:"bytes_transferred"`
	DurationMS       int64                `json:"duration_ms"`
	DryRun           bool                 `json:"dry_run,omitempty"`
	Compatible       bool                 `json:"compatible"`
	Compatibility    *CompatibilityReport `json:"compatibility,omitempty"`
	ResumeToken      string               `json:"resume_token,omitempty"`
	Plan             *PushReceiveResult   `json:"plan,omitempty"`
}
