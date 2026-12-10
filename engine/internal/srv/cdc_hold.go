/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/internal/logicalcdc"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	cdcHoldFileName = "cdc_hold.json"

	// cdcHoldRecordInterval is how often the hold of the running pipeline is compared with the
	// recorded one.
	cdcHoldRecordInterval = time.Second

	defaultCDCHoldReason    = "unapproved column held under fail_closed masking policy"
	copyPendingHoldReason   = "initial logical CDC copy is pending or in progress"
	unreadableCDCHoldReason = "the recorded logical CDC hold could not be read"
)

// cdcHold is a snapshot promotion hold of logical CDC: the reasons its target is held and the pool
// whose snapshots it refuses, every pool when Pool is empty.
type cdcHold struct {
	Held    bool     `json:"held"`
	Reasons []string `json:"reasons,omitempty"`
	Pool    string   `json:"pool,omitempty"`
}

func (h cdcHold) covers(pool string) bool {
	return h.Held && (h.Pool == "" || h.Pool == pool)
}

func (h cdcHold) equal(other cdcHold) bool {
	return h.Held == other.Held && h.Pool == other.Pool && slices.Equal(h.Reasons, other.Reasons)
}

func cdcHoldPath(statePath string) string {
	if statePath == "" {
		return ""
	}

	return filepath.Join(filepath.Dir(statePath), cdcHoldFileName)
}

// loadCDCHold reads the recorded hold. A record that cannot be read holds every pool: it may stand
// for a held target.
func loadCDCHold(path string) cdcHold {
	if path == "" {
		return cdcHold{}
	}

	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cdcHold{}
	}

	var hold cdcHold

	if err == nil {
		err = json.Unmarshal(data, &hold)
	}

	if err != nil {
		log.Err("failed to read the recorded logical CDC hold, snapshots stay held until CDC loads its state:", err)

		return cdcHold{Held: true, Reasons: []string{unreadableCDCHoldReason}}
	}

	return hold
}

// storeCDCHoldLocked records hold, or removes the record when nothing is held. The caller holds
// cdcHoldMu.
func (s *Server) storeCDCHoldLocked(hold cdcHold) error {
	path := cdcHoldPath(s.cdcStatePath)

	if path != "" && !hold.Held {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove the recorded logical CDC hold: %w", err)
		}
	}

	if path != "" && hold.Held {
		if err := writeCDCFile(path, hold); err != nil {
			return err
		}
	}

	s.cdcHoldStored = hold

	return nil
}

// liveCDCHold returns the hold of this process's pipeline once it has loaded the masking state of its
// target (or while an initial copy is pending/in-progress), and false before that.
func (s *Server) liveCDCHold() (cdcHold, bool) {
	runner := s.CDCRunner()
	copyPending := runner.CopyPending()

	if !runner.HoldLoaded() {
		if !copyPending {
			return cdcHold{}, false
		}

		hold := s.cdcHoldStored
		if !hold.Held {
			hold = cdcHold{Held: true, Pool: s.cdcPool}
		} else if hold.Pool != s.cdcPool {
			// Keep both pools held until the new pipeline has restored its state.
			hold.Pool = ""
		}

		if !slices.Contains(hold.Reasons, copyPendingHoldReason) {
			hold.Reasons = append(slices.Clone(hold.Reasons), copyPendingHoldReason)
		}

		return hold, true
	}

	st := runner.Status()
	held := st.HeldPromotion || copyPending
	reasons := slices.Clone(st.HoldReasons)

	if copyPending {
		reasons = append(reasons, copyPendingHoldReason)
	}

	return cdcHold{Held: held, Reasons: reasons, Pool: s.cdcPool}, true
}

// currentCDCHold is the hold that applies now: none after an explicit stop, the live one once the
// pipeline has loaded its target's state, otherwise the recorded one, which stands for a target this
// process has not read yet, also when CDC never starts.
func (s *Server) currentCDCHold() cdcHold {
	s.cdcHoldMu.Lock()
	defer s.cdcHoldMu.Unlock()

	if s.cdcStopped {
		return cdcHold{}
	}

	if live, ok := s.liveCDCHold(); ok {
		return live
	}

	return s.cdcHoldStored
}

// cdcPromotionGate reports whether logical CDC holds snapshot promotion for pool (for example,
// fail_closed held an unapproved column) and why.
func (s *Server) cdcPromotionGate(pool string) (bool, []string) {
	hold := s.currentCDCHold()
	if !hold.covers(pool) {
		return false, nil
	}

	if len(hold.Reasons) > 0 {
		return true, slices.Clone(hold.Reasons)
	}

	return true, []string{defaultCDCHoldReason}
}

// rejectHeldPromotion answers 409 while CDC holds snapshot promotion for pool and reports whether it did.
func (s *Server) rejectHeldPromotion(w http.ResponseWriter, pool string) bool {
	held, reasons := s.cdcPromotionGate(pool)
	if !held {
		return false
	}

	msg := fmt.Sprintf("%s: %s", retrieval.ErrPromotionHeld.Error(), strings.Join(reasons, "; "))
	if err := api.WriteJSON(w, http.StatusConflict, models.New(models.ErrCodeBadRequest, msg)); err != nil {
		log.Err("failed to report a held snapshot promotion:", err)
	}

	return true
}

// recordCDCHold records the live hold when it differs from the recorded one, so that the hold outlives
// an engine restart until the pipeline has loaded its target's state again.
func (s *Server) recordCDCHold() {
	s.cdcHoldMu.Lock()
	defer s.cdcHoldMu.Unlock()

	if s.cdcStopped {
		return
	}

	live, ok := s.liveCDCHold()
	if !ok || live.equal(s.cdcHoldStored) {
		return
	}

	if err := s.storeCDCHoldLocked(live); err != nil {
		log.Err("failed to record the logical CDC hold:", err)
	}
}

func (s *Server) runCDCHoldRecorder(ctx context.Context) {
	ticker := time.NewTicker(cdcHoldRecordInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.recordCDCHold()
		}
	}
}

// releaseCDCHold opens the gate after an explicit stop and forgets the recorded hold. The target keeps
// its hold, which applies again once a later start has loaded it. A stop that left the pipeline running
// releases nothing.
func (s *Server) releaseCDCHold() {
	if s.CDCRunner().Active() {
		return
	}

	s.cdcHoldMu.Lock()
	defer s.cdcHoldMu.Unlock()

	s.cdcStopped = true

	if err := s.storeCDCHoldLocked(cdcHold{}); err != nil {
		log.Err("failed to forget the recorded logical CDC hold:", err)
	}
}

// startCDCRunner starts the pipeline of cfg and binds its hold and provenance to pool.
func (s *Server) startCDCRunner(cfg logicalcdc.ConsumerConfig, pool string) (models.CDCStatus, error) {
	s.cdcHoldMu.Lock()
	defer s.cdcHoldMu.Unlock()

	prevPool := s.cdcPool
	prevStopped := s.cdcStopped
	s.cdcPool = strings.TrimSpace(pool)
	s.cdcStopped = false

	status, err := s.CDCRunner().Start(cfg)
	if err != nil {
		s.cdcPool = prevPool
		s.cdcStopped = prevStopped

		return status, err
	}

	return status, nil
}

// validateCDCPool checks that pool is non-empty and exists in the server's pool manager.
func (s *Server) validateCDCPool(pool string) error {
	pool = strings.TrimSpace(pool)
	if pool == "" {
		return errors.New("pool is required for logical CDC")
	}

	if s.pm == nil {
		return fmt.Errorf("pool %q not found: no pools are configured", pool)
	}

	if _, err := s.pm.GetFSManager(pool); err != nil {
		return fmt.Errorf("pool %q not found", pool)
	}

	return nil
}
