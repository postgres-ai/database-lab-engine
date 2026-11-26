/*
2026 © Postgres.ai
*/

// Package upgrade plans, runs and verifies skip-release major upgrades of clones.
package upgrade

import (
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	// MinSourceMajor is the oldest major pg_upgrade of current releases accepts as a source.
	MinSourceMajor = 10
	// LatestKnownMajor is the newest major the compatibility matrix describes.
	LatestKnownMajor = 19
	// DefaultMaxPGUpgradeJump mirrors the OLD_MAJORS default of Dockerfile.pg-upgrade.
	DefaultMaxPGUpgradeJump = 4
	// statsPreservedFrom is the first major whose pg_upgrade carries planner statistics over.
	statsPreservedFrom = 18
)

// extensionSupport is one row of the compatibility matrix: the majors a build exists for.
type extensionSupport struct {
	minMajor int
	maxMajor int
	// removedIn is the major in which the extension stopped shipping, zero when it still ships.
	removedIn int
	// noPGUpgrade marks extensions whose on-disk format pg_upgrade cannot carry over.
	noPGUpgrade bool
	note        string
}

// extensionMatrix lists the extensions the engine knows. Unknown extensions are a warning,
// not a blocker: the target image may still ship them.
//
//nolint:mnd // majors are data
var extensionMatrix = map[string]extensionSupport{
	"pg_stat_statements": {minMajor: 9, maxMajor: 19},
	"pg_trgm":            {minMajor: 9, maxMajor: 19},
	"btree_gin":          {minMajor: 9, maxMajor: 19},
	"btree_gist":         {minMajor: 9, maxMajor: 19},
	"pgcrypto":           {minMajor: 9, maxMajor: 19},
	"hstore":             {minMajor: 9, maxMajor: 19},
	"citext":             {minMajor: 9, maxMajor: 19},
	"uuid-ossp":          {minMajor: 9, maxMajor: 19},
	"amcheck":            {minMajor: 10, maxMajor: 19},
	"postgres_fdw":       {minMajor: 9, maxMajor: 19},
	"pg_buffercache":     {minMajor: 9, maxMajor: 19},
	"adminpack":          {minMajor: 9, maxMajor: 16, removedIn: 17, note: "removed from contrib in PostgreSQL 17"},
	"plpython2u":         {minMajor: 9, maxMajor: 14, removedIn: 15, note: "Python 2 support was removed in PostgreSQL 15"},
	"postgis":            {minMajor: 12, maxMajor: 18},
	"pgvector":           {minMajor: 13, maxMajor: 18},
	"vector":             {minMajor: 13, maxMajor: 18},
	"timescaledb":        {minMajor: 13, maxMajor: 18},
	"pg_cron":            {minMajor: 10, maxMajor: 18},
	"pg_repack":          {minMajor: 10, maxMajor: 18},
	"pg_hint_plan":       {minMajor: 10, maxMajor: 18},
	"pg_partman":         {minMajor: 10, maxMajor: 18},
	"hypopg":             {minMajor: 10, maxMajor: 18},
	"pg_wait_sampling":   {minMajor: 10, maxMajor: 18},
	"zombodb":            {minMajor: 12, maxMajor: 15, noPGUpgrade: true, note: "its external index must be rebuilt"},
}

// CloneRef identifies one clone dataset in the pool.
type CloneRef struct {
	ID      string
	Branch  string
	Dataset string
}

// IsolationInput is what the preflight needs to prove an upgrade stays inside one clone.
type IsolationInput struct {
	// PoolDataset is the ZFS pool (or LVM volume group) the clone is carved from.
	PoolDataset string
	// SnapshotID is the snapshot the clone was created from; it is shared with every sibling.
	SnapshotID string
	Clone      CloneRef
	Siblings   []CloneRef
}

// PreflightInput collects everything Preflight checks.
type PreflightInput struct {
	Request models.SkipReleaseUpgradeRequest
	// MaxPGUpgradeJump is how many majors back the upgrade image carries binaries for.
	MaxPGUpgradeJump int
	Isolation        *IsolationInput
}

// Preflight validates a skip-release upgrade and selects its strategy. It never touches the clone.
func Preflight(in PreflightInput) models.UpgradePreflightResult {
	req := in.Request
	res := models.UpgradePreflightResult{
		ExtensionChecks: []models.ExtensionCheck{},
		Warnings:        []string{},
		Blockers:        []string{},
	}

	maxJump := in.MaxPGUpgradeJump
	if maxJump <= 0 {
		maxJump = DefaultMaxPGUpgradeJump
	}

	res.Blockers = append(res.Blockers, checkVersions(req.SourcePGMajor, req.TargetPGMajor)...)

	glibcChanged, glibcWarnings := checkGlibc(req.SourceGlibc, req.TargetGlibc)
	res.GlibcChanged = glibcChanged
	res.Warnings = append(res.Warnings, glibcWarnings...)

	checks, needsLogical := checkExtensions(req.Extensions, req.SourcePGMajor, req.TargetPGMajor)
	res.ExtensionChecks = checks

	for _, c := range checks {
		if !c.Known {
			res.Warnings = append(res.Warnings, fmt.Sprintf("extension %q is not in the compatibility matrix; %s", c.Name, c.Action))
			continue
		}

		if !c.Compatible {
			res.Blockers = append(res.Blockers, fmt.Sprintf("extension %q: %s", c.Name, c.Reason))
		}
	}

	strategy, strategyBlockers, strategyWarnings := selectStrategy(req, maxJump, needsLogical)
	res.Strategy = strategy
	res.Blockers = append(res.Blockers, strategyBlockers...)
	res.Warnings = append(res.Warnings, strategyWarnings...)

	if res.GlibcChanged && strategy == models.UpgradeStrategyPGUpgrade && !req.RunVerification {
		res.Warnings = append(res.Warnings,
			"glibc changes under pg_upgrade; enable runVerification so indexes are rebuilt and checked with amcheck")
	}

	if in.Isolation != nil {
		res.Blockers = append(res.Blockers, CheckIsolation(*in.Isolation)...)
	}

	res.Ready = len(res.Blockers) == 0

	return res
}

func checkVersions(source, target int) []string {
	var blockers []string

	switch {
	case source <= 0 || target <= 0:
		return []string{"source and target PostgreSQL majors must be positive"}
	case target <= source:
		return []string{fmt.Sprintf("target major %d must be greater than source major %d", target, source)}
	}

	if source < MinSourceMajor {
		blockers = append(blockers, fmt.Sprintf("source major %d is older than %d, the oldest supported source", source, MinSourceMajor))
	}

	if target > LatestKnownMajor {
		blockers = append(blockers, fmt.Sprintf("target major %d is newer than %d, the newest major the engine knows", target, LatestKnownMajor))
	}

	return blockers
}

// GlibcChanged reports whether the C library differs between two versions, treating a version
// known on one side only as a change.
func GlibcChanged(source, target string) bool {
	changed, _ := checkGlibc(source, target)
	return changed
}

// checkGlibc reports whether the C library changes across the upgrade. Unknown versions on
// either side are treated as a change: collation drift that cannot be ruled out must be checked.
func checkGlibc(source, target string) (bool, []string) {
	source, target = normalizeGlibc(source), normalizeGlibc(target)

	if source == "" && target == "" {
		return false, nil
	}

	if source == "" || target == "" {
		return true, []string{"glibc version is known on one side only; assuming it changes"}
	}

	if source == target {
		return false, nil
	}

	return true, []string{fmt.Sprintf("glibc changes from %s to %s; collation order of text indexes may differ", source, target)}
}

func normalizeGlibc(v string) string {
	v = strings.TrimSpace(strings.ToLower(v))
	v = strings.TrimPrefix(v, "glibc")
	v = strings.TrimPrefix(v, "-")

	// image tags spell 2.36 as 236.
	if !strings.Contains(v, ".") && len(v) >= 3 {
		if _, err := strconv.Atoi(v); err == nil {
			v = v[:1] + "." + v[1:]
		}
	}

	return v
}

// checkExtensions grades every requested extension and reports whether any of them rules out
// pg_upgrade. Results are sorted by name so the output is stable.
func checkExtensions(extensions []string, source, target int) ([]models.ExtensionCheck, bool) {
	names := make([]string, 0, len(extensions))
	seen := map[string]bool{}

	for _, e := range extensions {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" || seen[e] {
			continue
		}

		seen[e] = true

		names = append(names, e)
	}

	sort.Strings(names)

	checks := make([]models.ExtensionCheck, 0, len(names))
	needsLogical := false

	for _, name := range names {
		support, ok := extensionMatrix[name]
		if !ok {
			checks = append(checks, models.ExtensionCheck{Name: name, Compatible: true,
				Action: "make sure the target image ships a build for the target major"})

			continue
		}

		check := gradeExtension(name, support, source, target)
		if support.noPGUpgrade && check.Compatible {
			needsLogical = true
		}

		checks = append(checks, check)
	}

	return checks, needsLogical
}

func gradeExtension(name string, s extensionSupport, source, target int) models.ExtensionCheck {
	check := models.ExtensionCheck{Name: name, Known: true, Compatible: true, Action: fmt.Sprintf("alter extension %q update", name)}

	switch {
	case s.removedIn > 0 && target >= s.removedIn:
		check.Compatible = false
		check.Reason = fmt.Sprintf("not available in PostgreSQL %d (%s)", target, s.note)
		check.Action = fmt.Sprintf("drop extension %q before upgrading", name)
	case target > s.maxMajor:
		check.Compatible = false
		check.Reason = fmt.Sprintf("no build is known for PostgreSQL %d (newest: %d)", target, s.maxMajor)
		check.Action = "wait for a release of the extension or upgrade to an older target"
	case source < s.minMajor:
		check.Reason = fmt.Sprintf("source major %d predates the extension's oldest supported major %d", source, s.minMajor)
	case s.noPGUpgrade:
		check.Reason = s.note
		check.Action = "use the logical strategy"
	}

	return check
}

func selectStrategy(req models.SkipReleaseUpgradeRequest, maxJump int, needsLogical bool) (models.UpgradeStrategy, []string, []string) {
	jump := req.TargetPGMajor - req.SourcePGMajor
	pgUpgradeFits := jump <= maxJump
	reason := fmt.Sprintf("the upgrade image carries binaries for at most %d preceding majors, the jump is %d", maxJump, jump)

	if needsLogical {
		pgUpgradeFits = false
		reason = "an extension cannot be carried over by pg_upgrade"
	}

	if req.TransferMode != "" && req.TransferMode != models.TransferModeLink && req.TransferMode != models.TransferModeClone {
		return req.Strategy, []string{fmt.Sprintf("unknown transfer mode %q", req.TransferMode)}, nil
	}

	switch req.Strategy {
	case models.UpgradeStrategyPGUpgrade:
		if !pgUpgradeFits {
			return req.Strategy, []string{"pg_upgrade is not possible: " + reason}, nil
		}

		return req.Strategy, nil, nil
	case models.UpgradeStrategyLogical:
		return req.Strategy, nil, nil
	case models.UpgradeStrategyAuto, "":
		if pgUpgradeFits {
			return models.UpgradeStrategyPGUpgrade, nil, nil
		}

		return models.UpgradeStrategyLogical, nil, []string{"falling back to dump/restore: " + reason}
	}

	return req.Strategy, []string{fmt.Sprintf("unknown strategy %q", req.Strategy)}, nil
}

// CheckIsolation proves the upgrade writes only into the clone's own dataset, so the source
// pool, the snapshot and sibling clones of every branch stay untouched.
func CheckIsolation(in IsolationInput) []string {
	var blockers []string

	dataset := path.Clean(in.Clone.Dataset)
	pool := path.Clean(in.PoolDataset)

	switch {
	case in.Clone.Dataset == "":
		return []string{"clone dataset is unknown; refusing to upgrade without proving isolation"}
	case dataset == pool || in.PoolDataset == "":
		return []string{fmt.Sprintf("clone dataset %q is the pool itself", in.Clone.Dataset)}
	case !strings.HasPrefix(dataset, pool+"/"):
		blockers = append(blockers, fmt.Sprintf("clone dataset %q is outside pool %q", in.Clone.Dataset, in.PoolDataset))
	case strings.Contains(dataset, "@"):
		blockers = append(blockers, fmt.Sprintf("clone dataset %q is a snapshot, not a writable clone", in.Clone.Dataset))
	}

	if in.SnapshotID != "" && strings.HasPrefix(in.SnapshotID, dataset+"@") {
		blockers = append(blockers, fmt.Sprintf("snapshot %q belongs to the clone dataset; siblings would see the conversion", in.SnapshotID))
	}

	for _, s := range in.Siblings {
		if s.ID == in.Clone.ID {
			continue
		}

		sib := path.Clean(s.Dataset)
		if sib == dataset || strings.HasPrefix(sib, dataset+"/") {
			blockers = append(blockers, fmt.Sprintf("clone %q on branch %q shares dataset %q", s.ID, s.Branch, s.Dataset))
		}
	}

	return blockers
}
