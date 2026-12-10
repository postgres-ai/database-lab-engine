/*
2026 © Postgres.ai
*/

package pull

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/zfscmd"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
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
// checks without executing `zfs receive`. The resume token is compared with the pending one of the
// target under the receive lock, so a target that another request is receiving into fails with
// ErrReceiveInProgress, a dry run with a resume token included.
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

	// a token that cannot be decoded is refused whatever the target is doing.
	if resumeToken != "" {
		if _, err := DecodeResumeToken(resumeToken); err != nil {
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
		DryRun:        opts.DryRun,
		Compatible:    compat.Compatible,
		Compatibility: compat,
	}

	if !compat.Compatible {
		return result, CompatibilityError(compat)
	}

	if opts.DryRun {
		if err := checkPlannedResume(ctx, runner, targetDataset, resumeToken); err != nil {
			return nil, err
		}

		if runner != nil {
			if err := checkReceiveBranchOwnership(ctx, runner, targetDataset, branch); err != nil {
				return nil, err
			}

			result.RemoteSnapshots = listTargetSnapshotEntries(ctx, runner, targetDataset)
		}

		result.ResumeToken = resumeToken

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

	// the lock is held until the receive returns. The stream has no deadline of its own: a sender that stops
	// without closing the connection keeps the target locked until the request ends or the engine restarts.
	release, err := lockBranchReceive(targetDataset, branch, LockHolderPushReceive)
	if err != nil {
		return result, err
	}

	defer release()

	// a receive in flight changes the pending token, so it is compared under the lock only.
	var decodedToken ResumeTokenInfo

	if resumeToken != "" {
		decodedToken, err = ValidateReceiveResumeToken(ctx, runner, targetDataset, resumeToken)
		if err != nil {
			return nil, err
		}
	}

	if err := checkReceiveBranchOwnership(ctx, runner, targetDataset, branch); err != nil {
		return nil, err
	}

	if err := CompletePendingReceive(ctx, runner, targetDataset); err != nil {
		return result, err
	}

	// A fresh stream cannot resume an earlier receive. Only an explicit force request may clear it.
	if resumeToken == "" {
		existingToken, err := GetReceiveResumeToken(ctx, runner, targetDataset)
		if err != nil {
			return nil, err
		}

		if existingToken != "" {
			if !opts.Force {
				return nil, fmt.Errorf("%w on %s", ErrPartialReceiveExists, targetDataset)
			}

			if abortErr := AbortReceive(ctx, runner, targetDataset); abortErr != nil {
				return result, abortErr
			}
		}
	}

	if err := ensureParentDatasetExists(ctx, runner, targetDataset); err != nil {
		return result, err
	}

	window, err := openReceiveWindow(ctx, runner, targetDataset)
	if err != nil {
		return result, err
	}

	streamRes, err := zfscmd.New(runner).Receive(ctx, receiveOptions, body, zfscmd.Progress{})

	// an interrupted stream leaves the snapshots it completed, and a resume sends only the one it stopped in.
	added, markErr := window.close(ctx, runner)

	if err != nil {
		// a refused stream is not offered for resume. snapshots received before the refusal stay.
		replication := errors.Is(err, zfscmd.ErrReplicationStream)

		if markErr != nil {
			err = fmt.Errorf("%w; %v", err, markErr)
		}

		if replication {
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

	// a receive that finished consumed the token it resumed from.
	result.ResumeToken = ""

	if streamRes != nil {
		result.BytesReceived = streamRes.BytesIn
	}

	if markErr != nil {
		return result, markErr
	}

	if len(added) == 0 {
		return result, fmt.Errorf("zfs receive into %s finished but added no snapshot", targetDataset)
	}

	manifestSnap := strings.TrimSpace(manifest.SnapshotName)

	localSnap, err := receivedHead(targetDataset, manifestSnap, decodedToken, added)
	if err != nil || localSnap == "" {
		return result, err
	}

	result.Snapshot = localSnap

	if !manifestDescribes(targetDataset, manifestSnap, localSnap) {
		return result, fmt.Errorf("%w: received %s into %s, the branch head is %s; push again to send the rest",
			ErrResumeEndedBeforeHead, localSnap, targetDataset, manifestSnap)
	}

	targetHeads, _ := listDatasetBranchHeads(ctx, runner, targetDataset)
	prevBranchHead := findReceivedBranchHeadInDataset(targetHeads, targetDataset, branch)

	prevLocalParent := ""
	if prevBranchHead != "" && prevBranchHead != localSnap && SnapshotDataset(prevBranchHead) == targetDataset {
		prevLocalParent = prevBranchHead
	}

	props := SanitizeReceivedProperties(manifest.DLEProperties, branch, prevLocalParent, manifest.DataStateAt)
	// The sender cannot establish masking provenance for an inbound push.
	delete(props, maskedOnlyPropKey)
	delete(props, maskingPolicySHAPropKey)

	applied, err := ApplyDLEProperties(ctx, runner, localSnap, props)
	if err != nil {
		return result, fmt.Errorf("received snapshot %s but failed to apply dle properties: %w", localSnap, err)
	}

	result.PropertiesApplied = applied

	if prevLocalParent != "" {
		if err := LinkLocalChild(ctx, runner, prevLocalParent, localSnap); err != nil {
			log.Warn(fmt.Sprintf("failed to link dle:child on %s: %v", prevLocalParent, err))
		}
	}

	if err := ClearStaleBranchHeads(ctx, runner, targetDataset, localSnap, branch); err != nil {
		return result, fmt.Errorf("received snapshot %s but failed to advance branch head: %w", localSnap, err)
	}

	return result, nil
}

// listTargetSnapshotEntries returns existing snapshots directly belonging to targetDataset so
// push callers can automatically negotiate an incremental base GUID without manual lookup.
func listTargetSnapshotEntries(ctx context.Context, runner runners.StreamRunner, targetDataset string) []models.SnapshotEntry {
	snaps, err := ListLocalSnapshots(ctx, runner, targetDataset)
	if err != nil || len(snaps) == 0 {
		return nil
	}

	entries := make([]models.SnapshotEntry, 0, len(snaps))

	for _, sn := range snaps {
		if SnapshotDataset(sn.Name) != targetDataset {
			continue
		}

		entries = append(entries, models.SnapshotEntry{
			GUID:         sn.GUID,
			SnapshotName: sn.Name,
			Creation:     sn.Creation,
		})
	}

	return entries
}

// ensureParentDatasetExists creates missing intermediate parent datasets of targetDataset with
// `zfs create -p` so `zfs receive` into a nested target such as `<pool>/dataset_1/received` succeeds
// without pre-creating targetDataset itself (which would block a non-forced full receive).
func ensureParentDatasetExists(ctx context.Context, runner runners.StreamRunner, targetDataset string) error {
	if runner == nil {
		return nil
	}

	lastSlash := strings.LastIndex(targetDataset, "/")
	if lastSlash <= 0 {
		return nil
	}

	parent := targetDataset[:lastSlash]
	if !IsChildDatasetName(parent) {
		return nil
	}

	client := zfscmd.New(runner)

	exists, err := client.Exists(ctx, parent)
	if err != nil || exists {
		return nil
	}

	if err := client.Create(ctx, parent, zfscmd.CreateOptions{Parents: true}); err != nil {
		return fmt.Errorf("failed to create parent dataset %s for receive target %s: %w", parent, targetDataset, err)
	}

	return nil
}

// ErrResumeEndedBeforeHead is returned when a resumed stream completed at a snapshot older than the
// branch head the manifest names. The delivered snapshot is kept and marked as received, and the
// branch is not advanced.
var ErrResumeEndedBeforeHead = errors.New("resumed receive ended before the branch head")

// ErrReceiveInProgress is returned when a receive, or the abort of one, is asked for a target dataset that
// another request of this engine is receiving into, or whose receive state another request is changing.
var ErrReceiveInProgress = errors.New("receive in progress")

// ErrPartialReceiveExists is returned when a fresh push cannot start because the dataset has a resume token.
var ErrPartialReceiveExists = errors.New("target has a partial receive; resume the original push or abort the partial receive")

// The operations that hold the receive lock of a target, as a request refused with ErrReceiveInProgress names them.
const (
	LockHolderPull         = "a pull"
	LockHolderPushReceive  = "a push receive"
	LockHolderPushPlan     = "a push plan"
	LockHolderAbortReceive = "an abort-receive"
)

// receiveLocks names, by target dataset, the operation that holds the receive lock of the target.
var receiveLocks = struct {
	sync.Mutex
	holders map[string]string
}{holders: make(map[string]string)}

// LockReceive takes the receive lock of target for holder and returns the function that releases it.
// It never waits: when another request holds the lock it fails with ErrReceiveInProgress, naming the
// operation of that request. The lock covers dle:receive_pending and the receive state of target itself,
// from the completion of an earlier marking to the end of the marking that follows zfs receive, so one
// request cannot clear the value another one relies on. A dataset below or above target has a lock of its
// own: the property is read as a local value, a stream adds snapshots to its target only, and
// zfs receive -A discards the state of one dataset. The lock lives in the engine process: the return of
// the holder ends it, and so does a restart of the engine.
func LockReceive(target, holder string) (func(), error) {
	key := strings.TrimSpace(target)

	receiveLocks.Lock()
	defer receiveLocks.Unlock()

	if current, held := receiveLocks.holders[key]; held {
		return nil, fmt.Errorf("%w on %s: held by %s", ErrReceiveInProgress, key, current)
	}

	receiveLocks.holders[key] = holder

	return sync.OnceFunc(func() {
		receiveLocks.Lock()
		defer receiveLocks.Unlock()

		delete(receiveLocks.holders, key)
	}), nil
}

// lockBranchReceive reserves both the target's receive state and the branch name in the pool.
func lockBranchReceive(target, branch, holder string) (func(), error) {
	releaseTarget, err := LockReceive(target, holder)
	if err != nil {
		return nil, err
	}

	// '@' cannot occur in a receive target and keeps branch reservations distinct from dataset locks.
	releaseBranch, err := LockReceive(poolRootOf(target)+"@"+branch, holder)
	if err != nil {
		releaseTarget()

		return nil, err
	}

	return func() {
		releaseBranch()
		releaseTarget()
	}, nil
}

// checkPlannedResume compares the resume token of a dry run with the pending one of target under the
// receive lock, which it holds for that comparison only. It does nothing without a token.
func checkPlannedResume(ctx context.Context, runner runners.StreamRunner, target, resumeToken string) error {
	if resumeToken == "" {
		return nil
	}

	release, err := LockReceive(target, LockHolderPushPlan)
	if err != nil {
		return err
	}

	defer release()

	_, err = ValidateReceiveResumeToken(ctx, runner, target, resumeToken)

	return err
}

// ownSnapshot is a snapshot of a dataset itself, with the transaction group it was created in.
type ownSnapshot struct {
	name      string
	createTXG uint64
}

// receiveWindow tells the snapshots a receive adds to target from the ones target had before:
// createtxg is assigned by the receiving pool, so every snapshot a stream adds is above baseTXG.
type receiveWindow struct {
	target  string
	baseTXG uint64
	// pending says that dle:receive_pending on target holds baseTXG.
	pending bool
}

// listOwnSnapshots lists the snapshots of dataset itself, whatever their names. exists is false when
// there is no such dataset.
func listOwnSnapshots(ctx context.Context, runner runners.StreamRunner, dataset string) (snaps []ownSnapshot, exists bool, err error) {
	records, err := zfscmd.New(runner).List(ctx, zfscmd.ListOptions{
		Scope:   zfscmd.Scope{Targets: []string{dataset}, Types: []zfscmd.DatasetType{zfscmd.TypeSnapshot}, Depth: ownSnapshotsDepth},
		Columns: ownSnapshotColumns,
	})
	if err != nil {
		if errors.Is(err, zfscmd.ErrNotFound) {
			return nil, false, nil
		}

		return nil, false, fmt.Errorf("failed to list the snapshots of %s: %w", dataset, err)
	}

	for _, record := range records {
		row := record.Reader()
		name, created := row.Raw(nameColumn), row.Raw(createTXGColumn)

		if err := row.Err(); err != nil {
			return nil, false, err
		}

		// a stream adds snapshots to its target only, never to a dataset below it.
		if !strings.HasPrefix(name, dataset+"@") {
			continue
		}

		createTXG, err := strconv.ParseUint(created, txgBase, txgWidth)
		if err != nil {
			return nil, false, fmt.Errorf("unexpected createtxg %q of snapshot %s", created, name)
		}

		snaps = append(snaps, ownSnapshot{name: name, createTXG: createTXG})
	}

	return snaps, true, nil
}

// readReceivePending returns the dle:receive_pending value set on dataset itself. A value inherited
// from a parent does not count, and a dataset that does not exist has none.
func readReceivePending(ctx context.Context, runner runners.StreamRunner, dataset string) (txg uint64, set bool, err error) {
	properties, err := zfscmd.New(runner).Get(ctx, zfscmd.GetOptions{
		Scope:      zfscmd.Scope{Targets: []string{dataset}},
		Properties: []string{ReceivePendingPropKey},
		Sources:    []string{localSource},
	})
	if err != nil {
		if errors.Is(err, zfscmd.ErrNotFound) {
			return 0, false, nil
		}

		return 0, false, fmt.Errorf("failed to read %s of %s: %w", ReceivePendingPropKey, dataset, err)
	}

	if len(properties) == 0 || properties[0].Value() == "" {
		return 0, false, nil
	}

	txg, err = strconv.ParseUint(properties[0].Value(), txgBase, txgWidth)
	if err != nil {
		return 0, false, fmt.Errorf("unexpected %s value %q on %s", ReceivePendingPropKey, properties[0].Value(), dataset)
	}

	return txg, true, nil
}

// openReceiveWindow records on target, before a receive starts, the createtxg above which its snapshots
// are received ones, so they are recognized even when the marking that follows the receive never runs.
// A value that is already there belongs to a receive whose marking did not finish and is kept: it is the
// smaller one. A target that does not exist yet cannot carry the property, and everything it gets is received.
func openReceiveWindow(ctx context.Context, runner runners.StreamRunner, target string) (receiveWindow, error) {
	snaps, exists, err := listOwnSnapshots(ctx, runner, target)
	if err != nil {
		return receiveWindow{}, err
	}

	if !exists {
		return receiveWindow{target: target}, nil
	}

	pendingTXG, set, err := readReceivePending(ctx, runner, target)
	if err != nil {
		return receiveWindow{}, err
	}

	if set {
		return receiveWindow{target: target, baseTXG: pendingTXG, pending: true}, nil
	}

	window := receiveWindow{target: target, pending: true}

	for _, snap := range snaps {
		window.baseTXG = max(window.baseTXG, snap.createTXG)
	}

	if err := window.setPending(ctx, runner); err != nil {
		return receiveWindow{}, err
	}

	return window, nil
}

func (w receiveWindow) setPending(ctx context.Context, runner runners.StreamRunner) error {
	value := strconv.FormatUint(w.baseTXG, txgBase)

	if err := zfscmd.New(runner).Set(ctx, w.target, map[string]string{ReceivePendingPropKey: value}); err != nil {
		return fmt.Errorf("failed to set %s on %s: %w", ReceivePendingPropKey, w.target, err)
	}

	return nil
}

// close marks every snapshot of the target above the base of the window with dle:received and returns
// their names. An incremental stream brings the snapshots between its base and its head, and a clone of
// any of them starts from the configuration of the remote. Every snapshot is attempted, and
// dle:receive_pending is cleared only when all of them are marked, so a later request finishes the rest.
// It does not stop when ctx is cancelled: the snapshots are there whatever became of the request.
func (w receiveWindow) close(ctx context.Context, runner runners.StreamRunner) ([]string, error) {
	ctx = context.WithoutCancel(ctx)

	snaps, exists, err := listOwnSnapshots(ctx, runner, w.target)
	if err != nil {
		return nil, fmt.Errorf("failed to find the snapshots received into %s: %w", w.target, err)
	}

	if !exists {
		return nil, nil
	}

	var errs []error

	// a target the receive created could not carry the property before it.
	if !w.pending {
		errs = append(errs, w.setPending(ctx, runner))
	}

	client := zfscmd.New(runner)

	var added []string

	for _, snap := range snaps {
		// a snapshot the engine itself takes on the target while a receive is pending is above the base
		// as well and is treated as received: its clones lose postgresql.auto.conf.
		if snap.createTXG <= w.baseTXG {
			continue
		}

		if err := client.Set(ctx, snap.name, map[string]string{ReceivedPropKey: "true"}); err != nil {
			errs = append(errs, fmt.Errorf("failed to mark received snapshot %s with %s: %w", snap.name, ReceivedPropKey, err))

			continue
		}

		added = append(added, snap.name)
	}

	if err := errors.Join(errs...); err != nil {
		return added, err
	}

	if err := client.Inherit(ctx, w.target, ReceivePendingPropKey); err != nil {
		return added, fmt.Errorf("failed to clear %s on %s: %w", ReceivePendingPropKey, w.target, err)
	}

	return added, nil
}

// CompletePendingReceive finishes the marking that an earlier receive into dataset left undone. It does
// nothing when dataset carries no dle:receive_pending of its own.
func CompletePendingReceive(ctx context.Context, runner runners.StreamRunner, dataset string) error {
	pendingTXG, set, err := readReceivePending(ctx, runner, dataset)
	if err != nil {
		return err
	}

	if !set {
		return nil
	}

	window := receiveWindow{target: dataset, baseTXG: pendingTXG, pending: true}

	if _, err := window.close(ctx, runner); err != nil {
		return fmt.Errorf("failed to finish marking the snapshots received into %s: %w", dataset, err)
	}

	return nil
}

// receivedHead returns the local name of the snapshot a finished receive ended at: the one a resume
// token names for a resumed stream, the one the manifest names otherwise. It is empty when neither
// names a snapshot, and it is an error when the named snapshot is not among added.
func receivedHead(targetDataset, manifestSnapshot string, token ResumeTokenInfo, added []string) (string, error) {
	ref := manifestSnapshot
	if token.ToName != "" {
		ref = token.ToName
	}

	if ref == "" {
		return "", nil
	}

	head, err := deriveLocalSnapshotName(targetDataset, ref)
	if err != nil {
		return "", err
	}

	if !slices.Contains(added, head) {
		return "", fmt.Errorf("zfs receive into %s finished but did not add snapshot %s", targetDataset, head)
	}

	return head, nil
}

// manifestDescribes reports whether localSnapshot is the snapshot manifestSnapshot names on targetDataset.
// A manifest without a snapshot name describes whatever was received.
func manifestDescribes(targetDataset, manifestSnapshot, localSnapshot string) bool {
	if manifestSnapshot == "" {
		return true
	}

	manifestLocal, err := deriveLocalSnapshotName(targetDataset, manifestSnapshot)

	return err == nil && manifestLocal == localSnapshot
}
