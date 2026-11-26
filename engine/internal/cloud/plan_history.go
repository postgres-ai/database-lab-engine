/*
2026 © Postgres.ai
*/

package cloud

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	fingerprintBytes = 8
	// DefaultHistoryPerFingerprint bounds how many plan pairs a query keeps.
	DefaultHistoryPerFingerprint = 50
	// DefaultHistoryFingerprints bounds how many distinct queries the store keeps.
	DefaultHistoryFingerprints = 1000
	// DefaultHistoryMaxBytes bounds the total payload bytes kept in memory (16 MiB).
	DefaultHistoryMaxBytes = 16 << 20
	placeholder            = "?"
	listPlaceholder        = "(...)"
)

// NormalizeSQL rewrites a query to a canonical form: comments dropped, literals and parameters
// replaced by ?, IN lists and VALUES rows of placeholders collapsed, whitespace squeezed and
// everything outside quoted identifiers lowercased. Two queries that differ only in constants
// normalize to the same text.
func NormalizeSQL(query string) string {
	tokens := tokenize(query)
	out := make([]string, 0, len(tokens))

	for _, tok := range tokens {
		out = append(out, tok)
		out = collapseList(out)
	}

	return strings.Join(out, " ")
}

// Fingerprint returns a stable identifier of the normalized query.
func Fingerprint(query string) string {
	sum := sha256.Sum256([]byte(NormalizeSQL(query)))
	return hex.EncodeToString(sum[:fingerprintBytes])
}

// collapseList folds "( ? , ? , ? )" at the tail of out into "(...)".
func collapseList(out []string) []string {
	n := len(out)
	// the shortest foldable list is "( ? )".
	const shortestList = 3

	closing := n - 1
	if n < shortestList || out[closing] != ")" {
		return out
	}

	i := closing - 1
	for i > 0 && (out[i] == placeholder || out[i] == "," || out[i] == listPlaceholder) {
		i--
	}

	if out[i] != "(" || i == closing-1 {
		return out
	}

	return append(out[:i], listPlaceholder)
}

func tokenize(q string) []string {
	var tokens []string

	for i := 0; i < len(q); {
		c := q[i]

		switch {
		case isSpace(c):
			i++
		case strings.HasPrefix(q[i:], "--"):
			i = skipTo(q, i, "\n", 1)
		case strings.HasPrefix(q[i:], "/*"):
			i = skipTo(q, i+len("/*"), "*/", len("*/"))
		case c == '\'':
			tokens = append(tokens, placeholder)
			i = skipQuoted(q, i, '\'', false)
		case (c == 'e' || c == 'E') && i+1 < len(q) && q[i+1] == '\'':
			tokens = append(tokens, placeholder)
			i = skipQuoted(q, i+1, '\'', true)
		case (c == 'b' || c == 'B' || c == 'x' || c == 'X') && i+1 < len(q) && q[i+1] == '\'':
			tokens = append(tokens, placeholder)
			i = skipQuoted(q, i+1, '\'', false)
		case c == '"':
			end := skipQuoted(q, i, '"', false)
			tokens = append(tokens, q[i:end])
			i = end
		case c == '$':
			i = dollarToken(q, i, &tokens)
		case isDigit(c) || c == '.' && i+1 < len(q) && isDigit(q[i+1]):
			tokens = append(tokens, placeholder)
			i = skipNumber(q, i)
		case isIdentStart(c):
			j := i
			for j < len(q) && isIdentPart(q[j]) {
				j++
			}

			tokens = append(tokens, strings.ToLower(q[i:j]))
			i = j
		default:
			j := i + 1
			for j < len(q) && isOperator(c) && isOperator(q[j]) {
				j++
			}

			tokens = append(tokens, q[i:j])
			i = j
		}
	}

	return tokens
}

func dollarToken(q string, i int, tokens *[]string) int {
	j := i + 1
	for j < len(q) && isDigit(q[j]) {
		j++
	}

	if j > i+1 {
		*tokens = append(*tokens, placeholder)
		return j
	}

	for j < len(q) && (isIdentStart(q[j]) || isDigit(q[j])) {
		j++
	}

	if j >= len(q) || q[j] != '$' {
		*tokens = append(*tokens, "$")
		return i + 1
	}

	*tokens = append(*tokens, placeholder)
	tag := q[i : j+1]

	return skipTo(q, j+1, tag, len(tag))
}

func skipTo(q string, from int, sep string, width int) int {
	idx := strings.Index(q[from:], sep)
	if idx < 0 {
		return len(q)
	}

	return from + idx + width
}

// skipQuoted returns the index after the closing quote. Backslash escapes apply only to E”
// strings, matching standard_conforming_strings = on.
func skipQuoted(q string, i int, quote byte, backslash bool) int {
	for j := i + 1; j < len(q); j++ {
		if backslash && q[j] == '\\' {
			j++
			continue
		}

		if q[j] != quote {
			continue
		}

		if j+1 < len(q) && q[j+1] == quote {
			j++
			continue
		}

		return j + 1
	}

	return len(q)
}

func skipNumber(q string, i int) int {
	j := i
	for j < len(q) && (isDigit(q[j]) || q[j] == '.' || q[j] == '_') {
		j++
	}

	if j < len(q) && (q[j] == 'e' || q[j] == 'E') {
		j++
		if j < len(q) && (q[j] == '+' || q[j] == '-') {
			j++
		}

		for j < len(q) && isDigit(q[j]) {
			j++
		}
	}

	return j
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }
func isDigit(c byte) bool { return c >= '0' && c <= '9' }
func isIdentStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}
func isIdentPart(c byte) bool { return isIdentStart(c) || isDigit(c) || c == '$' }
func isOperator(c byte) bool  { return strings.IndexByte("+-*/<>=~!@#%^&|`?", c) >= 0 }

// PGSSRow is one pg_stat_statements row as collected by monitoring.
type PGSSRow struct {
	QueryID        string  `json:"queryid,omitempty"`
	Query          string  `json:"query"`
	Calls          int64   `json:"calls"`
	TotalExecTime  float64 `json:"totalExecTime"`
	SharedBlksHit  int64   `json:"sharedBlksHit"`
	SharedBlksRead int64   `json:"sharedBlksRead"`
}

// PGSSSnapshot is a pg_stat_statements sample with its capture time and the dominant wait
// event per fingerprint, as sampled from pg_stat_activity or pg_wait_sampling.
type PGSSSnapshot struct {
	CapturedAt time.Time         `json:"capturedAt"`
	Rows       []PGSSRow         `json:"rows"`
	WaitEvents map[string]string `json:"waitEvents,omitempty"`
}

type pgssTotals struct {
	calls     int64
	totalTime float64
	hit, read int64
}

func aggregate(rows []PGSSRow) map[string]pgssTotals {
	out := map[string]pgssTotals{}

	for _, r := range rows {
		fp := Fingerprint(r.Query)
		t := out[fp]
		t.calls += r.Calls
		t.totalTime += r.TotalExecTime
		t.hit += r.SharedBlksHit
		t.read += r.SharedBlksRead
		out[fp] = t
	}

	return out
}

// MacroMetricsFromPGSS turns two pg_stat_statements snapshots into per-fingerprint rates.
// Rows of one normalized query (several queryids after a schema change, for instance) are
// summed. A counter that went backwards means a reset, and the later sample is used as is.
// Ranks order fingerprints by total time spent in the interval.
func MacroMetricsFromPGSS(prev, curr PGSSSnapshot) (map[string]models.MonitoringMacroMetrics, error) {
	interval := curr.CapturedAt.Sub(prev.CapturedAt).Seconds()
	if interval <= 0 {
		return nil, errors.New("snapshots must be ordered in time")
	}

	before, after := aggregate(prev.Rows), aggregate(curr.Rows)
	out := make(map[string]models.MonitoringMacroMetrics, len(after))

	for fp, a := range after {
		statsReset := false
		b := before[fp]

		if a.calls < b.calls {
			b = pgssTotals{}
			statsReset = true
		}

		d := pgssTotals{calls: a.calls - b.calls, totalTime: a.totalTime - b.totalTime, hit: a.hit - b.hit, read: a.read - b.read}
		if d.calls < 0 {
			d.calls = 0
			statsReset = true
		}

		if d.totalTime < 0 {
			d.totalTime = 0
			statsReset = true
		}

		if d.hit < 0 {
			d.hit = 0
			statsReset = true
		}

		if d.read < 0 {
			d.read = 0
			statsReset = true
		}

		if d.calls == 0 && !statsReset {
			continue
		}

		var meanTimeMs float64
		if d.calls > 0 {
			meanTimeMs = d.totalTime / float64(d.calls)
		}

		out[fp] = models.MonitoringMacroMetrics{
			CallsPerSec:        float64(d.calls) / interval,
			TotalTimeMs:        d.totalTime,
			MeanTimeMs:         meanTimeMs,
			SharedBlksHit:      d.hit,
			SharedBlksRead:     d.read,
			TopWaitEvent:       curr.WaitEvents[fp],
			StatsResetDetected: statsReset,
		}
	}

	keys := make([]string, 0, len(out))
	for fp := range out {
		keys = append(keys, fp)
	}

	sort.Slice(keys, func(i, j int) bool {
		if out[keys[i]].TotalTimeMs != out[keys[j]].TotalTimeMs {
			return out[keys[i]].TotalTimeMs > out[keys[j]].TotalTimeMs
		}

		return keys[i] < keys[j]
	})

	for i, fp := range keys {
		m := out[fp]
		m.PGSSRank = i + 1
		out[fp] = m
	}

	return out, nil
}

// RecordInput is one before/after plan pair to store.
type RecordInput struct {
	Query      string                         `json:"query"`
	Owner      string                         `json:"owner,omitempty"`
	BeforePlan json.RawMessage                `json:"beforePlan,omitempty"`
	AfterPlan  json.RawMessage                `json:"afterPlan,omitempty"`
	Label      string                         `json:"label,omitempty"`
	Metrics    *models.MonitoringMacroMetrics `json:"metrics,omitempty"`
}

// PlanHistoryStore keeps plan pairs per fingerprint in memory, enriched with the latest known
// monitoring metrics. Retention is bounded by entries per fingerprint, distinct fingerprints,
// and total payload byte size.
type PlanHistoryStore struct {
	mu              sync.RWMutex
	entries         map[string][]models.LinkedPlanEntry
	order           []string
	metrics         map[string]models.MonitoringMacroMetrics
	perFingerprint  int
	maxFingerprints int
	maxBytes        int
	totalBytes      int
	now             func() time.Time
}

// NewPlanHistoryStore creates a bounded store. The clock is injectable for tests; nil means time.Now.
func NewPlanHistoryStore(perFingerprint, maxFingerprints int, now func() time.Time) *PlanHistoryStore {
	if perFingerprint <= 0 {
		perFingerprint = DefaultHistoryPerFingerprint
	}

	if maxFingerprints <= 0 {
		maxFingerprints = DefaultHistoryFingerprints
	}

	if now == nil {
		now = time.Now
	}

	return &PlanHistoryStore{
		entries:         map[string][]models.LinkedPlanEntry{},
		metrics:         map[string]models.MonitoringMacroMetrics{},
		perFingerprint:  perFingerprint,
		maxFingerprints: maxFingerprints,
		maxBytes:        DefaultHistoryMaxBytes,
		now:             now,
	}
}

// WithMaxBytes overrides the total payload byte cap and evicts existing entries if needed.
// Non-positive values keep the current limit.
func (s *PlanHistoryStore) WithMaxBytes(maxBytes int) *PlanHistoryStore {
	if maxBytes <= 0 {
		return s
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.maxBytes = maxBytes
	s.evictLocked()

	return s
}

// TotalBytes returns the approximate payload bytes currently retained in memory.
func (s *PlanHistoryStore) TotalBytes() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.totalBytes
}

func entrySizeBytes(e models.LinkedPlanEntry) int {
	n := len(e.Fingerprint) + len(e.NormalizedSQL) + len(e.Owner) + len(e.BeforePlan) + len(e.AfterPlan) + len(e.Label)
	if e.Metrics != nil {
		n += len(e.Metrics.TopWaitEvent)
	}

	return n
}

// UpdateMetrics replaces the monitoring metrics later records are linked to.
func (s *PlanHistoryStore) UpdateMetrics(m map[string]models.MonitoringMacroMetrics) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.metrics = make(map[string]models.MonitoringMacroMetrics, len(m))
	for k, v := range m {
		s.metrics[k] = v
	}
}

// Record normalizes the query, links the entry to monitoring metrics and stores it. Metrics in
// the input win over the ones from UpdateMetrics.
func (s *PlanHistoryStore) Record(in RecordInput) (models.LinkedPlanEntry, error) {
	if strings.TrimSpace(in.Query) == "" {
		return models.LinkedPlanEntry{}, errors.New("query is required")
	}

	if len(in.BeforePlan) == 0 && len(in.AfterPlan) == 0 {
		return models.LinkedPlanEntry{}, errors.New("at least one of beforePlan and afterPlan is required")
	}

	for _, p := range []json.RawMessage{in.BeforePlan, in.AfterPlan} {
		if len(p) > 0 && !json.Valid(p) {
			return models.LinkedPlanEntry{}, errors.New("plans must be valid json")
		}
	}

	s.mu.RLock()
	maxBytes := s.maxBytes
	s.mu.RUnlock()

	owner := strings.TrimSpace(in.Owner)

	rawSize := len(in.Query) + len(owner) + len(in.BeforePlan) + len(in.AfterPlan) + len(in.Label)
	if rawSize > maxBytes {
		return models.LinkedPlanEntry{}, fmt.Errorf("plan entry exceeds maximum store size of %d bytes", maxBytes)
	}

	normalized := NormalizeSQL(in.Query)
	sum := sha256.Sum256([]byte(normalized))
	fp := hex.EncodeToString(sum[:fingerprintBytes])

	s.mu.Lock()
	defer s.mu.Unlock()

	entry := models.LinkedPlanEntry{Fingerprint: fp, NormalizedSQL: normalized, Owner: owner, BeforePlan: in.BeforePlan,
		AfterPlan: in.AfterPlan, Label: in.Label, CapturedAt: s.now().UTC(), Metrics: in.Metrics}

	if entry.Metrics == nil {
		if m, ok := s.metrics[fp]; ok {
			entry.Metrics = &m
		}
	}

	sz := entrySizeBytes(entry)
	if sz > s.maxBytes {
		return models.LinkedPlanEntry{}, fmt.Errorf("plan entry exceeds maximum store size of %d bytes", s.maxBytes)
	}

	if _, ok := s.entries[fp]; !ok {
		s.order = append(s.order, fp)
	}

	list := append(s.entries[fp], entry)
	s.totalBytes += sz

	if len(list) > s.perFingerprint {
		drop := len(list) - s.perFingerprint
		for _, dropped := range list[:drop] {
			s.totalBytes -= entrySizeBytes(dropped)
		}

		list = list[drop:]
	}

	s.entries[fp] = list
	s.evictLocked()

	return entry, nil
}

func (s *PlanHistoryStore) evictLocked() {
	for len(s.order) > s.maxFingerprints {
		oldest := s.order[0]
		for _, e := range s.entries[oldest] {
			s.totalBytes -= entrySizeBytes(e)
		}

		delete(s.entries, oldest)
		s.order = s.order[1:]
	}

	for s.totalBytes > s.maxBytes && len(s.order) > 0 {
		oldest := s.order[0]
		list := s.entries[oldest]

		if len(list) == 0 {
			delete(s.entries, oldest)
			s.order = s.order[1:]

			continue
		}

		s.totalBytes -= entrySizeBytes(list[0])
		list = list[1:]

		if len(list) == 0 {
			delete(s.entries, oldest)
			s.order = s.order[1:]
		} else {
			s.entries[oldest] = list
		}
	}
}

// HistoryFilter narrows List.
type HistoryFilter struct {
	Fingerprint string
	Query       string
	Owner       string
	Limit       int
}

// List returns entries newest first. Query, when set, is fingerprinted and wins over Fingerprint.
func (s *PlanHistoryStore) List(f HistoryFilter) []models.LinkedPlanEntry {
	if f.Query != "" {
		f.Fingerprint = Fingerprint(f.Query)
	}

	ownerFilter := strings.TrimSpace(f.Owner)

	s.mu.RLock()
	defer s.mu.RUnlock()

	out := []models.LinkedPlanEntry{}

	for fp, list := range s.entries {
		if f.Fingerprint != "" && fp != f.Fingerprint {
			continue
		}

		for _, entry := range list {
			if ownerFilter != "" && !strings.EqualFold(entry.Owner, ownerFilter) {
				continue
			}

			out = append(out, entry)
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CapturedAt.Equal(out[j].CapturedAt) {
			return out[i].CapturedAt.After(out[j].CapturedAt)
		}

		return out[i].Fingerprint < out[j].Fingerprint
	})

	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}

	return out
}
