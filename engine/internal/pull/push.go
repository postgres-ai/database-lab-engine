/*
2026 © Postgres.ai
*/

package pull

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/zfscmd"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

var (
	// ErrPushPolicyDenied indicates the remote or local engine rejected a push due to governance policy.
	ErrPushPolicyDenied = errors.New("push denied by governance policy")
	// ErrPushIncompatible indicates the remote engine rejected a push due to compatibility issues.
	ErrPushIncompatible = errors.New("push target is incompatible with local snapshot")
)

// PushPolicyDeniedError preserves the raw JSON governance decision returned by a remote engine (HTTP 403).
type PushPolicyDeniedError struct {
	Message string
	RawBody []byte
}

// Error implements the error interface.
func (e *PushPolicyDeniedError) Error() string {
	if e.Message != "" {
		return e.Message
	}

	return ErrPushPolicyDenied.Error()
}

// Unwrap lets errors.Is match ErrPushPolicyDenied.
func (e *PushPolicyDeniedError) Unwrap() error {
	return ErrPushPolicyDenied
}

// SafeDialContext returns a DialContext function that enforces dial-time IP validation via
// net.Dialer.Control so DNS rebinding cannot reach loopback, RFC 1918 private, link-local,
// cloud metadata, or CGNAT addresses.
func SafeDialContext(allowLoopback func() bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return SafeDialContextWithPolicy(func() RemotePolicy {
		return RemotePolicy{AllowLoopback: allowLoopback != nil && allowLoopback()}
	})
}

// SafeDialContextWithPolicy returns a DialContext function that enforces dial-time IP validation
// according to the policy returned by policyFn.
func SafeDialContextWithPolicy(policyFn func() RemotePolicy) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout:   pullDialTimeout,
		KeepAlive: pullKeepAlive,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("blocked dial to invalid address %q: %w", address, err)
			}

			ip := net.ParseIP(host)
			if ip == nil {
				return fmt.Errorf("blocked dial to non-IP address %q", address)
			}

			var policy RemotePolicy
			if policyFn != nil {
				policy = policyFn()
			}

			return validateRemoteIPWithPolicy(ip, policy)
		},
	}

	return dialer.DialContext
}

func noPushRedirects(_ *http.Request, _ []*http.Request) error {
	return errors.New("redirects are disabled for push requests")
}

// newPushHTTPClient builds an SSRF-hardened HTTP client for outbound push requests with
// dial-time IP checks and redirects completely disabled so Verification-Token never leaks.
func newPushHTTPClient(allowLoopback func() bool) *http.Client {
	return newPushHTTPClientWithPolicy(func() RemotePolicy {
		return RemotePolicy{AllowLoopback: allowLoopback != nil && allowLoopback()}
	})
}

func newPushHTTPClientWithPolicy(policyFn func() RemotePolicy) *http.Client {
	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	} else {
		transport = &http.Transport{}
	}

	transport.Proxy = nil
	transport.DialContext = SafeDialContextWithPolicy(policyFn)

	return &http.Client{
		Transport:     transport,
		CheckRedirect: noPushRedirects,
	}
}

func (s *Syncer) pushHTTPClient() *http.Client {
	if s.HTTPClient != nil {
		cloned := *s.HTTPClient
		cloned.CheckRedirect = noPushRedirects

		return &cloned
	}

	return newPushHTTPClientWithPolicy(s.remotePolicy)
}

// Push orchestrates pushing a local branch snapshot to a configured remote engine:
// 1. Validates remote config and URL (dial-time SSRF protection, redirects disabled).
// 2. Calls the remote's POST /pull/push-plan with the local SnapshotManifest.
// 3. On dry_run (or remote incompatibility / policy denial), returns the compatibility plan cleanly.
// 4. Otherwise streams `zfs send -c [-I|-i base] localSnap` via an io.Pipe directly into the
// remote's POST /pull/receive with zero full-stream RAM buffering.
func (s *Syncer) Push(
	ctx context.Context,
	req models.PushRequest,
	manifest models.SnapshotManifest,
) (*models.PushResult, error) {
	startedAt := time.Now()

	if err := s.validatePushRequest(req); err != nil {
		return nil, err
	}

	remote, err := s.Remotes.GetRemote(req.Remote)
	if err != nil {
		return nil, err
	}

	if err := ValidateRemoteURLWithPolicy(remote.URL, s.remotePolicy()); err != nil {
		return nil, err
	}

	manifest, err = resolvePushManifestTarget(manifest, req)
	if err != nil {
		return nil, err
	}

	if (req.RequireMasked || s.effectiveLocalEnv().RequireMasked) && !manifest.MaskedOnly {
		return nil, &PushPolicyDeniedError{
			Message: "unmasked snapshot rejected: require_masked policy requires masked-only snapshots",
		}
	}

	mode, baseGUID, baseSnap, err := s.resolvePushSendMode(ctx, req, &manifest)
	if err != nil {
		return nil, err
	}

	token := ResolveToken(remote)
	client := s.pushHTTPClient()

	planRes, err := s.callRemotePushPlan(ctx, client, remote, token, req, manifest)
	if err != nil {
		if planRes != nil {
			compat := planRes.Compatibility

			return &models.PushResult{
				Remote:        remote.Name,
				Branch:        req.Branch,
				Mode:          mode,
				BaseGUID:      baseGUID,
				TargetGUID:    manifest.GUID,
				LocalSnapshot: manifest.SnapshotName,
				Dataset:       planRes.Dataset,
				DryRun:        req.DryRun,
				Compatible:    planRes.Compatible,
				Compatibility: &compat,
				Plan:          planRes,
				DurationMS:    time.Since(startedAt).Milliseconds(),
			}, err
		}

		return nil, err
	}

	if mode == models.PullModeFull && len(planRes.RemoteSnapshots) > 0 {
		if autoGUID, autoSnap, ok := s.negotiateAutoPushBase(ctx, &manifest, planRes.RemoteSnapshots); ok {
			mode = models.PullModeIncremental
			baseGUID = autoGUID
			baseSnap = autoSnap
		}
	}

	if req.DryRun {
		compat := planRes.Compatibility

		return &models.PushResult{
			Remote:        remote.Name,
			Branch:        req.Branch,
			Mode:          mode,
			BaseGUID:      baseGUID,
			TargetGUID:    manifest.GUID,
			LocalSnapshot: manifest.SnapshotName,
			Dataset:       planRes.Dataset,
			DryRun:        true,
			Compatible:    planRes.Compatible,
			Compatibility: &compat,
			Plan:          planRes,
			DurationMS:    time.Since(startedAt).Milliseconds(),
		}, nil
	}

	sendPlan := models.PullPlan{
		Remote:             remote.Name,
		Branch:             req.Branch,
		Mode:               mode,
		BaseGUID:           baseGUID,
		BaseSnapshot:       baseSnap,
		TargetGUID:         manifest.GUID,
		TargetSnapshot:     manifest.SnapshotName,
		TargetOrigin:       strings.TrimSpace(manifest.OriginSnapshot),
		ResumeToken:        strings.TrimSpace(req.ResumeToken),
		SkipIntermediaries: req.SkipIntermediaries,
	}

	recvRes, bytesOut, streamErr := s.streamPushToRemote(
		ctx, client, remote, token, req, manifest, sendPlan, planRes.Dataset,
	)
	if streamErr != nil {
		if recvRes != nil {
			compat := recvRes.Compatibility

			return &models.PushResult{
				Remote:           remote.Name,
				Branch:           req.Branch,
				Mode:             mode,
				BaseGUID:         baseGUID,
				TargetGUID:       manifest.GUID,
				LocalSnapshot:    manifest.SnapshotName,
				RemoteSnapshot:   recvRes.Snapshot,
				Dataset:          recvRes.Dataset,
				BytesTransferred: maxBytes(recvRes.BytesReceived, bytesOut),
				DurationMS:       time.Since(startedAt).Milliseconds(),
				Compatible:       recvRes.Compatible,
				Compatibility:    &compat,
				ResumeToken:      recvRes.ResumeToken,
				Plan:             recvRes,
			}, streamErr
		}

		return nil, streamErr
	}

	compat := recvRes.Compatibility

	return &models.PushResult{
		Remote:           remote.Name,
		Branch:           req.Branch,
		Mode:             mode,
		BaseGUID:         baseGUID,
		TargetGUID:       manifest.GUID,
		LocalSnapshot:    manifest.SnapshotName,
		RemoteSnapshot:   recvRes.Snapshot,
		Dataset:          recvRes.Dataset,
		BytesTransferred: maxBytes(recvRes.BytesReceived, bytesOut),
		DurationMS:       time.Since(startedAt).Milliseconds(),
		Compatible:       true,
		Compatibility:    &compat,
		ResumeToken:      recvRes.ResumeToken,
		Plan:             recvRes,
	}, nil
}

func (s *Syncer) validatePushRequest(req models.PushRequest) error {
	if s.Remotes == nil {
		return errors.New("remote store is not configured")
	}

	if s.StreamRunner == nil {
		return errors.New("stream runner is not configured")
	}

	if !IsValidRemoteName(req.Remote) {
		return fmt.Errorf("invalid remote name %q", req.Remote)
	}

	if !IsValidBranchName(req.Branch) {
		return fmt.Errorf("invalid branch name %q", req.Branch)
	}

	if target := strings.TrimSpace(req.TargetDataset); target != "" && !IsChildDatasetName(target) {
		return fmt.Errorf(
			"invalid target dataset %q: must be a child dataset (e.g. <pool>/dataset_1), never a pool root",
			req.TargetDataset,
		)
	}

	if snap := strings.TrimSpace(req.Snapshot); snap != "" && !IsValidSnapshotName(snap) {
		return fmt.Errorf("invalid snapshot name %q", req.Snapshot)
	}

	if baseGUID := strings.TrimSpace(req.BaseGUID); baseGUID != "" && !IsValidGUID(baseGUID) {
		return fmt.Errorf("invalid base_guid %q", req.BaseGUID)
	}

	if tok := strings.TrimSpace(req.ResumeToken); tok != "" && !IsValidResumeToken(tok) {
		return fmt.Errorf("invalid resume_token %q", req.ResumeToken)
	}

	return nil
}

func resolvePushManifestTarget(manifest models.SnapshotManifest, req models.PushRequest) (models.SnapshotManifest, error) {
	manifest.Branch = req.Branch

	if requestedSnap := strings.TrimSpace(req.Snapshot); requestedSnap != "" && requestedSnap != manifest.SnapshotName {
		matched := false

		for _, entry := range manifest.AvailableSnapshots {
			if entry.SnapshotName == requestedSnap {
				manifest = SelectSnapshotEntry(manifest, entry)
				matched = true

				break
			}
		}

		if !matched {
			return models.SnapshotManifest{}, fmt.Errorf(
				"snapshot %q not found in branch %q manifest",
				requestedSnap,
				req.Branch,
			)
		}
	}

	if !IsValidSnapshotName(manifest.SnapshotName) {
		return models.SnapshotManifest{}, fmt.Errorf("local manifest has invalid snapshot name %q", manifest.SnapshotName)
	}

	if tok := strings.TrimSpace(req.ResumeToken); tok != "" {
		branchDataset, _, _ := strings.Cut(manifest.SnapshotName, "@")

		decoded, err := ValidateResumeTokenForBranch(tok, branchDataset, manifest)
		if err != nil {
			return models.SnapshotManifest{}, fmt.Errorf("invalid push resume_token: %w", err)
		}

		if decoded.ToName != manifest.SnapshotName {
			return models.SnapshotManifest{}, fmt.Errorf(
				"resume_token snapshot %q does not match target snapshot %q",
				decoded.ToName,
				manifest.SnapshotName,
			)
		}

		if manifest.GUID != "" && decoded.ToGUID != "" && decoded.ToGUID != manifest.GUID {
			return models.SnapshotManifest{}, fmt.Errorf(
				"resume_token GUID %q does not match target snapshot GUID %q",
				decoded.ToGUID,
				manifest.GUID,
			)
		}
	}

	return manifest, nil
}

func (s *Syncer) resolvePushSendMode(
	ctx context.Context,
	req models.PushRequest,
	manifest *models.SnapshotManifest,
) (models.PullMode, string, string, error) {
	if strings.TrimSpace(req.ResumeToken) != "" {
		return models.PullModeResume, "", "", nil
	}

	baseGUID := strings.TrimSpace(req.BaseGUID)
	if baseGUID == "" {
		return models.PullModeFull, "", "", nil
	}

	targetDataset := SnapshotDataset(manifest.SnapshotName)
	targetOrigin := strings.TrimSpace(manifest.OriginSnapshot)

	resolveOrigin := func() string {
		if targetOrigin == "" {
			targetOrigin = ReadDatasetOrigin(ctx, s.StreamRunner, targetDataset)
			manifest.OriginSnapshot = targetOrigin
		}

		return targetOrigin
	}

	for _, entry := range manifest.AvailableSnapshots {
		if entry.GUID == baseGUID && IsValidSnapshotName(entry.SnapshotName) {
			if !isValidIncrementalBase(entry.SnapshotName, manifest.SnapshotName, targetOrigin) {
				if !isValidIncrementalBase(entry.SnapshotName, manifest.SnapshotName, resolveOrigin()) {
					return "", "", "", fmt.Errorf(
						"base_guid %q (%s) and target snapshot (%s) belong to different ZFS datasets",
						baseGUID,
						entry.SnapshotName,
						manifest.SnapshotName,
					)
				}
			}

			return models.PullModeIncremental, baseGUID, entry.SnapshotName, nil
		}
	}

	if IsValidDatasetName(targetDataset) {
		if localSnaps, err := ListLocalSnapshots(ctx, s.StreamRunner, targetDataset); err == nil {
			if localSnap := findLocalSnapshotByGUID(localSnaps, baseGUID); localSnap != "" {
				if isValidIncrementalBase(localSnap, manifest.SnapshotName, targetOrigin) {
					return models.PullModeIncremental, baseGUID, localSnap, nil
				}
			}
		}
	}

	if originDS := SnapshotDataset(resolveOrigin()); IsValidDatasetName(originDS) && originDS != targetDataset {
		if originSnaps, err := ListLocalSnapshots(ctx, s.StreamRunner, originDS); err == nil {
			if localSnap := findLocalSnapshotByGUID(originSnaps, baseGUID); localSnap == targetOrigin {
				return models.PullModeIncremental, baseGUID, localSnap, nil
			}
		}
	}

	return "", "", "", fmt.Errorf("base_guid %q not found among local snapshots", baseGUID)
}

func (s *Syncer) negotiateAutoPushBase(
	ctx context.Context,
	manifest *models.SnapshotManifest,
	remoteSnapshots []models.SnapshotEntry,
) (string, string, bool) {
	remoteByGUID := make(map[string]LocalSnapshot, len(remoteSnapshots))

	for _, entry := range remoteSnapshots {
		if IsValidGUID(entry.GUID) {
			remoteByGUID[entry.GUID] = LocalSnapshot{
				GUID:     entry.GUID,
				Name:     entry.SnapshotName,
				Creation: entry.Creation,
			}
		}
	}

	if len(remoteByGUID) == 0 {
		return "", "", false
	}

	targetDataset := SnapshotDataset(manifest.SnapshotName)
	targetOrigin := strings.TrimSpace(manifest.OriginSnapshot)

	if targetOrigin == "" {
		targetOrigin = ReadDatasetOrigin(ctx, s.StreamRunner, targetDataset)
		manifest.OriginSnapshot = targetOrigin
	}

	localCandidates := manifest.AvailableSnapshots
	if len(localCandidates) == 0 {
		if IsValidDatasetName(targetDataset) && s.StreamRunner != nil {
			if snaps, err := ListLocalSnapshots(ctx, s.StreamRunner, targetDataset); err == nil {
				localCandidates = make([]models.SnapshotEntry, 0, len(snaps)+1)

				for _, sn := range snaps {
					localCandidates = append(localCandidates, models.SnapshotEntry{
						GUID:         sn.GUID,
						SnapshotName: sn.Name,
						Creation:     sn.Creation,
					})
				}
			}

			if originDS := SnapshotDataset(targetOrigin); IsValidDatasetName(originDS) && originDS != targetDataset {
				if originSnaps, err := ListLocalSnapshots(ctx, s.StreamRunner, originDS); err == nil {
					for _, sn := range originSnaps {
						if sn.Name == targetOrigin {
							localCandidates = append(localCandidates, models.SnapshotEntry{
								GUID:         sn.GUID,
								SnapshotName: sn.Name,
								Creation:     sn.Creation,
							})

							break
						}
					}
				}
			}
		}
	}

	base, ok := findLatestCommonBase(remoteByGUID, localCandidates, manifest.GUID, manifest.SnapshotName, targetOrigin)
	if !ok {
		return "", "", false
	}

	return base.GUID, base.SnapshotName, true
}

func (s *Syncer) callRemotePushPlan(
	ctx context.Context,
	client *http.Client,
	remote models.RemoteConfig,
	token string,
	req models.PushRequest,
	manifest models.SnapshotManifest,
) (*models.PushReceiveResult, error) {
	manifestCopy := manifest
	planReq := models.PushPlanRequest{
		Branch:           req.Branch,
		TargetDataset:    strings.TrimSpace(req.TargetDataset),
		SnapshotName:     manifest.SnapshotName,
		SnapshotGUID:     manifest.GUID,
		BaseGUID:         strings.TrimSpace(req.BaseGUID),
		ResumeToken:      strings.TrimSpace(req.ResumeToken),
		Force:            req.Force,
		Arch:             manifest.Arch,
		PGMajor:          manifest.PGMajor,
		PGMinor:          manifest.PGMinor,
		GlibcVersion:     manifest.GlibcVersion,
		CollationVersion: manifest.CollationVersion,
		ZFSFeatures:      append([]string(nil), manifest.ZFSFeatures...),
		MaskedOnly:       manifest.MaskedOnly,
		MaskingPolicySHA: manifest.MaskingPolicySHA,
		HasBRTSubclones:  manifest.HasBRTSubclones,
		DataStateAt:      manifest.DataStateAt,
		DLEProperties:    manifest.DLEProperties,
		Manifest:         &manifestCopy,
	}

	payload, err := json.Marshal(planReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal push-plan request: %w", err)
	}

	endpoint := fmt.Sprintf("%s/pull/push-plan", strings.TrimRight(remote.URL, "/"))

	ctx, cancel := context.WithTimeout(ctx, responseTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("failed to create push-plan request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")

	if token != "" {
		httpReq.Header.Set(verificationTokenHeader, token)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to contact remote push-plan endpoint %s: %w", endpoint, err)
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to read remote push-plan response: %w", err)
	}

	return parseRemotePushResponse(resp.StatusCode, body, "push-plan")
}

func (s *Syncer) streamPushToRemote(
	ctx context.Context,
	client *http.Client,
	remote models.RemoteConfig,
	token string,
	req models.PushRequest,
	manifest models.SnapshotManifest,
	sendPlan models.PullPlan,
	plannedDataset string,
) (*models.PushReceiveResult, int64, error) {
	sendOptions, err := BuildSendOptions(sendPlan)
	if err != nil {
		return nil, 0, err
	}

	q := url.Values{}
	q.Set("branch", req.Branch)

	targetDataset := strings.TrimSpace(req.TargetDataset)
	if targetDataset == "" {
		targetDataset = strings.TrimSpace(plannedDataset)
	}

	if targetDataset != "" {
		q.Set("target_dataset", targetDataset)
	}

	if req.Force {
		q.Set("force", "true")
	}

	if tok := strings.TrimSpace(req.ResumeToken); tok != "" {
		q.Set("resume_token", tok)
	}

	endpoint := fmt.Sprintf("%s/pull/receive?%s", strings.TrimRight(remote.URL, "/"), q.Encode())

	pr, pw := io.Pipe()

	sendCtx, cancelSend := context.WithCancel(ctx)
	defer cancelSend()

	type sendOutcome struct {
		res *runners.StreamResult
		err error
	}

	sendCh := make(chan sendOutcome, 1)

	go func() {
		res, runErr := zfscmd.New(s.StreamRunner).Send(sendCtx, sendOptions, pw, zfscmd.Progress{})
		if runErr != nil {
			_ = pw.CloseWithError(runErr)
		} else {
			_ = pw.Close()
		}

		sendCh <- sendOutcome{res: res, err: runErr}
	}()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, pr)
	if err != nil {
		cancelSend()

		_ = pr.Close()

		<-sendCh

		return nil, 0, fmt.Errorf("failed to create push receive request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/octet-stream")

	if token != "" {
		httpReq.Header.Set(verificationTokenHeader, token)
	}

	ApplyPushManifestHeaders(httpReq.Header, manifest, sendPlan.Mode)

	resp, httpErr := client.Do(httpReq)
	if httpErr != nil {
		cancelSend()

		_ = pr.Close()
		sendOut := <-sendCh

		var bytesOut int64
		if sendOut.res != nil {
			bytesOut = sendOut.res.BytesOut
		}

		if sendOut.err != nil {
			return nil, bytesOut, fmt.Errorf("zfs send failed: %w", sendOut.err)
		}

		return nil, bytesOut, fmt.Errorf("failed to stream push to %s: %w", endpoint, httpErr)
	}

	defer func() { _ = resp.Body.Close() }()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes))

	cancelSend()

	_ = pr.Close()
	sendOut := <-sendCh

	var bytesOut int64
	if sendOut.res != nil {
		bytesOut = sendOut.res.BytesOut
	}

	if readErr != nil {
		return nil, bytesOut, fmt.Errorf("failed to read remote receive response: %w", readErr)
	}

	recvRes, parseErr := parseRemotePushResponse(resp.StatusCode, body, "receive")
	if parseErr != nil {
		return recvRes, bytesOut, parseErr
	}

	if sendOut.err != nil {
		return recvRes, bytesOut, fmt.Errorf("zfs send failed: %w", sendOut.err)
	}

	return recvRes, bytesOut, nil
}

func parseRemotePushResponse(statusCode int, body []byte, opName string) (*models.PushReceiveResult, error) {
	switch statusCode {
	case http.StatusForbidden:
		return nil, &PushPolicyDeniedError{
			Message: extractRemoteErrorMessage(body, fmt.Sprintf("remote %s denied with HTTP 403", opName)),
			RawBody: append([]byte(nil), body...),
		}

	case http.StatusConflict:
		var conflict models.PushReceiveError
		if json.Unmarshal(body, &conflict) == nil {
			switch conflict.Code {
			case models.PullCodeBranchOwnedLocally:
				return nil, wrapRemoteError(ErrBranchOwnedLocally, conflict.Message)
			case models.PullCodePartialReceiveExists:
				return nil, wrapRemoteError(ErrPartialReceiveExists, conflict.Message)
			}
		}

		var planRes models.PushReceiveResult
		if err := json.Unmarshal(body, &planRes); err == nil {
			planRes.Compatible = false

			if compatErr := CompatibilityError(planRes.Compatibility); compatErr != nil {
				return &planRes, fmt.Errorf("%w: %w", ErrPushIncompatible, compatErr)
			}

			return &planRes, ErrPushIncompatible
		}

		return nil, fmt.Errorf("%w: %s", ErrPushIncompatible, extractRemoteErrorMessage(body, "incompatible snapshot"))

	case http.StatusOK:
		var res models.PushReceiveResult
		if err := json.Unmarshal(body, &res); err != nil {
			return nil, fmt.Errorf("failed to parse remote %s response: %w", opName, err)
		}

		if !res.Compatible {
			if compatErr := CompatibilityError(res.Compatibility); compatErr != nil {
				return &res, fmt.Errorf("%w: %w", ErrPushIncompatible, compatErr)
			}

			return &res, ErrPushIncompatible
		}

		return &res, nil

	default:
		return parseRemotePushFailure(statusCode, body, opName)
	}
}

// parseRemotePushFailure turns an error response of a remote push endpoint into the outcome the caller
// acts on: a resume token to continue from, a resumed stream that ended before the head, a target that
// is busy with another receive, or a plain failure.
func parseRemotePushFailure(statusCode int, body []byte, opName string) (*models.PushReceiveResult, error) {
	// a body of another shape leaves every field empty and is a plain failure.
	var remoteErr models.PushReceiveError

	_ = json.Unmarshal(body, &remoteErr)

	msg := strings.TrimSpace(remoteErr.Message)

	partial := &models.PushReceiveResult{
		Branch:        remoteErr.Branch,
		Dataset:       remoteErr.Dataset,
		Snapshot:      remoteErr.Snapshot,
		BytesReceived: remoteErr.BytesReceived,
		ResumeToken:   strings.TrimSpace(remoteErr.ResumeToken),
		Compatible:    true,
	}

	switch {
	case remoteErr.Code == models.PullCodeResumeEndedBeforeHead:
		partial.Resumed = true
		partial.ResumeToken = ""

		return partial, wrapRemoteError(ErrResumeEndedBeforeHead, msg)

	case remoteErr.Code == models.PullCodeReceiveInProgress:
		return nil, wrapRemoteError(ErrReceiveInProgress, msg)

	case partial.ResumeToken != "":
		if msg == "" {
			msg = fmt.Sprintf("remote %s interrupted (HTTP %d)", opName, statusCode)
		}

		return partial, errors.New(msg)
	}

	if msg == "" {
		msg = extractRemoteErrorMessage(body, fmt.Sprintf("remote %s failed with HTTP %d (%s)",
			opName, statusCode, http.StatusText(statusCode)))
	}

	return nil, errors.New(msg)
}

// wrapRemoteError returns sentinel with the message of the remote. An engine that wrapped the same error
// sends a message that starts with the text of the sentinel, which is then not repeated.
func wrapRemoteError(sentinel error, remoteMessage string) error {
	if rest, ok := strings.CutPrefix(remoteMessage, sentinel.Error()); ok {
		return fmt.Errorf("%w%s", sentinel, rest)
	}

	if remoteMessage == "" {
		return sentinel
	}

	return fmt.Errorf("%w: %s", sentinel, remoteMessage)
}

func extractRemoteErrorMessage(body []byte, fallback string) string {
	var payload struct {
		Message string `json:"message"`
		Reason  string `json:"reason"`
	}

	if err := json.Unmarshal(body, &payload); err == nil {
		if msg := strings.TrimSpace(payload.Message); msg != "" {
			return msg
		}

		if reason := strings.TrimSpace(payload.Reason); reason != "" {
			return reason
		}
	}

	return fallback
}

func maxBytes(a, b int64) int64 {
	if a > b {
		return a
	}

	return b
}
