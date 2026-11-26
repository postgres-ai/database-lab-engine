/*
2026 © Postgres.ai
*/

package joe

import (
	"context"
	"fmt"
	"strings"

	"github.com/rs/xid"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultMaxHistory   = 2000
	defaultHistoryLimit = 50
	maxHistoryLimit     = 500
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

func (s *Service) recordHistory(entry HistoryEntry) {
	entry.ID = "jh-" + xid.New().String()

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.maxHistory > 0 {
		if len(s.historyBuf) < s.maxHistory {
			s.historyBuf = append(s.historyBuf, entry)
			s.historyCount++
		} else {
			s.historyBuf[s.historyHead] = entry
			s.historyHead = (s.historyHead + 1) % s.maxHistory
		}
	}

	if entry.SessionID != "" {
		if sess, ok := s.sessions[entry.SessionID]; ok {
			sess.HistoryCount++
			sess.LastActiveAt = entry.ExecutedAt
		}
	}
}
