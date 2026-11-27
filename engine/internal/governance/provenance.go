/*
2026 © Postgres.ai
*/

// Package governance stamps data provenance and enforces quotas and masking guardrails.
package governance

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/zfscmd"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// ZFS user properties carrying provenance on datasets and snapshots.
const (
	PropDataStateAt      = "dle:provenance_data_state_at"
	PropLagSeconds       = "dle:provenance_lag_seconds"
	PropMasked           = "dle:provenance_masked"
	PropCollationVersion = "dle:provenance_collation_version"
	PropSnapshotID       = "dle:provenance_snapshot_id"
	PropCreatedAt        = "dle:provenance_created_at"
	PropMaskingPolicySHA = "dle:masking_policy_sha"
	PropPGVersion        = "dle:pg_version"
	PropGlibcVersion     = "dle:glibc_version"
	PropParentBranch     = "dle:parent_branch"
)

// Kind is the type of entity provenance is stamped on.
type Kind string

// Entity kinds that carry provenance.
const (
	KindSnapshot Kind = "snapshot"
	KindBranch   Kind = "branch"
	KindClone    Kind = "clone"
)

// ErrAlreadyStamped is returned when provenance is stamped twice on the same entity.
var ErrAlreadyStamped = errors.New("provenance is immutable and already stamped")

// PropertyStore persists provenance as user properties of a ZFS dataset or snapshot.
type PropertyStore interface {
	SetProperty(property, value, target string) error
}

var (
	validPropertyNameRe  = regexp.MustCompile(`^[a-zA-Z0-9_.-]+:[a-zA-Z0-9_.-]+$`)
	validPropertyValueRe = regexp.MustCompile(`^[a-zA-Z0-9_.:/@+ -]+$`)
)

// ValidatePropertyName checks that property is a valid ZFS user property name without shell metacharacters.
func ValidatePropertyName(property string) error {
	if !validPropertyNameRe.MatchString(property) {
		return fmt.Errorf("invalid zfs property name %q", property)
	}

	return nil
}

// ValidatePropertyValue checks that value contains only safe provenance characters and no shell metacharacters.
func ValidatePropertyValue(value string) error {
	if !validPropertyValueRe.MatchString(value) {
		return fmt.Errorf("invalid zfs property value %q: contains disallowed characters", value)
	}

	return nil
}

// ValidateZFSTarget checks that target is a legal ZFS dataset or snapshot name.
func ValidateZFSTarget(target string) error {
	if !zfscmd.IsDatasetName(target) && !zfscmd.IsSnapshotName(target) {
		return fmt.Errorf("invalid zfs target %q", target)
	}

	return nil
}

// ZFSProperties writes user properties with the zfs binary, run directly without a shell.
type ZFSProperties struct {
	zfs *zfscmd.Client
}

// NewZFSProperties creates a ZFS property store that runs zfs on this host, through sudo when useSudo is set.
func NewZFSProperties(useSudo bool) *ZFSProperties {
	return NewZFSPropertiesWithRunner(runners.NewLocalStreamRunner(useSudo))
}

// NewZFSPropertiesWithRunner creates a ZFS property store that runs zfs through runner.
func NewZFSPropertiesWithRunner(runner runners.StreamRunner) *ZFSProperties {
	return &ZFSProperties{zfs: zfscmd.New(runner)}
}

// SetProperty validates inputs and sets a ZFS user property on target.
func (z *ZFSProperties) SetProperty(property, value, target string) error {
	if err := ValidatePropertyName(property); err != nil {
		return err
	}

	if err := ValidatePropertyValue(value); err != nil {
		return err
	}

	if err := ValidateZFSTarget(target); err != nil {
		return err
	}

	if err := z.zfs.Set(context.Background(), target, map[string]string{property: value}); err != nil {
		return fmt.Errorf("failed to set zfs property %s on %s: %w", property, target, err)
	}

	return nil
}

// Stamper keeps immutable provenance records in memory and mirrors them to ZFS properties.
type Stamper struct {
	mu      sync.RWMutex
	records map[string]models.Provenance
	props   PropertyStore
	now     func() time.Time
}

// NewStamper creates a stamper. A nil props keeps provenance in memory only.
func NewStamper(props PropertyStore) *Stamper {
	return &Stamper{records: make(map[string]models.Provenance), props: props, now: time.Now}
}

func recordKey(kind Kind, id string) string {
	return string(kind) + "/" + id
}

// Get returns the provenance stamped on the entity.
func (s *Stamper) Get(kind Kind, id string) (models.Provenance, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	p, ok := s.records[recordKey(kind, id)]

	return p, ok
}

// Delete removes an in-memory provenance stamp (for example when a clone is destroyed,
// so a newly created clone reusing the same ID cannot inherit stale masked provenance).
func (s *Stamper) Delete(kind Kind, id string) {
	if id == "" {
		return
	}

	s.mu.Lock()
	delete(s.records, recordKey(kind, id))
	s.mu.Unlock()
}

// Stamp records provenance on the entity and writes it to dataset when dataset is not empty.
// The first stamp wins: a later call returns the existing record with ErrAlreadyStamped.
// Nothing is recorded in memory when the ZFS write fails, so the stamp can be retried.
func (s *Stamper) Stamp(kind Kind, id, dataset string, p models.Provenance) (models.Provenance, error) {
	if id == "" {
		return models.Provenance{}, errors.New("entity id must not be empty")
	}

	key := recordKey(kind, id)

	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, ok := s.records[key]; ok {
		return existing, ErrAlreadyStamped
	}

	now := s.now().UTC()

	if p.CreatedAt == nil {
		p.CreatedAt = models.NewLocalTime(now)
	}

	if p.SourceDataStateAt != nil && p.LagSeconds == 0 {
		p.LagSeconds = LagSeconds(p.SourceDataStateAt.Time, now)
	}

	if s.props != nil && dataset != "" {
		if err := writeProperties(s.props, dataset, p); err != nil {
			return models.Provenance{}, err
		}
	}

	s.records[key] = p

	return p, nil
}

// Inherit stamps a child entity (a branch or clone) with the provenance of its parent snapshot.
// The child keeps the parent origin and only records the branch it was derived from.
func (s *Stamper) Inherit(
	kind Kind, id, dataset string, parent models.Provenance, parentBranch string,
) (models.Provenance, error) {
	child := parent
	child.CreatedAt = nil

	if parentBranch != "" {
		child.ParentBranch = parentBranch
	}

	return s.Stamp(kind, id, dataset, child)
}

// LagSeconds returns how far the data state lags behind now, never negative.
func LagSeconds(dataStateAt, now time.Time) int64 {
	if dataStateAt.IsZero() || now.Before(dataStateAt) {
		return 0
	}

	return int64(now.Sub(dataStateAt).Seconds())
}

// Properties renders provenance as ZFS user properties. Empty values are omitted.
func Properties(p models.Provenance) map[string]string {
	props := map[string]string{
		PropLagSeconds: strconv.FormatInt(p.LagSeconds, 10),
		PropMasked:     strconv.FormatBool(p.Masked),
	}

	optional := map[string]string{
		PropMaskingPolicySHA: p.MaskingPolicySHA,
		PropPGVersion:        p.PGVersion,
		PropGlibcVersion:     p.GlibcVersion,
		PropCollationVersion: p.CollationVersion,
		PropParentBranch:     p.ParentBranch,
		PropSnapshotID:       p.SnapshotID,
		PropDataStateAt:      formatTime(p.SourceDataStateAt),
		PropCreatedAt:        formatTime(p.CreatedAt),
	}

	for k, v := range optional {
		if strings.TrimSpace(v) != "" {
			props[k] = v
		}
	}

	return props
}

func formatTime(t *models.LocalTime) string {
	if t == nil || t.IsZero() {
		return ""
	}

	return t.UTC().Format(time.RFC3339)
}

func writeProperties(store PropertyStore, dataset string, p models.Provenance) error {
	props := Properties(p)

	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}

	sort.Strings(names)

	for _, name := range names {
		if err := store.SetProperty(name, props[name], dataset); err != nil {
			return fmt.Errorf("failed to stamp provenance on %s: %w", dataset, err)
		}
	}

	return nil
}
