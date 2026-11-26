/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/gorilla/mux"
	"github.com/pkg/errors"
	"github.com/rs/xid"

	"gitlab.com/postgres-ai/database-lab/v3/internal/observer"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const noStatementIdx = -1

// testable hooks for clone lookup, DB connection opening, and post-verification reset.
var (
	openVerdictDB = func(ctx context.Context, clone *models.Clone, socketDir string) (observer.MigrationDB, error) {
		return observer.OpenPGXMigrationDB(ctx, clone, socketDir)
	}

	getVerdictClone = func(s *Server, cloneID string) (*models.Clone, string, error) {
		if s.Cloning == nil {
			return nil, "", errors.New("cloning service is not initialized")
		}

		clone, err := s.Cloning.GetClone(cloneID)
		if err != nil {
			return nil, "", err
		}

		cloneCopy := *clone

		globalCfg := s.GlobalConfig()
		if user := globalCfg.Database.User(); user != "" {
			cloneCopy.DB.Username = user
		}

		socketDir := ""
		if s.pm != nil {
			if cloneCopy.Snapshot != nil && cloneCopy.Snapshot.Pool != "" {
				if fsm, err := s.pm.GetFSManager(cloneCopy.Snapshot.Pool); err == nil && fsm != nil && fsm.Pool() != nil {
					socketDir = fsm.Pool().SocketDir()
				}
			}

			if socketDir == "" {
				if first := s.pm.First(); first != nil && first.Pool() != nil {
					socketDir = first.Pool().SocketDir()
				}
			}
		}

		return &cloneCopy, socketDir, nil
	}

	resetVerdictClone = func(s *Server, cloneID string) error {
		if s.Cloning == nil {
			return errors.New("cloning service is not initialized")
		}

		if err := s.Cloning.ResetClone(cloneID, types.ResetCloneRequest{}); err != nil {
			return err
		}

		// Wait until the asynchronous reset brings the clone back to StatusOK so immediate
		// follow-up calls against the clone do not observe connection refused / EOF.
		const (
			resetPollInterval = 100 * time.Millisecond
			resetWaitTimeout  = 60 * time.Second
		)

		deadline := time.Now().Add(resetWaitTimeout)

		for time.Now().Before(deadline) {
			cl, err := s.Cloning.GetClone(cloneID)
			if err != nil {
				return err
			}

			switch cl.Status.Code {
			case models.StatusOK:
				return nil
			case models.StatusFatal:
				return fmt.Errorf("clone reset failed: %s", cl.Status.Message)
			}

			time.Sleep(resetPollInterval)
		}

		return fmt.Errorf("timed out waiting for clone %s to become ready after reset", cloneID)
	}
)

func (s *Server) registerVerdictRoutes(r *mux.Router, authMW *mw.Auth) {
	r.HandleFunc("/clone/{id}/verify-migration", authMW.Authorized(s.verifyMigration)).Methods(http.MethodPost)
	r.HandleFunc("/verify-migration/analyze", authMW.Authorized(s.analyzeMigration)).Methods(http.MethodPost)
}

func (s *Server) analyzeMigration(w http.ResponseWriter, r *http.Request) {
	if r.Body == http.NoBody {
		api.SendBadRequestError(w, r, errEmptyRequestBody)
		return
	}

	var req *models.VerifyMigrationRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if req == nil {
		api.SendBadRequestError(w, r, errEmptyRequestBody)
		return
	}

	verifier := observer.NewMigrationVerifier()
	verdict := verifier.AnalyzeOnly(*req)

	statusCode := http.StatusOK
	if verdict.ExitCode == models.ExitCodeInvalidRequest {
		statusCode = http.StatusBadRequest
	}

	if err := api.WriteJSON(w, statusCode, verdict); err != nil {
		api.SendError(w, r, err)
		return
	}
}

func (s *Server) verifyMigration(w http.ResponseWriter, r *http.Request) {
	cloneID := mux.Vars(r)["id"]
	if cloneID == "" {
		api.SendBadRequestError(w, r, "ID must not be empty")
		return
	}

	if r.Body == http.NoBody {
		api.SendBadRequestError(w, r, errEmptyRequestBody)
		return
	}

	var req *models.VerifyMigrationRequest
	if err := api.ReadJSON(r, &req); err != nil {
		api.SendDecodeError(w, r, err)
		return
	}

	if req == nil {
		api.SendBadRequestError(w, r, errEmptyRequestBody)
		return
	}

	// validate request payload before touching the clone or opening DB connections.
	if errVerdict, invalid := validateVerifyMigrationRequest(*req); invalid {
		if writeErr := api.WriteJSON(w, http.StatusBadRequest, errVerdict); writeErr != nil {
			api.SendError(w, r, writeErr)
		}

		return
	}

	clone, socketDir, err := getVerdictClone(s, cloneID)
	if err != nil {
		api.SendNotFoundError(w, r)
		return
	}

	if err := s.authorizeCloneAccess(r, clone); err != nil {
		api.SendError(w, r, err)
		return
	}

	if req.DBName != "" {
		clone.DB.DBName = req.DBName
	}

	// When reset_after is requested, prefer taking a lightweight ZFS checkpoint before the
	// migration and rewinding + deleting it afterwards so existing clone state and user
	// checkpoints are preserved. Only fall back to a full clone reset if checkpoints are unavailable.
	preVerifyCP := ""

	if req.ResetAfter && s.Cloning != nil {
		cpName := "pre-verify-" + xid.New().String()
		if _, cpErr := s.Cloning.CreateCheckpoint(r.Context(), cloneID, models.CheckpointCreateRequest{
			Name:    cpName,
			Message: "ephemeral pre-migration checkpoint (reset_after)",
		}); cpErr == nil {
			preVerifyCP = cpName
		}
	}

	migDB, err := openVerdictDB(r.Context(), clone, socketDir)
	if err != nil {
		if preVerifyCP != "" {
			_ = s.Cloning.DeleteCheckpoint(context.Background(), cloneID, preVerifyCP)
		}

		api.SendError(w, r, errors.Wrap(err, "cannot connect to clone database"))

		return
	}

	verifier := observer.NewMigrationVerifier()
	verdict := verifier.Verify(r.Context(), migDB, *req)

	// close database sessions before rewinding or resetting the clone.
	if err := migDB.Close(context.Background()); err != nil {
		log.Warn(fmt.Sprintf("failed to close migration verifier connections for clone %s: %v", cloneID, err))
	}

	if req.ResetAfter {
		if preVerifyCP != "" {
			if _, rwErr := s.Cloning.RewindCheckpoint(context.Background(), cloneID, preVerifyCP); rwErr != nil {
				log.Err(fmt.Sprintf("failed to rewind clone %s to checkpoint %s after migration verification: %v", cloneID, preVerifyCP, rwErr))
				recordCloneResetFailure(&verdict, rwErr)
			} else if delErr := s.Cloning.DeleteCheckpoint(context.Background(), cloneID, preVerifyCP); delErr != nil {
				log.Warn(fmt.Sprintf("failed to delete ephemeral checkpoint %s on clone %s: %v", preVerifyCP, cloneID, delErr))
			}
		} else {
			if decision := s.getGovernance().evaluateCloneReset(r, cloneID, "", clone.DB.OwnerUser); !decision.Allowed {
				recordCloneResetFailure(&verdict, errors.New(decision.Reason))
			} else if err := resetVerdictClone(s, cloneID); err != nil {
				log.Err(fmt.Sprintf("failed to reset clone %s after migration verification: %v", cloneID, err))
				recordCloneResetFailure(&verdict, err)
			}
		}
	}

	if err := api.WriteJSON(w, http.StatusOK, verdict); err != nil {
		api.SendError(w, r, err)
		return
	}
}

func validateVerifyMigrationRequest(req models.VerifyMigrationRequest) (models.MigrationVerdict, bool) {
	if len(observer.ExtractStatements(req)) == 0 {
		return observer.NewMigrationVerifier().AnalyzeOnly(req), true
	}

	if _, _, err := observer.ParsePGTimeout(req.EffectiveLockTimeout()); err != nil {
		return newInvalidVerdictResponse(fmt.Sprintf("Invalid lock_timeout: %s", err.Error())), true
	}

	if _, _, err := observer.ParsePGTimeout(req.EffectiveStatementTimeout()); err != nil {
		return newInvalidVerdictResponse(fmt.Sprintf("Invalid statement_timeout: %s", err.Error())), true
	}

	return models.MigrationVerdict{}, false
}

func newInvalidVerdictResponse(summary string) models.MigrationVerdict {
	return models.MigrationVerdict{
		Verdict:            models.VerdictFail,
		ExitCode:           models.ExitCodeInvalidRequest,
		Succeeded:          false,
		Locks:              []models.MigrationLock{},
		Rewrites:           []models.TableRewrite{},
		Hazards:            []models.MigrationHazard{},
		InvalidConstraints: []models.InvalidConstraint{},
		Summary:            summary,
	}
}

func recordCloneResetFailure(verdict *models.MigrationVerdict, err error) {
	verdict.Hazards = append(verdict.Hazards, models.MigrationHazard{
		Code:           observer.HazardCloneResetFailed,
		Severity:       models.HazardSeverityWarning,
		StatementIndex: noStatementIdx,
		Message:        fmt.Sprintf("Failed to reset clone after verification: %s", err.Error()),
	})

	if verdict.Verdict == models.VerdictPass {
		verdict.Verdict = models.VerdictWarn
		verdict.Summary = fmt.Sprintf("%s Clone reset failed: %s.", verdict.Summary, err.Error())
	}
}
