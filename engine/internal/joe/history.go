/*
2026 © Postgres.ai
*/

package joe

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/rs/xid"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultMaxHistory      = 2000
	defaultHistoryLimit    = 50
	maxHistoryLimit        = 500
	maxHistoryFieldBytes   = 16 * 1024        // 16 KiB cap per Query / PlanText field
	defaultMaxHistoryBytes = 16 * 1024 * 1024 // 16 MiB total history ring budget
	historyTruncatedMarker = "…[truncated]"
	historyBufGrowthFactor = 2
)

// History returns normalized plan and command history ordered newest-first, enforcing caller
// isolation when an authenticated caller is attached to ctx.
func (s *Service) History(ctx context.Context, filter HistoryFilter) (HistoryResponse, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = defaultHistoryLimit
	}

	if limit > maxHistoryLimit {
		limit = maxHistoryLimit
	}

	sessionID := strings.TrimSpace(filter.SessionID)
	cloneID := strings.TrimSpace(filter.CloneID)
	fingerprint := strings.TrimSpace(filter.Fingerprint)
	command := strings.TrimSpace(filter.Command)
	caller, hasCaller := CallerFromContext(ctx)

	s.mu.RLock()

	if hasCaller && sessionID != "" {
		if sess, ok := s.sessions[sessionID]; ok && !strings.EqualFold(sess.User, caller) {
			s.mu.RUnlock()

			return HistoryResponse{}, models.New(models.ErrCodeUnauthorized, fmt.Sprintf("access denied to joe session %q", sessionID))
		}
	}

	matched := make([]HistoryEntry, 0)
	bufLen := len(s.historyBuf)

	for k := 0; k < s.historyCount; k++ {
		idx := (s.historyHead + s.historyCount - 1 - k) % bufLen
		entry := s.historyBuf[idx]

		if hasCaller && !strings.EqualFold(entry.User, caller) {
			continue
		}

		if sessionID != "" && entry.SessionID != sessionID {
			continue
		}

		if cloneID != "" && entry.CloneID != cloneID {
			continue
		}

		if fingerprint != "" && entry.Fingerprint != fingerprint {
			continue
		}

		if command != "" && entry.Command != command {
			continue
		}

		matched = append(matched, entry)
	}

	s.mu.RUnlock()

	total := len(matched)

	if len(matched) > limit {
		matched = matched[:limit]
	}

	return HistoryResponse{
		Entries: matched,
		Total:   total,
	}, nil
}

func truncateHistoryField(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}

	markerLen := len(historyTruncatedMarker)
	if maxBytes <= markerLen {
		return historyTruncatedMarker[:maxBytes]
	}

	cut := maxBytes - markerLen
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}

	return s[:cut] + historyTruncatedMarker
}

func historyEntryBytes(e HistoryEntry) int {
	return len(e.ID) + len(e.User) + len(e.SessionID) + len(e.CloneID) +
		len(e.Command) + len(e.Fingerprint) + len(e.Query) + len(e.PlanText) + len(e.Status)
}

func (s *Service) evictOldestHistoryLocked() {
	if s.historyCount <= 0 || len(s.historyBuf) == 0 {
		s.historyHead = 0
		s.historyCount = 0
		s.historyBytes = 0

		return
	}

	oldest := s.historyBuf[s.historyHead]
	s.historyBytes -= historyEntryBytes(oldest)

	if s.historyBytes < 0 {
		s.historyBytes = 0
	}

	// Zero the slot so evicted Query/PlanText strings can be garbage collected.
	s.historyBuf[s.historyHead] = HistoryEntry{}
	s.historyHead = (s.historyHead + 1) % len(s.historyBuf)
	s.historyCount--

	if s.historyCount == 0 {
		s.historyHead = 0
		s.historyBytes = 0
	}
}

func (s *Service) recordHistory(entry HistoryEntry) {
	entry.ID = "jh-" + xid.New().String()
	entry.Query = truncateHistoryField(entry.Query, maxHistoryFieldBytes)
	entry.PlanText = truncateHistoryField(entry.PlanText, maxHistoryFieldBytes)
	entrySize := historyEntryBytes(entry)

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.maxHistory > 0 {
		if s.maxHistoryBytes > 0 {
			for s.historyCount > 0 && s.historyBytes+entrySize > s.maxHistoryBytes {
				s.evictOldestHistoryLocked()
			}
		}

		if s.maxHistoryBytes <= 0 || entrySize <= s.maxHistoryBytes {
			if s.historyCount >= s.maxHistory {
				s.evictOldestHistoryLocked()
			}

			if s.historyCount == len(s.historyBuf) && len(s.historyBuf) < s.maxHistory {
				if s.historyHead != 0 {
					reordered := make(
						[]HistoryEntry,
						s.historyCount,
						min(s.maxHistory, max(len(s.historyBuf)*historyBufGrowthFactor, s.historyCount+1)),
					)
					first := copy(reordered, s.historyBuf[s.historyHead:])
					copy(reordered[first:], s.historyBuf[:s.historyHead])
					s.historyBuf = reordered
					s.historyHead = 0
				}

				s.historyBuf = append(s.historyBuf, entry)
			} else {
				tail := (s.historyHead + s.historyCount) % len(s.historyBuf)
				s.historyBuf[tail] = entry
			}

			s.historyCount++
			s.historyBytes += entrySize
		}
	}

	if entry.SessionID != "" {
		if sess, ok := s.sessions[entry.SessionID]; ok {
			sess.HistoryCount++
			sess.LastActiveAt = entry.ExecutedAt
		}
	}
}
