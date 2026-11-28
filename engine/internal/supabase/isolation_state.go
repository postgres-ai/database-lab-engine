/*
2026 © Postgres.ai
*/

package supabase

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	isolationStateFilename = "pii-isolation-state.json"
	isolationStateFilePerm = 0o600
)

// networkInspector is an optional runtime capability to check whether an existing Docker
// network is configured with internal=true (zero external egress).
type networkInspector interface {
	IsNetworkInternal(ctx context.Context, name string) (bool, error)
}

// detachedNetworkRecord preserves a detached Docker network name and any DNS aliases that
// belonged to the clone container before PII isolation detached it.
type detachedNetworkRecord struct {
	Name    string   `json:"name"`
	Aliases []string `json:"aliases,omitempty"`
}

// persistedIsolationRecord stores minimal PII-isolation metadata on disk so Down and
// ReapplyCloneIsolation still know which networks to restore or re-isolate and which companion
// containers and per-branch files to remove after engine restart.
type persistedIsolationRecord struct {
	BranchID         string                  `json:"branch_id"`
	CloneContainer   string                  `json:"clone_container"`
	InternalNetwork  string                  `json:"internal_network"`
	CloneAlias       string                  `json:"clone_alias"`
	DetachedNetworks []detachedNetworkRecord `json:"detached_networks,omitempty"`
	Containers       []string                `json:"containers,omitempty"`
	Slug             string                  `json:"slug,omitempty"`
	// TearingDown is set once a Down has started. Such a record only serves to finish that Down
	// and never isolates a clone again: the clone it names may be gone and its ID reused.
	TearingDown bool `json:"tearing_down,omitempty"`
}

// branchSlug returns the sanitized branch name the stack was built with. A record that does not
// carry it yields the one embedded in its internal network name, or nothing when that name does
// not hold a valid slug.
func (r persistedIsolationRecord) branchSlug() string {
	if r.Slug != "" {
		return r.Slug
	}

	slug, ok := strings.CutPrefix(r.InternalNetwork, InternalNetworkPrefix)
	if !ok {
		return ""
	}

	slug, ok = strings.CutSuffix(slug, InternalNetworkSuffix)
	if !ok || SanitizeBranchName(slug) != slug {
		return ""
	}

	return slug
}

// companionNames lists the containers Down has to remove for the record. A record that names
// none gets every container an isolated stack of its branch can own, whatever the profile was:
// removing a container that does not exist is not an error.
func (r persistedIsolationRecord) companionNames() ([]string, error) {
	if len(r.Containers) > 0 {
		return r.Containers, nil
	}

	slug := r.branchSlug()
	if slug == "" {
		return nil, fmt.Errorf(
			"companion containers of branch %q are unknown: its isolation record names none and has no "+
				"internal network to derive them from; remove the containers named %s-* manually",
			r.BranchID, branchContainerPrefix(SanitizeBranchName(r.BranchID)),
		)
	}

	return isolatedCompanionNames(r.BranchID, slug)
}

// isolatedCompanionNames returns the names of all branch-owned containers of an isolated stack
// with the widest profile and a preview app, as Up builds them for slug.
func isolatedCompanionNames(branchID, slug string) ([]string, error) {
	spec, err := BuildStackSpecWithOptions(
		branchID,
		models.SupabaseBranchRequest{Profile: models.SupabaseProfileFull, PIIIsolated: true},
		StackBuildOptions{Slug: slug},
	)
	if err != nil {
		return nil, fmt.Errorf("derive companion containers of branch %q: %w", branchID, err)
	}

	return append(ownedContainerNames(spec), previewAppContainerName(branchContainerPrefix(slug))), nil
}

// ownedContainerNames lists the stack's containers that belong to this branch alone. Shared
// containers are left out: after a restart nothing tells whether another branch still uses them.
func ownedContainerNames(spec *StackSpec) []string {
	if spec == nil {
		return nil
	}

	names := make([]string, 0, len(spec.Containers))

	for _, c := range spec.Containers {
		if !c.Shared {
			names = append(names, c.Name)
		}
	}

	return names
}

func (o *Orchestrator) isolationStatePath() string {
	dir := strings.TrimSpace(o.kongConfigDir)
	if dir == "" {
		return ""
	}

	return filepath.Join(dir, isolationStateFilename)
}

func (o *Orchestrator) loadPersistedIsolationLocked() {
	if o.persistedIsolation == nil {
		o.persistedIsolation = make(map[string]persistedIsolationRecord)
	}

	statePath := o.isolationStatePath()
	if statePath == "" {
		return
	}

	data, err := os.ReadFile(statePath)
	if err != nil {
		return
	}

	var records map[string]persistedIsolationRecord
	if err := json.Unmarshal(data, &records); err != nil {
		log.Dbg("ignore malformed supabase isolation state:", err)

		return
	}

	for k, rec := range records {
		o.persistedIsolation[k] = rec
	}
}

// savePersistedIsolationLocked brings the state file in line with persistedIsolation and reports
// a write that failed. isolationStateUnsaved keeps the outcome for the callers that have to know
// whether the file can be trusted.
func (o *Orchestrator) savePersistedIsolationLocked() error {
	err := o.writePersistedIsolationLocked()
	o.isolationStateUnsaved = err != nil

	return err
}

// saveIsolationRecordLocked sets the record of branchID and writes the state file. A record that
// cannot be written is not kept: persistedIsolation and isolationStateUnsaved get back the values
// they had, which still match the file the failed write left unchanged.
func (o *Orchestrator) saveIsolationRecordLocked(branchID string, rec persistedIsolationRecord) error {
	prev, hadPrev := o.persistedIsolation[branchID]
	wasUnsaved := o.isolationStateUnsaved

	o.persistedIsolation[branchID] = rec

	err := o.savePersistedIsolationLocked()
	if err == nil {
		return nil
	}

	delete(o.persistedIsolation, branchID)

	if hadPrev {
		o.persistedIsolation[branchID] = prev
	}

	o.isolationStateUnsaved = wasUnsaved

	return err
}

func (o *Orchestrator) writePersistedIsolationLocked() error {
	statePath := o.isolationStatePath()
	if statePath == "" {
		return nil
	}

	if len(o.persistedIsolation) == 0 {
		if err := os.Remove(statePath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove empty supabase isolation state: %w", err)
		}

		return nil
	}

	if err := os.MkdirAll(filepath.Dir(statePath), kongConfigDirPerm); err != nil {
		return fmt.Errorf("create supabase isolation state dir: %w", err)
	}

	raw, err := json.MarshalIndent(o.persistedIsolation, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal supabase isolation state: %w", err)
	}

	tmpPath := statePath + ".tmp"
	if err := os.WriteFile(tmpPath, raw, isolationStateFilePerm); err != nil {
		return fmt.Errorf("write supabase isolation state: %w", err)
	}

	if err := os.Rename(tmpPath, statePath); err != nil {
		_ = os.Remove(tmpPath)

		return fmt.Errorf("rename supabase isolation state: %w", err)
	}

	return nil
}

func (o *Orchestrator) isNetworkInternal(ctx context.Context, name string) bool {
	if name == "" {
		return false
	}

	if ni, ok := o.runtime.(networkInspector); ok {
		internal, err := ni.IsNetworkInternal(ctx, name)
		if err == nil {
			return internal
		}
	}

	return false
}

// detachCloneExternalNetworks detaches cloneContainer from every non-internal Docker network
// (preserving internalNet and any already-internal engine networks such as dle_network_*).
// Fails closed if Inspect fails, if cloneContainer does not exist, if Disconnect fails, or if
// any non-internal network remains attached on post-detach verification.
func (o *Orchestrator) detachCloneExternalNetworks(
	ctx context.Context,
	irt InternalNetworkRuntime,
	cloneContainer, internalNet string,
) ([]detachedNetworkRecord, error) {
	info, found, inspectErr := o.runtime.Inspect(ctx, cloneContainer)
	if inspectErr != nil {
		return nil, fmt.Errorf(
			"refusing to start PII-isolated stack: inspect clone container %q failed: %w",
			cloneContainer,
			inspectErr,
		)
	}

	if !found {
		return nil, fmt.Errorf(
			"refusing to start PII-isolated stack: clone container %q not found",
			cloneContainer,
		)
	}

	var detached []detachedNetworkRecord

	for _, netName := range info.Networks {
		if netName == "" || netName == internalNet || o.isNetworkInternal(ctx, netName) {
			continue
		}

		var aliases []string

		if info.NetworkAliases != nil {
			aliases = append([]string(nil), info.NetworkAliases[netName]...)
		}

		if err := irt.DisconnectContainerFromNetwork(ctx, cloneContainer, netName); err != nil {
			return detached, fmt.Errorf(
				"refusing to start PII-isolated stack: failed to detach clone container %q from non-internal network %q: %w",
				cloneContainer,
				netName,
				err,
			)
		}

		detached = append(detached, detachedNetworkRecord{
			Name:    netName,
			Aliases: aliases,
		})
	}

	afterInfo, afterFound, afterErr := o.runtime.Inspect(ctx, cloneContainer)
	if afterErr != nil {
		return detached, fmt.Errorf(
			"refusing to start PII-isolated stack: post-detach inspect of clone container %q failed: %w",
			cloneContainer,
			afterErr,
		)
	}

	if !afterFound {
		return detached, fmt.Errorf(
			"refusing to start PII-isolated stack: clone container %q disappeared during isolation",
			cloneContainer,
		)
	}

	for _, remaining := range afterInfo.Networks {
		if remaining == "" || remaining == internalNet || o.isNetworkInternal(ctx, remaining) {
			continue
		}

		return detached, fmt.Errorf(
			"refusing to start PII-isolated stack: clone container %q remains attached to non-internal network %q",
			cloneContainer,
			remaining,
		)
	}

	return detached, nil
}

// reconnectDetachedNetworks restores previously detached networks onto cloneContainer.
// When restoreStackOwned is false (stack teardown), stack-owned shared networks such as
// DefaultNetwork are skipped so a torn-down isolated clone never re-joins the shared bridge.
func reconnectDetachedNetworks(
	ctx context.Context,
	irt InternalNetworkRuntime,
	cloneContainer string,
	records []detachedNetworkRecord,
	restoreStackOwned bool,
) error {
	var firstErr error

	for _, rec := range records {
		if rec.Name == "" {
			continue
		}

		if !restoreStackOwned && rec.Name == DefaultNetwork {
			continue
		}

		if err := irt.ConnectContainerToNetwork(ctx, cloneContainer, rec.Name, rec.Aliases); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("reconnect clone container %q to network %q: %w", cloneContainer, rec.Name, err)
		}
	}

	return firstErr
}

func mergeDetachedNetworks(existing, current []detachedNetworkRecord) []detachedNetworkRecord {
	seen := make(map[string]struct{}, len(current)+len(existing))
	out := make([]detachedNetworkRecord, 0, len(current)+len(existing))

	for _, rec := range current {
		if rec.Name == "" || rec.Name == DefaultNetwork {
			continue
		}

		seen[rec.Name] = struct{}{}

		out = append(out, rec)
	}

	for _, rec := range existing {
		if rec.Name == "" || rec.Name == DefaultNetwork {
			continue
		}

		if _, ok := seen[rec.Name]; !ok {
			seen[rec.Name] = struct{}{}

			out = append(out, rec)
		}
	}

	return out
}

// ReapplyCloneIsolation re-applies PII network isolation after a clone container is recreated
// (reset, checkpoint rewind, verify-migration reset_after, or upgrade) and clears cached sinksApplied.
// Unfinished teardowns of other clones are retried only after the clone is isolated, with what is
// left of ctx, and never change the result.
func (o *Orchestrator) ReapplyCloneIsolation(ctx context.Context, cloneID string) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	// a teardown whose record names this clone runs before the clone is isolated: run afterwards
	// it would take the container off the internal network again. Whether it finishes or not, its
	// record is never the one that isolates.
	ownTeardowns := o.pendingTeardownsLocked(func(branchID string, rec persistedIsolationRecord) bool {
		return branchID == cloneID || rec.CloneContainer == cloneID
	})
	o.retryTeardownsLocked(ctx, ownTeardowns)

	defer o.retryOtherTeardownsLocked(ctx, ownTeardowns)

	var (
		branchKey      string
		cloneContainer string
		internalNet    string
		cloneAlias     string
		managed        *managedStack
	)

	if m, ok := o.stacks[cloneID]; ok {
		managed = m
		branchKey = m.branchID
	} else {
		for k, m := range o.stacks {
			if m.cloneContainerName == cloneID || m.attachedCloneContainer == cloneID {
				managed = m
				branchKey = k

				break
			}
		}
	}

	switch {
	case managed != nil:
		managed.sinksApplied = false

		if !managed.spec.NetworkIsolated {
			return nil
		}

		cloneContainer = managed.attachedCloneContainer
		if cloneContainer == "" {
			cloneContainer = managed.cloneContainerName
		}

		internalNet = managed.spec.InternalNetwork
		cloneAlias = CloneNetworkAlias(managed.spec.SanitizedBranch)
	default:
		rec, ok := o.findPersistedIsolationLocked(cloneID)
		if !ok {
			return nil
		}

		branchKey = rec.BranchID
		cloneContainer = rec.CloneContainer
		internalNet = rec.InternalNetwork
		cloneAlias = rec.CloneAlias
	}

	if cloneContainer == "" || internalNet == "" {
		return nil
	}

	irt, ok := o.runtime.(InternalNetworkRuntime)
	if !ok {
		return nil
	}

	if err := irt.EnsureInternalNetwork(ctx, internalNet); err != nil {
		return fmt.Errorf("reapply isolation network %q: %w", internalNet, err)
	}

	var aliases []string

	if cloneAlias != "" {
		aliases = []string{cloneAlias}
	}

	if err := irt.ConnectContainerToNetwork(ctx, cloneContainer, internalNet, aliases); err != nil {
		return fmt.Errorf("reattach clone %q to %q: %w", cloneContainer, internalNet, err)
	}

	detached, err := o.detachCloneExternalNetworks(ctx, irt, cloneContainer, internalNet)
	if err != nil {
		return err
	}

	if managed != nil {
		managed.detachedCloneNetworks = mergeDetachedNetworks(managed.detachedCloneNetworks, detached)
	}

	rec := o.persistedIsolation[branchKey]

	if managed != nil {
		rec.Containers = ownedContainerNames(managed.spec)
		rec.Slug = managed.spec.SanitizedBranch
	}

	rec.BranchID = branchKey
	rec.CloneContainer = cloneContainer
	rec.InternalNetwork = internalNet
	rec.CloneAlias = cloneAlias
	rec.DetachedNetworks = mergeDetachedNetworks(rec.DetachedNetworks, detached)

	o.persistedIsolation[branchKey] = rec

	// the clone is isolated either way; the file only misses the networks detached by this call.
	if err := o.savePersistedIsolationLocked(); err != nil {
		log.Warn(fmt.Sprintf("supabase isolation of clone %s is re-applied but not saved: %v", cloneContainer, err))
	}

	return nil
}

// IsCloneEffectivelyIsolated reports whether branchOrCloneID has an active stack that is NOT
// effectively isolated at the live container network layer (returns true when isolated, false
// when non-isolated or when a supposedly isolated clone still has non-internal networks attached).
// If no stack exists for branchOrCloneID, returns true (no non-isolated stack present).
func (o *Orchestrator) IsCloneEffectivelyIsolated(ctx context.Context, branchOrCloneID string) bool {
	o.mu.RLock()
	defer o.mu.RUnlock()

	m, ok := o.stacks[branchOrCloneID]
	if !ok {
		for _, candidate := range o.stacks {
			if candidate.cloneContainerName == branchOrCloneID ||
				candidate.attachedCloneContainer == branchOrCloneID {
				m = candidate
				ok = true

				break
			}
		}
	}

	if !ok || m == nil || m.spec == nil {
		return true
	}

	if !m.spec.NetworkIsolated {
		return false
	}

	if m.attachedCloneContainer == "" {
		return true
	}

	info, exists, err := o.runtime.Inspect(ctx, m.attachedCloneContainer)
	if err != nil || !exists {
		return false
	}

	for _, n := range info.Networks {
		if n != "" && n != m.spec.InternalNetwork && !o.isNetworkInternal(ctx, n) {
			return false
		}
	}

	return true
}

// findPersistedIsolationLocked returns the record that isolates branchOrClone. Records being torn
// down are never returned.
func (o *Orchestrator) findPersistedIsolationLocked(branchOrClone string) (persistedIsolationRecord, bool) {
	if rec, ok := o.persistedIsolation[branchOrClone]; ok && !rec.TearingDown {
		return rec, true
	}

	for _, rec := range o.persistedIsolation {
		if rec.CloneContainer == branchOrClone && !rec.TearingDown {
			return rec, true
		}
	}

	return persistedIsolationRecord{}, false
}

// pendingTeardownsLocked returns the sorted branch IDs of the records a Down has started on and
// not finished, limited to those match accepts.
func (o *Orchestrator) pendingTeardownsLocked(match func(branchID string, rec persistedIsolationRecord) bool) []string {
	var pending []string

	for branchID, rec := range o.persistedIsolation {
		if rec.TearingDown && match(branchID, rec) {
			pending = append(pending, branchID)
		}
	}

	sort.Strings(pending)

	return pending
}

// retryTeardownsLocked runs the unfinished Down of each listed branch again, until ctx is done. A
// failure leaves the record in place for the next retry and is only logged: the caller is serving
// another request.
func (o *Orchestrator) retryTeardownsLocked(ctx context.Context, branchIDs []string) {
	for _, branchID := range branchIDs {
		if err := ctx.Err(); err != nil {
			log.Warn(fmt.Sprintf("supabase stack teardown of branch %s is not retried: %v", branchID, err))

			continue
		}

		if err := o.downPersistedIsolationLocked(ctx, branchID, o.persistedIsolation[branchID]); err != nil {
			log.Warn(fmt.Sprintf("supabase stack teardown of branch %s is still unfinished: %v", branchID, err))
		}
	}
}

// retryOtherTeardownsLocked retries every unfinished Down except those of the branches in handled,
// which the caller has run itself. Every request that changes a stack ends with it, so a teardown
// that failed needs no request for its own branch and no engine restart to be finished.
func (o *Orchestrator) retryOtherTeardownsLocked(ctx context.Context, handled []string) {
	o.retryTeardownsLocked(ctx, o.pendingTeardownsLocked(func(branchID string, _ persistedIsolationRecord) bool {
		return !slices.Contains(handled, branchID)
	}))
}

// finishTeardownsLocked runs the unfinished Down of each listed branch that has one and fails on
// the first that stays unfinished.
func (o *Orchestrator) finishTeardownsLocked(ctx context.Context, branchIDs []string) error {
	for _, branchID := range branchIDs {
		rec, ok := o.persistedIsolation[branchID]
		if !ok || !rec.TearingDown {
			continue
		}

		if err := o.downPersistedIsolationLocked(ctx, branchID, rec); err != nil {
			return fmt.Errorf("finish the pending teardown of branch %q: %w", branchID, err)
		}
	}

	return nil
}

// PersistedIsolationStateExists reports whether isolation state is present in a default state
// directory of an orchestrator built with the state root. It only reads: no directory is created.
func PersistedIsolationStateExists(stateRoot string) bool {
	return slices.ContainsFunc(defaultStateDirCandidates(stateRoot, kongStateSubdir), func(dir string) bool {
		info, err := os.Stat(filepath.Join(dir, isolationStateFilename))

		return err == nil && info.Mode().IsRegular()
	})
}

func (o *Orchestrator) cloneExternalNetworks(ctx context.Context, cloneContainer, internalNet string) ([]string, error) {
	info, exists, err := o.runtime.Inspect(ctx, cloneContainer)
	if err != nil {
		return nil, err
	}

	if !exists {
		return nil, fmt.Errorf("clone container %q not found", cloneContainer)
	}

	var externalNets []string

	for _, n := range info.Networks {
		if n != "" && n != internalNet && !o.isNetworkInternal(ctx, n) {
			externalNets = append(externalNets, n)
		}
	}

	sort.Strings(externalNets)

	return externalNets, nil
}
