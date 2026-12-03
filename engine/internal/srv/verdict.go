/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"fmt"
	"net/http"

	"github.com/gorilla/mux"
	"github.com/pkg/errors"
	"github.com/rs/xid"

	"gitlab.com/postgres-ai/database-lab/v3/internal/observer"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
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

	checkVerdictCloneUser = func(ctx context.Context, s *Server, cloneID string) error {
		if s.Cloning == nil {
			return errors.New("cloning service is not initialized")
		}

		return refuseRestrictedClone(ctx, s.Cloning, cloneID)
	}

	checkpointVerdictClone = func(ctx context.Context, s *Server, cloneID string) (string, error) {
		if s.Cloning == nil {
			return "", errors.New("cloning service is not initialized")
		}

		name := "pre-verify-" + xid.New().String()

		request := models.CheckpointCreateRequest{Name: name, Message: "ephemeral pre-migration checkpoint (reset_after)"}
		if _, err := s.Cloning.CreateCheckpoint(ctx, cloneID, request); err != nil {
			return "", err
		}

		return name, nil
	}

	rewindVerdictClone = func(s *Server, cloneID, checkpoint string) error {
		if _, err := s.Cloning.RewindCheckpoint(context.Background(), cloneID, checkpoint); err != nil {
			return err
		}

		dropVerdictCheckpoint(s, cloneID, checkpoint)

		return nil
	}

	dropVerdictCheckpoint = func(s *Server, cloneID, checkpoint string) {
		if err := s.Cloning.DeleteCheckpoint(context.Background(), cloneID, checkpoint); err != nil {
			log.Warn(fmt.Sprintf("failed to delete ephemeral checkpoint %s on clone %s: %v", checkpoint, cloneID, err))
		}
	}
)

const (
	errVerifyInProgress = "a migration verification is already running on this clone"
	errVerifyCheckpoint = "cannot take the checkpoint that reset_after rewinds to, the migration was not run"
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

	if err := checkVerdictCloneUser(r.Context(), s, cloneID); err != nil {
		api.SendError(w, r, err)
		return
	}

	// a verification changes the clone and may rewind it, so two of them must not overlap.
	// the refusal is a 409 so a caller can tell "retry once the other run finishes" from a bad request.
	if _, busy := s.verifyInFlight.LoadOrStore(cloneID, struct{}{}); busy {
		if err := api.WriteJSON(w, http.StatusConflict, models.New(models.ErrCodeBadRequest, errVerifyInProgress)); err != nil {
			api.SendError(w, r, err)
		}

		return
	}

	defer s.verifyInFlight.Delete(cloneID)

	if req.DBName != "" {
		clone.DB.DBName = req.DBName
	}

	// reset_after undoes the migration by rewinding to a checkpoint taken here. Without that
	// checkpoint the only way back is a full clone reset, which would discard everything else on
	// the clone, so the migration is not run at all.
	preVerifyCP := ""

	if req.ResetAfter {
		preVerifyCP, err = checkpointVerdictClone(r.Context(), s, cloneID)
		if err != nil {
			api.SendError(w, r, newVerifyCheckpointError(err))
			return
		}
	}

	migDB, err := openVerdictDB(r.Context(), clone, socketDir)
	if err != nil {
		if preVerifyCP != "" {
			dropVerdictCheckpoint(s, cloneID, preVerifyCP)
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

	if preVerifyCP != "" {
		if err := rewindVerdictClone(s, cloneID, preVerifyCP); err != nil {
			log.Err(fmt.Sprintf("failed to rewind clone %s to checkpoint %s after migration verification: %v", cloneID, preVerifyCP, err))
			recordCloneResetFailure(&verdict, err)
		}
	}

	if err := api.WriteJSON(w, http.StatusOK, verdict); err != nil {
		api.SendError(w, r, err)
		return
	}
}

// newVerifyCheckpointError keeps the code of the checkpoint failure, so a caller mistake stays a 4xx,
// and says in the message that nothing was executed.
func newVerifyCheckpointError(err error) error {
	code := models.ErrCodeInternal

	var modelErr *models.Error
	if errors.As(err, &modelErr) {
		code = modelErr.Code
	}

	return models.New(code, fmt.Sprintf("%s: %s", errVerifyCheckpoint, err.Error()))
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
