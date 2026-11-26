/*
2026 © Postgres.ai
*/

package pull

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const verificationTokenHeader = "Verification-Token"

// Syncer orchestrates HTTPS-streaming incremental ZFS pulls from a remote DBLab instance.
type Syncer struct {
	Remotes          *RemoteStore
	StreamRunner     runners.StreamRunner
	HTTPClient       *http.Client
	LocalEnv         LocalEnv
	DefaultDataset   string
	HoldTTL          time.Duration
	CreateBookmarks  bool
	ForceReceive     bool
	ProgressInterval int64
}

// NewSyncer creates a Syncer with sensible defaults.
func NewSyncer(
	remotes *RemoteStore,
	streamRunner runners.StreamRunner,
	localEnv LocalEnv,
	defaultDataset string,
) *Syncer {
	return &Syncer{
		Remotes:        remotes,
		StreamRunner:   streamRunner,
		HTTPClient:     &http.Client{},
		LocalEnv:       localEnv,
		DefaultDataset: defaultDataset,
		HoldTTL:        DefaultHoldTTL,
	}
}

// Pull fetches the remote branch manifest, enforces compatibility checks, negotiates a GUID-based
// incremental/resumable/full transfer plan, streams directly into `zfs receive -s`, re-applies
// `dle:*` properties, and updates the local pull hold.
func (s *Syncer) Pull(
	ctx context.Context,
	req models.PullRequest,
	onProgress runners.ProgressFunc,
) (*models.PullResult, error) {
	startedAt := time.Now()

	if s.Remotes == nil {
		return nil, fmt.Errorf("remote store is not configured")
	}

	if s.StreamRunner == nil {
		return nil, fmt.Errorf("stream runner is not configured")
	}

	if !IsValidRemoteName(req.Remote) {
		return nil, fmt.Errorf("invalid remote name %q", req.Remote)
	}

	if !IsValidBranchName(req.Branch) {
		return nil, fmt.Errorf("invalid branch name %q", req.Branch)
	}

	targetDataset := strings.TrimSpace(req.TargetDataset)
	if targetDataset == "" {
		targetDataset = s.DefaultDataset
	}

	if !IsValidDatasetName(targetDataset) {
		return nil, fmt.Errorf("invalid target dataset %q", targetDataset)
	}

	remote, err := s.Remotes.GetRemote(req.Remote)
	if err != nil {
		return nil, err
	}

	token := ResolveToken(remote)

	manifest, err := s.fetchManifest(ctx, remote, token, req.Branch)
	if err != nil {
		return nil, err
	}

	effectiveEnv := s.LocalEnv
	if req.RequireMasked {
		effectiveEnv.RequireMasked = true
	}

	compat := CheckCompatibility(effectiveEnv, manifest)

	localSnaps, err := ListLocalSnapshots(ctx, s.StreamRunner, targetDataset)
	if err != nil {
		return nil, err
	}

	resumeToken, err := GetReceiveResumeToken(ctx, s.StreamRunner, targetDataset)
	if err != nil {
		return nil, err
	}

	plan, err := NegotiatePlan(remote.Name, localSnaps, resumeToken, manifest, compat)
	if err != nil {
		return &models.PullResult{
			Remote:     remote.Name,
			Branch:     req.Branch,
			TargetGUID: manifest.GUID,
			Plan:       &plan,
			DurationMS: time.Since(startedAt).Milliseconds(),
		}, err
	}

	if req.DryRun {
		return &models.PullResult{
			Remote:     remote.Name,
			Branch:     req.Branch,
			Mode:       plan.Mode,
			BaseGUID:   plan.BaseGUID,
			TargetGUID: plan.TargetGUID,
			Plan:       &plan,
			DurationMS: time.Since(startedAt).Milliseconds(),
		}, nil
	}

	if plan.Mode == models.PullModeNoop {
		return &models.PullResult{
			Remote:        remote.Name,
			Branch:        req.Branch,
			Mode:          models.PullModeNoop,
			BaseGUID:      plan.BaseGUID,
			TargetGUID:    plan.TargetGUID,
			LocalSnapshot: plan.BaseSnapshot,
			Plan:          &plan,
			DurationMS:    time.Since(startedAt).Milliseconds(),
		}, nil
	}

	bytesTransferred, err := s.streamToLocalReceive(ctx, remote, token, effectiveEnv, plan, targetDataset, onProgress)
	if err != nil {
		// Inspect whether ZFS persisted a receive_resume_token for retry.
		if nextToken, tokenErr := GetReceiveResumeToken(context.Background(), s.StreamRunner, targetDataset); tokenErr == nil && nextToken != "" {
			return &models.PullResult{
				Remote:           remote.Name,
				Branch:           req.Branch,
				Mode:             plan.Mode,
				BaseGUID:         plan.BaseGUID,
				TargetGUID:       plan.TargetGUID,
				BytesTransferred: bytesTransferred,
				Resumed:          plan.Mode == models.PullModeResume,
				Plan:             &plan,
				DurationMS:       time.Since(startedAt).Milliseconds(),
			}, fmt.Errorf("stream interrupted (resumable with receive_resume_token): %w", err)
		}

		return nil, err
	}

	localSnapshot, err := deriveLocalSnapshotName(targetDataset, manifest.SnapshotName)
	if err != nil {
		return nil, err
	}

	sourceDataset, _, _ := strings.Cut(manifest.SnapshotName, "@")
	props := RewritePoolReferences(manifest.DLEProperties, sourceDataset, targetDataset)
	props = MergeBranchProperty(props, req.Branch)
	if manifest.DataStateAt != "" && props[dataStateAtKey] == "" {
		props[dataStateAtKey] = manifest.DataStateAt
	}

	propsApplied, err := ApplyDLEProperties(ctx, s.StreamRunner, localSnapshot, props)
	if err != nil {
		return nil, fmt.Errorf("received snapshot %s but failed to apply dle properties: %w", localSnapshot, err)
	}

	// Place a pull hold on the new snapshot and rotate off the prior local base snapshot.
	prevLocalSnap := findLocalSnapshotByGUID(localSnaps, plan.BaseGUID)
	holdMgr := NewHoldManager(s.StreamRunner)
	holdTag, err := holdMgr.RotateHold(ctx, prevLocalSnap, localSnapshot, remote.Name, s.CreateBookmarks)
	if err != nil {
		return nil, fmt.Errorf("received snapshot %s but failed to update pull hold: %w", localSnapshot, err)
	}

	return &models.PullResult{
		Remote:            remote.Name,
		Branch:            req.Branch,
		Mode:              plan.Mode,
		BaseGUID:          plan.BaseGUID,
		TargetGUID:        plan.TargetGUID,
		LocalSnapshot:     localSnapshot,
		BytesTransferred:  bytesTransferred,
		Resumed:           plan.Mode == models.PullModeResume,
		PropertiesApplied: propsApplied,
		HoldTag:           holdTag,
		DurationMS:        time.Since(startedAt).Milliseconds(),
		Plan:              &plan,
	}, nil
}

func (s *Syncer) httpClient() *http.Client {
	if s.HTTPClient != nil {
		return s.HTTPClient
	}

	return http.DefaultClient
}

func (s *Syncer) fetchManifest(
	ctx context.Context,
	remote models.RemoteConfig,
	token string,
	branch string,
) (models.SnapshotManifest, error) {
	endpoint := fmt.Sprintf("%s/pull/manifest/%s", strings.TrimRight(remote.URL, "/"), url.PathEscape(branch))

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return models.SnapshotManifest{}, fmt.Errorf("failed to create manifest request: %w", err)
	}

	if token != "" {
		httpReq.Header.Set(verificationTokenHeader, token)
	}

	resp, err := s.httpClient().Do(httpReq)
	if err != nil {
		return models.SnapshotManifest{}, fmt.Errorf("failed to fetch remote manifest from %s: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return models.SnapshotManifest{}, fmt.Errorf("failed to read manifest response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return models.SnapshotManifest{}, fmt.Errorf("remote manifest request failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	return UnmarshalManifest(body)
}

func (s *Syncer) streamToLocalReceive(
	ctx context.Context,
	remote models.RemoteConfig,
	token string,
	env LocalEnv,
	plan models.PullPlan,
	targetDataset string,
	onProgress runners.ProgressFunc,
) (int64, error) {
	recvArgs, err := BuildReceiveArgs(targetDataset, s.ForceReceive)
	if err != nil {
		return 0, err
	}

	q := url.Values{}
	q.Set("branch", plan.Branch)
	q.Set("target_guid", plan.TargetGUID)
	if plan.BaseGUID != "" {
		q.Set("base_guid", plan.BaseGUID)
	}
	if plan.ResumeToken != "" {
		q.Set("resume_token", plan.ResumeToken)
	}

	endpoint := fmt.Sprintf("%s/pull/stream?%s", strings.TrimRight(remote.URL, "/"), q.Encode())

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to create stream request: %w", err)
	}

	if token != "" {
		httpReq.Header.Set(verificationTokenHeader, token)
	}

	ApplyEnvHeaders(httpReq.Header, env)

	resp, err := s.httpClient().Do(httpReq)
	if err != nil {
		return 0, fmt.Errorf("failed to open remote ZFS stream: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		return 0, fmt.Errorf("remote stream rejected (%d): %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	res, err := s.StreamRunner.RunStream(ctx, "zfs", recvArgs, runners.StreamOptions{
		Stdin:            resp.Body,
		OnProgress:       onProgress,
		ProgressInterval: s.ProgressInterval,
	})
	if err != nil {
		var bytesIn int64
		if res != nil {
			bytesIn = res.BytesIn
		}

		return bytesIn, fmt.Errorf("zfs receive failed: %w", err)
	}

	return res.BytesIn, nil
}

func deriveLocalSnapshotName(targetDataset, remoteSnapshot string) (string, error) {
	_, snapSuffix, ok := strings.Cut(remoteSnapshot, "@")
	if !ok || snapSuffix == "" {
		return "", fmt.Errorf("remote snapshot %q missing @ suffix", remoteSnapshot)
	}

	localSnap := targetDataset + "@" + snapSuffix
	if !IsValidSnapshotName(localSnap) {
		return "", fmt.Errorf("derived invalid local snapshot name %q", localSnap)
	}

	return localSnap, nil
}

func findLocalSnapshotByGUID(snaps []LocalSnapshot, guid string) string {
	if guid == "" {
		return ""
	}

	for _, s := range snaps {
		if s.GUID == guid {
			return s.Name
		}
	}

	return ""
}
