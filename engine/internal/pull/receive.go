/*
2026 © Postgres.ai
*/

package pull

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/zfscmd"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// ReceiveOptions configures a symmetric ZFS push receive (or dry-run push plan) into a local
// child dataset under a configured DBLab storage pool.
type ReceiveOptions struct {
	Branch        string
	TargetDataset string
	Force         bool
	DryRun        bool
	ResumeToken   string
	Manifest      models.SnapshotManifest
	ServerEnv     LocalEnv
}

// ReceiveStream validates compatibility, resume-token authorization, and target dataset safety,
// then streams body directly into `zfs receive -s -u [-F] -x ... <targetDataset>` with no
// full-stream RAM buffering. When DryRun is true, it performs all validation and compatibility
// checks without executing `zfs receive`.
func ReceiveStream(
	ctx context.Context,
	runner runners.StreamRunner,
	body io.Reader,
	opts ReceiveOptions,
) (*models.PushReceiveResult, error) {
	branch := strings.TrimSpace(opts.Branch)
	if !IsValidBranchName(branch) {
		return nil, fmt.Errorf("invalid branch name %q", opts.Branch)
	}

	targetDataset := strings.TrimSpace(opts.TargetDataset)
	if !IsChildDatasetName(targetDataset) {
		return nil, fmt.Errorf(
			"invalid target dataset %q: must be a child dataset (e.g. <pool>/dataset_1), never a pool root",
			opts.TargetDataset,
		)
	}

	resumeToken := strings.TrimSpace(opts.ResumeToken)

	var decodedToken ResumeTokenInfo

	if resumeToken != "" {
		var err error

		decodedToken, err = ValidateReceiveResumeToken(ctx, runner, targetDataset, resumeToken)
		if err != nil {
			return nil, err
		}
	}

	manifest := opts.Manifest
	manifest.Branch = branch

	compat := CheckCompatibility(opts.ServerEnv, manifest)

	result := &models.PushReceiveResult{
		Branch:        branch,
		Dataset:       targetDataset,
		Resumed:       resumeToken != "",
		ResumeToken:   resumeToken,
		DryRun:        opts.DryRun,
		Compatible:    compat.Compatible,
		Compatibility: compat,
	}

	if !compat.Compatible {
		return result, CompatibilityError(compat)
	}

	if opts.DryRun {
		return result, nil
	}

	if runner == nil {
		return nil, fmt.Errorf("stream runner is not configured")
	}

	if body == nil {
		return nil, fmt.Errorf("ZFS stream body is required")
	}

	receiveOptions, err := BuildReceiveOptions(targetDataset, opts.Force)
	if err != nil {
		return nil, err
	}

	prevHeads, _ := ListLocalBranchHeads(ctx, runner, targetDataset)
	prevBranchHead, prevBranchProps := FindBranchHead(prevHeads, branch)

	streamRes, err := zfscmd.New(runner).Receive(ctx, receiveOptions, body, zfscmd.Progress{})
	if err != nil {
		// nothing reached zfs receive, so the dataset holds no resume state for this stream.
		if errors.Is(err, zfscmd.ErrReplicationStream) {
			return result, err
		}

		if streamRes != nil {
			result.BytesReceived = streamRes.BytesIn
		}

		if nextToken, tokErr := GetReceiveResumeToken(context.Background(), runner, targetDataset); tokErr == nil && nextToken != "" {
			result.ResumeToken = nextToken

			return result, fmt.Errorf("stream interrupted (resumable with receive_resume_token): %w", err)
		}

		result.ResumeToken = ""

		return result, fmt.Errorf("zfs receive failed: %w", err)
	}

	if streamRes != nil {
		result.BytesReceived = streamRes.BytesIn
	}

	refSnap := strings.TrimSpace(manifest.SnapshotName)
	if refSnap == "" && decodedToken.ToName != "" {
		refSnap = decodedToken.ToName
	}

	if refSnap != "" {
		localSnap, snapErr := deriveLocalSnapshotName(targetDataset, refSnap)
		if snapErr != nil {
			return result, snapErr
		}

		result.Snapshot = localSnap

		props := SanitizeReceivedProperties(manifest.DLEProperties, branch, "", manifest.DataStateAt)

		applied, propErr := ApplyDLEProperties(ctx, runner, localSnap, props)
		if propErr != nil {
			return result, fmt.Errorf("received snapshot %s but failed to apply dle properties: %w", localSnap, propErr)
		}

		result.PropertiesApplied = applied

		if err := AdvanceBranchHead(ctx, runner, prevBranchHead, prevBranchProps, localSnap, branch); err != nil {
			return result, fmt.Errorf("received snapshot %s but failed to advance branch head: %w", localSnap, err)
		}
	}

	return result, nil
}
