/*
2026 © Postgres.ai
*/

package pull

import (
	"context"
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
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	verificationTokenHeader = "Verification-Token"
	maxManifestBytes        = 4 << 20
	maxErrorBodyBytes       = 16 * 1024
	pullDialTimeout         = 30 * time.Second
	pullKeepAlive           = 30 * time.Second
	// defaultResponseTimeout is the longest a remote may take to answer a request that is not a data
	// stream, body included. Building a manifest or a push plan takes seconds.
	defaultResponseTimeout = 2 * time.Minute
)

// responseTimeout bounds every exchange with a remote except the data streams, which have no deadline.
var responseTimeout = defaultResponseTimeout

// ErrNonFastForward is returned when a pull would move a local branch head to a snapshot
// whose remote history does not include the current local branch head without Force enabled.
var ErrNonFastForward = errors.New("non-fast-forward branch update")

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
	AllowLoopback    bool
	ProgressInterval int64
}

// NewSyncer creates a Syncer with sensible defaults and an SSRF-hardened HTTP client.
func NewSyncer(
	remotes *RemoteStore,
	streamRunner runners.StreamRunner,
	localEnv LocalEnv,
	defaultDataset string,
) *Syncer {
	s := &Syncer{
		Remotes:        remotes,
		StreamRunner:   streamRunner,
		LocalEnv:       localEnv,
		DefaultDataset: DefaultReceiveDataset(defaultDataset),
		HoldTTL:        DefaultHoldTTL,
	}
	s.HTTPClient = newPullHTTPClient(s.allowLoopback)

	return s
}

func noPullRedirects(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// newPullHTTPClient builds an HTTP client that enforces dial-time IP checks via net.Dialer.Control
// and disables redirects so Verification-Token is never forwarded to a redirect target.
func newPullHTTPClient(allowLoopback func() bool) *http.Client {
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

			allow := allowLoopback != nil && allowLoopback()

			return validateRemoteIP(ip, allow)
		},
	}

	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	} else {
		transport = &http.Transport{}
	}

	transport.DialContext = dialer.DialContext

	return &http.Client{
		Transport:     transport,
		CheckRedirect: noPullRedirects,
	}
}

// Pull fetches the remote branch manifest, enforces compatibility and fast-forward checks,
// negotiates a GUID-based incremental/resumable/full transfer plan, streams directly into
// `zfs receive -s -u -x ...`, applies sanitized `dle:*` properties, advances the branch pointer,
// and rotates the local pull hold.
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
		targetDataset = DefaultReceiveDataset(s.DefaultDataset)
	}

	if !IsChildDatasetName(targetDataset) {
		return nil, fmt.Errorf(
			"invalid target dataset %q: must be a child dataset (e.g. <pool>/dataset_1), never a pool root",
			targetDataset,
		)
	}

	remote, err := s.Remotes.GetRemote(req.Remote)
	if err != nil {
		return nil, err
	}

	if err := ValidateRemoteURL(remote.URL, s.allowLoopback()); err != nil {
		return nil, err
	}

	token := ResolveToken(remote)

	holdMgr := NewHoldManager(s.StreamRunner)

	if !req.DryRun {
		// the lock is held until Pull returns. The manifest fetch is bounded by responseTimeout; the stream
		// has no deadline of its own, so a remote that stops sending without closing the connection keeps
		// the target locked until the request ends or the engine restarts.
		release, err := LockReceive(targetDataset, LockHolderPull)
		if err != nil {
			return nil, err
		}

		defer release()

		// Sweep expired pull holds/bookmarks best-effort before starting sync.
		if _, cleanErr := holdMgr.CleanupExpired(ctx, targetDataset, s.HoldTTL, time.Time{}); cleanErr != nil {
			log.Warn(fmt.Sprintf("pull hold cleanup warning for %s: %v", targetDataset, cleanErr))
		}

		if err := CompletePendingReceive(ctx, s.StreamRunner, targetDataset); err != nil {
			return nil, err
		}
	}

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

	branchHeads, err := ListLocalBranchHeads(ctx, s.StreamRunner, targetDataset)
	if err != nil {
		return nil, err
	}

	prevBranchHead, prevBranchProps := FindBranchHead(branchHeads, req.Branch)

	resumeToken, err := GetReceiveResumeToken(ctx, s.StreamRunner, targetDataset)
	if err != nil {
		return nil, err
	}

	force := req.Force || s.ForceReceive
	staleResume := false
	effectiveResumeToken := resumeToken

	if resumeToken != "" && force {
		decoded, decErr := DecodeResumeToken(resumeToken)
		if decErr != nil {
			staleResume = true
		}

		if decErr == nil {
			staleResume = resumeTokenMismatchesManifest(decoded, manifest)
		}

		if staleResume {
			effectiveResumeToken = ""
		}
	}

	plan, err := NegotiatePlan(remote.Name, localSnaps, effectiveResumeToken, manifest, compat)
	if err != nil {
		return &models.PullResult{
			Remote:     remote.Name,
			Branch:     req.Branch,
			TargetGUID: manifest.GUID,
			Plan:       &plan,
			DurationMS: time.Since(startedAt).Milliseconds(),
		}, err
	}

	plan.SkipIntermediaries = req.SkipIntermediaries

	if err := checkFastForward(req.Branch, prevBranchHead, localSnaps, manifest, force); err != nil {
		return &models.PullResult{
			Remote:     remote.Name,
			Branch:     req.Branch,
			Mode:       plan.Mode,
			BaseGUID:   plan.BaseGUID,
			TargetGUID: plan.TargetGUID,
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

	if staleResume {
		if abortErr := AbortReceive(ctx, s.StreamRunner, targetDataset); abortErr != nil {
			return nil, abortErr
		}
	}

	window, err := openReceiveWindow(ctx, s.StreamRunner, targetDataset)
	if err != nil {
		return nil, err
	}

	bytesTransferred, err := s.streamToLocalReceive(ctx, remote, token, effectiveEnv, plan, targetDataset, force, onProgress)

	// an interrupted stream leaves the snapshots it completed, and a resume sends only the one it stopped in.
	added, markErr := window.close(ctx, s.StreamRunner)

	if err != nil {
		if markErr != nil {
			err = fmt.Errorf("%w; %v", err, markErr)
		}

		// Inspect whether ZFS persisted a receive_resume_token for retry.
		nextToken, tokenErr := GetReceiveResumeToken(context.Background(), s.StreamRunner, targetDataset)
		if tokenErr == nil && nextToken != "" {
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

	if markErr != nil {
		return nil, markErr
	}

	if len(added) == 0 {
		return nil, fmt.Errorf("zfs receive into %s finished but added no snapshot", targetDataset)
	}

	// a token that cannot be decoded names nothing, and the manifest snapshot is then expected.
	var resumed ResumeTokenInfo
	if plan.Mode == models.PullModeResume {
		resumed, _ = DecodeResumeToken(plan.ResumeToken)
	}

	// a receive that finished consumed the token it resumed from.
	plan.ResumeToken = ""

	localSnapshot, err := receivedHead(targetDataset, manifest.SnapshotName, resumed, added)
	if err != nil {
		return nil, err
	}

	if !manifestDescribes(targetDataset, manifest.SnapshotName, localSnapshot) {
		return &models.PullResult{
			Remote:           remote.Name,
			Branch:           req.Branch,
			Mode:             plan.Mode,
			BaseGUID:         plan.BaseGUID,
			TargetGUID:       plan.TargetGUID,
			LocalSnapshot:    localSnapshot,
			BytesTransferred: bytesTransferred,
			Resumed:          true,
			DurationMS:       time.Since(startedAt).Milliseconds(),
			Plan:             &plan,
		}, fmt.Errorf("%w: received %s into %s, the branch head is %s; pull again to receive the rest",
			ErrResumeEndedBeforeHead, localSnapshot, targetDataset, manifest.SnapshotName)
	}

	// Only link dle:parent when the base snapshot is verified to exist locally; never copy foreign parent/child IDs.
	prevLocalSnap := findLocalSnapshotByGUID(localSnaps, plan.BaseGUID)
	props := SanitizeReceivedProperties(manifest.DLEProperties, req.Branch, prevLocalSnap, manifest.DataStateAt)

	propsApplied, err := ApplyDLEProperties(ctx, s.StreamRunner, localSnapshot, props)
	if err != nil {
		return nil, fmt.Errorf("received snapshot %s but failed to apply dle properties: %w", localSnapshot, err)
	}

	if prevLocalSnap != "" && prevLocalSnap != localSnapshot {
		if err := LinkLocalChild(ctx, s.StreamRunner, prevLocalSnap, localSnapshot); err != nil {
			log.Warn(fmt.Sprintf("failed to link dle:child on %s: %v", prevLocalSnap, err))
		}
	}

	// Advance branch pointer by removing req.Branch from the previous branch head snapshot.
	if err := AdvanceBranchHead(ctx, s.StreamRunner, prevBranchHead, prevBranchProps, localSnapshot, req.Branch); err != nil {
		return nil, fmt.Errorf("received snapshot %s but failed to advance branch head: %w", localSnapshot, err)
	}

	// Place a pull hold on the new snapshot and rotate off the prior local base snapshot.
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

func resumeTokenMismatchesManifest(decoded ResumeTokenInfo, manifest models.SnapshotManifest) bool {
	if decoded.ToGUID != "" && manifest.GUID != "" {
		return decoded.ToGUID != manifest.GUID
	}

	return decoded.ToName != manifest.SnapshotName
}

func (s *Syncer) allowLoopback() bool {
	if s.AllowLoopback {
		return true
	}

	return s.Remotes != nil && s.Remotes.AllowLoopback
}

func (s *Syncer) httpClient() *http.Client {
	if s.HTTPClient != nil {
		cloned := *s.HTTPClient
		cloned.CheckRedirect = noPullRedirects

		return &cloned
	}

	return newPullHTTPClient(s.allowLoopback)
}

func (s *Syncer) fetchManifest(
	ctx context.Context,
	remote models.RemoteConfig,
	token string,
	branch string,
) (models.SnapshotManifest, error) {
	endpoint := fmt.Sprintf("%s/pull/manifest/%s", strings.TrimRight(remote.URL, "/"), url.PathEscape(branch))

	ctx, cancel := context.WithTimeout(ctx, responseTimeout)
	defer cancel()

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

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))

		return models.SnapshotManifest{}, fmt.Errorf(
			"remote manifest request failed with HTTP %d (%s)",
			resp.StatusCode,
			http.StatusText(resp.StatusCode),
		)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes))
	if err != nil {
		return models.SnapshotManifest{}, fmt.Errorf("failed to read manifest response: %w", err)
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
	force bool,
	onProgress runners.ProgressFunc,
) (int64, error) {
	receiveOptions, err := BuildReceiveOptions(targetDataset, force)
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

	if plan.SkipIntermediaries {
		q.Set("intermediaries", "false")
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
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))

		return 0, fmt.Errorf(
			"remote stream request rejected with HTTP %d (%s)",
			resp.StatusCode,
			http.StatusText(resp.StatusCode),
		)
	}

	progress := zfscmd.Progress{OnProgress: onProgress, Interval: s.ProgressInterval}

	res, err := zfscmd.New(s.StreamRunner).Receive(ctx, receiveOptions, resp.Body, progress)
	if err != nil {
		var bytesIn int64
		if res != nil {
			bytesIn = res.BytesIn
		}

		return bytesIn, fmt.Errorf("zfs receive failed: %w", err)
	}

	return res.BytesIn, nil
}

func checkFastForward(
	branch string,
	prevBranchHead string,
	localSnaps []LocalSnapshot,
	manifest models.SnapshotManifest,
	force bool,
) error {
	if prevBranchHead == "" || force {
		return nil
	}

	localHeadGUID := findGUIDByLocalSnapshot(localSnaps, prevBranchHead)
	if localHeadGUID == "" || localHeadGUID == manifest.GUID {
		return nil
	}

	for _, entry := range manifest.AvailableSnapshots {
		if entry.GUID == localHeadGUID {
			return nil
		}
	}

	return fmt.Errorf(
		"%w: local branch %q head %s (guid %s) is not an ancestor of remote %s (guid %s); pass force=true to override",
		ErrNonFastForward,
		branch,
		prevBranchHead,
		localHeadGUID,
		manifest.SnapshotName,
		manifest.GUID,
	)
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

func findGUIDByLocalSnapshot(snaps []LocalSnapshot, name string) string {
	if name == "" {
		return ""
	}

	for _, s := range snaps {
		if s.Name == name {
			return s.GUID
		}
	}

	return ""
}
