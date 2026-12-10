/*
2019 © Postgres.ai
*/

// Package srv contains API routes and handlers.
package srv

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/AlekSi/pointer"
	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
	"github.com/moby/moby/client"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"gitlab.com/postgres-ai/database-lab/v3/internal/billing"
	"gitlab.com/postgres-ai/database-lab/v3/internal/cloning"
	"gitlab.com/postgres-ai/database-lab/v3/internal/embeddedui"
	"gitlab.com/postgres-ai/database-lab/v3/internal/joe"
	"gitlab.com/postgres-ai/database-lab/v3/internal/logicalcdc"
	"gitlab.com/postgres-ai/database-lab/v3/internal/observer"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/physical"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/probe"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/metrics"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	v5 "gitlab.com/postgres-ai/database-lab/v3/internal/srv/v5"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/ws"
	"gitlab.com/postgres-ai/database-lab/v3/internal/supabase"
	"gitlab.com/postgres-ai/database-lab/v3/internal/telemetry"
	"gitlab.com/postgres-ai/database-lab/v3/internal/validator"
	"gitlab.com/postgres-ai/database-lab/v3/internal/webhooks"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util/goroutine"
	"gitlab.com/postgres-ai/database-lab/v3/version"
)

const metricsCollectionInterval = 15 * time.Second

// Server defines an HTTP server of the Database Lab.
type Server struct {
	validator            validator.Service
	Cloning              *cloning.Base
	provisioner          *provision.Provisioner
	Config               *srvCfg.Config
	configMu             sync.RWMutex
	retention            srvCfg.Retention
	retentionMu          sync.RWMutex
	globalCfg            global.Config
	globalMu             sync.RWMutex
	engProps             *global.EngineProps
	Retrieval            *retrieval.Retrieval
	Platform             *platform.Service
	Observer             *observer.Observer
	billingSvc           *billing.Billing
	wsService            WSService
	httpSrv              *http.Server
	docker               *client.Client
	pm                   *pool.Manager
	tm                   *telemetry.Agent
	startedAt            *models.LocalTime
	filtering            *log.Filtering
	reloadFn             func(server *Server) error
	webhookCh            chan webhooks.EventTyper
	metricsRegistry      *prometheus.Registry
	metricsCollector     *metrics.Collector
	metricsCancel        context.CancelFunc
	imageRegistry        *probe.Registry
	syncMonitor          *physical.SyncLagMonitor
	syncMonitorOnce      sync.Once
	governanceOnce       sync.Once
	verifyInFlight       sync.Map
	governance           *governanceAPI
	governancePolicyPath string
	joeService           *joe.Service
	cdcTrackerMu         sync.Mutex
	cdcTracker           *logicalcdc.StatusTracker
	cdcRunner            *logicalcdc.Runner
	cdcStatePath         string
	cdcStateMu           sync.Mutex
	cdcHoldMu            sync.Mutex
	cdcHoldStored        cdcHold
	cdcPool              string
	cdcStopped           bool
	logicalCDCMu         sync.RWMutex
	logicalCDC           srvCfg.LogicalCDC
	supabaseCtrlMu       sync.RWMutex
	supabaseController   *supabaseController
	supabaseStateRoot    string
	pullServiceMu        sync.RWMutex
	pullService          *PullService
	v5API                *v5.API
}

// WSService defines a service to manage web-sockets.
type WSService struct {
	upgrader    websocket.Upgrader
	uiManager   *embeddedui.UIManager
	tokenKeeper *ws.TokenKeeper
}

// NewServer initializes a new Server instance with provided configuration.
func NewServer(cfg *srvCfg.Config, globalCfg *global.Config, engineProps *global.EngineProps,
	dockerClient *client.Client, cloning *cloning.Base, provisioner *provision.Provisioner,
	retrievalSvc *retrieval.Retrieval, platform *platform.Service, billingSvc *billing.Billing, observer *observer.Observer,
	pm *pool.Manager, tm *telemetry.Agent, tokenKeeper *ws.TokenKeeper,
	filtering *log.Filtering, uiManager *embeddedui.UIManager, reloadConfigFn func(server *Server) error,
	webhookCh chan webhooks.EventTyper) *Server {
	startedAt := time.Now().Truncate(time.Second)

	metricsRegistry := prometheus.NewRegistry()
	m := metrics.NewMetrics()

	if err := m.Register(metricsRegistry); err != nil {
		log.Err("failed to register prometheus metrics:", err)
	}

	syncMonitor := physical.NewSyncLagMonitor(buildSyncAlertConfig(cfg))
	if err := syncMonitor.Metrics().Register(metricsRegistry); err != nil {
		log.Err("failed to register sync reliability prometheus metrics:", err)
	}

	cdcTracker := logicalcdc.NewStatusTracker(
		logicalcdc.SlotGuardConfig{},
		logicalcdc.DDLCaptureModeEventTrigger,
	)

	server := &Server{
		Config:      cfg,
		globalCfg:   *globalCfg,
		engProps:    engineProps,
		Cloning:     cloning,
		provisioner: provisioner,
		Retrieval:   retrievalSvc,
		Platform:    platform,
		Observer:    observer,
		wsService: WSService{
			upgrader:    websocket.Upgrader{},
			tokenKeeper: tokenKeeper,
			uiManager:   uiManager,
		},
		docker:            dockerClient,
		pm:                pm,
		tm:                tm,
		billingSvc:        billingSvc,
		filtering:         filtering,
		startedAt:         &models.LocalTime{Time: startedAt},
		reloadFn:          reloadConfigFn,
		webhookCh:         webhookCh,
		metricsRegistry:   metricsRegistry,
		imageRegistry:     probe.NewRegistry(),
		syncMonitor:       syncMonitor,
		cdcTracker:        cdcTracker,
		cdcRunner:         logicalcdc.NewRunner(cdcTracker),
		cdcStatePath:      defaultCDCStatePath(),
		supabaseStateRoot: supabase.DefaultStateRoot,
	}

	server.joeService = newJoeService(cloning, joe.NewPGXExecutor(cloning).WithStatementTimeout(server.joeStatementTimeout))
	server.joeService.SetCloneDiscarder(server.discardSessionClone)
	server.joeService.SetSessionLimits(cfg.Joe.MaxSessions, cfg.Joe.MaxUserSessions)

	// the hooks go in before the restore, which destroys the session clones no session uses.
	if server.Cloning != nil {
		server.Cloning.SetOnCloneRestarted(server.reapplySupabaseCloneIsolation)
		server.Cloning.SetOnCloneDestroyed(server.onCloneDestroyed)
	}

	server.restoreJoeSessions(defaultJoeSessionsPath())
	server.cdcHoldStored = loadCDCHold(cdcHoldPath(server.cdcStatePath))

	collector, err := metrics.NewCollector(m, cloning, retrievalSvc, pm, engineProps, dockerClient, startedAt)
	if err != nil {
		log.Err("failed to create metrics collector:", err)
	}

	server.metricsCollector = collector

	if collector != nil || retrievalSvc != nil {
		metricsCtx, metricsCancel := context.WithCancel(context.Background())
		server.metricsCancel = metricsCancel

		if collector != nil {
			goroutine.Loop(metricsCtx, "metrics collection", func() {
				collector.StartBackgroundCollection(metricsCtx, metricsCollectionInterval)
			})
		}

		if retrievalSvc != nil {
			retrievalSvc.SetPromotionGate(server.cdcPromotionGate)

			goroutine.Loop(metricsCtx, "sync health monitoring", func() {
				server.runSyncHealthPoller(metricsCtx, metricsCollectionInterval)
			})
		}
	}

	return server
}

// onCloneDestroyed runs once the cloning service has removed a clone, whatever removed it, and releases
// what the engine keeps for that clone.
func (s *Server) onCloneDestroyed(cloneID string) {
	if s.Observer != nil {
		s.Observer.RemoveObservingClone(cloneID)
	}

	s.getGovernance().onCloneDestroyed(cloneID)
	s.cleanupSupabaseStackForClone(cloneID)
	s.forgetJoeClone(cloneID)
}

func (s *Server) instanceStatus() *models.InstanceStatus {
	return s.instanceStatusForContext(context.Background())
}

func (s *Server) instanceStatusForContext(ctx context.Context) *models.InstanceStatus {
	cloningState := s.Cloning.GetCloningState()
	visibleClones := filterAuthorizedClones(ctx, cloningState.Clones)
	cloningState.Clones = visibleClones
	cloningState.NumClones = uint64(len(visibleClones))

	instanceStatus := &models.InstanceStatus{
		Status: &models.Status{
			Code:    models.StatusOK,
			Message: models.InstanceMessageOK,
		},
		Engine: models.Engine{
			Version:                   version.GetVersion(),
			Edition:                   s.engProps.GetEdition(),
			InstanceID:                s.engProps.InstanceID,
			BillingActive:             pointer.ToBool(s.engProps.BillingActive),
			StartedAt:                 s.startedAt,
			Telemetry:                 pointer.ToBool(s.Platform.IsTelemetryEnabled()),
			DisableConfigModification: pointer.ToBool(s.configModificationDisabled()),
		},
		Pools:        s.filterAuthorizedPoolEntries(ctx, s.provisioner.GetPoolEntryList()),
		Cloning:      cloningState,
		Provisioner:  s.provisioner.ContainerOptions(),
		CloneUpgrade: s.cloneUpgradeStatus(),
		Retrieving: models.Retrieving{
			Mode:        s.Retrieval.State.Mode(),
			Status:      s.Retrieval.State.Status(),
			Alerts:      s.Retrieval.State.Alerts(),
			LastRefresh: s.Retrieval.State.LastRefresh(),
		},
	}

	if spec := s.Retrieval.ScheduleSpec(); spec != nil {
		instanceStatus.Retrieving.NextRefresh = models.NewLocalTime(spec.Next(time.Now()))
	}

	s.summarizeStatus(instanceStatus)

	sync, err := s.Retrieval.ReportSyncStatus(context.Background())
	if err != nil {
		log.Warn(err)
	} else {
		instanceStatus.Synchronization = sync
	}

	return instanceStatus
}

func (s *Server) summarizeStatus(instance *models.InstanceStatus) {
	subsystems := []string{}
	if instance.Retrieving.Status == models.Failed {
		subsystems = append(subsystems, "retrieving")
	}

	if len(subsystems) > 0 {
		instance.Status = &models.Status{
			Code:    models.StatusWarning,
			Message: fmt.Sprintf("%s: %s", models.InstanceMessageWarning, strings.Join(subsystems, ", ")),
		}
	}
}

func attachSwaggerUI(r *mux.Router) error {
	swaggerUIPath, err := util.GetSwaggerUIPath()
	if err != nil {
		return errors.Wrap(err, "cannot find Swagger UI directory")
	}

	swaggerHandler := http.StripPrefix("/", http.FileServer(http.Dir(swaggerUIPath)))
	r.PathPrefix("/").Handler(swaggerHandler).Methods(http.MethodGet)

	return nil
}

func attachAPI(r *mux.Router) error {
	APIPath, err := util.GetAPIPath()
	if err != nil {
		return errors.Wrap(err, "cannot find API directory")
	}

	apiHandler := http.StripPrefix("/api/", http.FileServer(http.Dir(APIPath)))
	r.PathPrefix("/api/").Handler(apiHandler).Methods(http.MethodGet)

	return nil
}

// Reload reloads server configuration.
func (s *Server) Reload(cfg srvCfg.Config) {
	s.configMu.Lock()
	*s.Config = cfg
	s.configMu.Unlock()

	if s.joeService != nil {
		s.joeService.SetSessionLimits(cfg.Joe.MaxSessions, cfg.Joe.MaxUserSessions)
	}
}

// verificationToken returns the current verification token under the config lock so a token
// rotated by Reload is enforced on the next request.
func (s *Server) verificationToken() string {
	s.configMu.RLock()
	defer s.configMu.RUnlock()

	return s.Config.VerificationToken
}

// joeStatementTimeout returns the configured limit for one embedded Joe statement, read under the
// config lock so a value changed by Reload applies to the next statement.
func (s *Server) joeStatementTimeout() time.Duration {
	s.configMu.RLock()
	defer s.configMu.RUnlock()

	return s.Config.Joe.StatementTimeout
}

// configModificationDisabled reports whether the config-modification endpoints are disabled,
// reading under the config lock so a concurrent Reload (which replaces the whole struct) cannot
// tear the read.
func (s *Server) configModificationDisabled() bool {
	s.configMu.RLock()
	defer s.configMu.RUnlock()

	return s.Config.DisableConfigModification
}

// Retention returns a copy of the current retention config. The copy is safe to read after
// the lock is released because srvCfg.Retention holds only value-type fields; this lets the
// background sweeper and request handlers read it concurrently with SetRetention on reload.
func (s *Server) Retention() srvCfg.Retention {
	s.retentionMu.RLock()
	defer s.retentionMu.RUnlock()

	return s.retention
}

// GlobalConfig returns a copy of the global config. The copy is safe to read after the lock is
// released because global.Config holds only value-type fields.
func (s *Server) GlobalConfig() global.Config {
	s.globalMu.RLock()
	defer s.globalMu.RUnlock()

	return s.globalCfg
}

// SetGlobal replaces the global config under the write lock; called on config reload.
func (s *Server) SetGlobal(g global.Config) {
	s.globalMu.Lock()
	s.globalCfg = g
	s.globalMu.Unlock()
}

// SetRetention replaces the retention config under the write lock; called on config reload.
func (s *Server) SetRetention(r srvCfg.Retention) {
	s.retentionMu.Lock()
	s.retention = r
	s.retentionMu.Unlock()
}

// InitHandlers initializes handler functions of the HTTP server.
func (s *Server) InitHandlers() {
	r := s.newRouter()

	s.httpSrv = api.NewServer(fmt.Sprintf("%s:%d", s.Config.Host, s.Config.Port), mw.Logging(mw.Recover(r)))
}

// newRouter builds the API router with every route registered.
func (s *Server) newRouter() *mux.Router {
	// path variables are decoded by the router, so percent-encoded snapshot ids (as sent by
	// Swagger UI) reach the handlers in their raw form. Ids that must not contain a slash are
	// guarded by their own validators, not by the encoding.
	r := mux.NewRouter().StrictSlash(true)

	authMW := mw.NewAuth(s.verificationToken, s.Platform)

	r.HandleFunc("/status", authMW.Authorized(s.getInstanceStatus)).Methods(http.MethodGet)
	r.HandleFunc("/snapshots", authMW.Authorized(s.getSnapshots)).Methods(http.MethodGet)
	r.HandleFunc("/snapshot/{id:.*}", authMW.Authorized(s.getSnapshot)).Methods(http.MethodGet)
	r.HandleFunc("/snapshot", authMW.Authorized(s.createSnapshot)).Methods(http.MethodPost)
	r.HandleFunc("/snapshot/{id:.*}", authMW.Authorized(s.deleteSnapshot)).Methods(http.MethodDelete)
	r.HandleFunc("/snapshot/{id:.*}", authMW.Authorized(s.patchSnapshot)).Methods(http.MethodPatch)
	r.HandleFunc("/snapshot/clone", authMW.Authorized(s.createSnapshotClone)).Methods(http.MethodPost)
	r.HandleFunc("/clones", authMW.Authorized(s.clones)).Methods(http.MethodGet)
	r.HandleFunc("/clone", authMW.Authorized(s.createClone)).Methods(http.MethodPost)
	r.HandleFunc("/clone/{id}", authMW.Authorized(s.destroyClone)).Methods(http.MethodDelete)
	r.HandleFunc("/clone/{id}", authMW.Authorized(s.patchClone)).Methods(http.MethodPatch)
	r.HandleFunc("/clone/{id}", authMW.Authorized(s.getClone)).Methods(http.MethodGet)
	r.HandleFunc("/clone/{id}/reset", authMW.Authorized(s.resetClone)).Methods(http.MethodPost)
	r.HandleFunc("/clone/{id}/upgrade", authMW.Authorized(s.upgradeClone)).Methods(http.MethodPost)
	s.registerCheckpointRoutes(r, authMW)
	s.registerVerdictRoutes(r, authMW)
	r.HandleFunc("/observation/start", authMW.Authorized(s.startObservation)).Methods(http.MethodPost)
	r.HandleFunc("/observation/stop", authMW.Authorized(s.stopObservation)).Methods(http.MethodPost)
	r.HandleFunc("/observation/summary/{clone_id}/{session_id}", authMW.Authorized(s.sessionSummaryObservation)).Methods(http.MethodGet)
	r.HandleFunc("/observation/download", authMW.Authorized(s.downloadArtifact)).Methods(http.MethodGet)
	r.HandleFunc("/instance/retrieval", authMW.Authorized(s.retrievalState)).Methods(http.MethodGet)

	r.HandleFunc("/branches", authMW.Authorized(s.listBranches)).Methods(http.MethodGet)
	r.HandleFunc("/branch", authMW.Authorized(s.createBranch)).Methods(http.MethodPost)
	r.HandleFunc("/branch/snapshot", authMW.Authorized(s.snapshot)).Methods(http.MethodPost)
	// the log route is registered before the commit route so a branch named "snapshot" stays reachable.
	r.HandleFunc("/branch/{branchName}/log", authMW.Authorized(s.log)).Methods(http.MethodGet)
	r.HandleFunc("/branch/snapshot/{id:.*}", authMW.Authorized(s.getCommit)).Methods(http.MethodGet)
	r.HandleFunc("/branch/{branchName}", authMW.Authorized(s.deleteBranch)).Methods(http.MethodDelete)
	r.HandleFunc("/branch/{branchName}", authMW.Authorized(s.patchBranch)).Methods(http.MethodPatch)
	s.registerGovernanceRoutes(r, authMW)

	s.registerParityRoutes(r, authMW)

	s.registerJoeRoutes(r, authMW)
	s.registerDiffRoutes(r, authMW)
	s.registerSupabaseRoutes(r, authMW)
	s.registerPullRoutes(r, authMW)
	s.registerUpgradeV5Routes(r, authMW)

	// Sub-route /admin
	adminR := r.PathPrefix("/admin").Subrouter()
	adminR.Use(authMW.AdminMW)
	adminR.HandleFunc("/ws-auth", s.websocketAuth).Methods(http.MethodGet)
	adminR.HandleFunc("/config", s.getProjectedAdminConfig).Methods(http.MethodGet)
	adminR.HandleFunc("/config.yaml", s.getAdminConfigYaml).Methods(http.MethodGet)
	adminR.HandleFunc("/config", s.setProjectedAdminConfig).Methods(http.MethodPost)
	adminR.HandleFunc("/test-db-source", s.testDBSource).Methods(http.MethodPost)
	adminR.HandleFunc("/probe-source", s.probeSource).Methods(http.MethodPost)
	adminR.HandleFunc("/billing-status", s.billingStatus).Methods(http.MethodGet)
	adminR.HandleFunc("/activate", s.activate).Methods(http.MethodPost)

	r.HandleFunc("/instance/logs", authMW.WebSocketsMW(s.wsService.tokenKeeper, s.instanceLogs))

	// Health check.
	r.HandleFunc("/healthz", s.healthCheck).Methods(http.MethodGet, http.MethodPost)

	// Prometheus metrics endpoint.
	r.Handle("/metrics", s.metricsHandler()).Methods(http.MethodGet)

	// Full refresh
	r.HandleFunc("/full-refresh", authMW.Authorized(s.refresh)).Methods(http.MethodPost)
	s.registerMaskingRoutes(r, authMW)

	s.registerV5API(r, authMW)

	// Show Swagger UI on index page.
	if err := attachAPI(r); err != nil {
		log.Err("cannot load API description")
	}

	// Show Swagger UI on index page.
	if err := attachSwaggerUI(r); err != nil {
		log.Err("cannot start Swagger UI")
	}

	// Show not found error for all other possible routes.
	r.NotFoundHandler = http.HandlerFunc(api.SendNotFoundError)

	return r
}

// Run starts HTTP server on specified port in configuration. The provided context governs the
// background auto-deletion sweeper, which stops when the context is cancelled.
func (s *Server) Run(ctx context.Context) error {
	reportLaunching(s.Config)

	goroutine.Loop(ctx, "auto-deletion sweeper", func() { s.runAutoDeletion(ctx) })
	goroutine.Loop(ctx, "pull hold cleanup", func() { s.runPullHoldCleanup(ctx) })
	goroutine.Loop(ctx, "logical CDC hold recorder", func() { s.runCDCHoldRecorder(ctx) })
	goroutine.Go("logical CDC resume", s.resumeCDC)

	return s.httpSrv.ListenAndServe()
}

// Shutdown gracefully shuts down the server without interrupting any active connections.
func (s *Server) Shutdown(ctx context.Context) error {
	log.Msg("Server shutting down...")

	// a shutdown is not a stop: the slot stays and the stored CDC state brings the pipeline back.
	if s.cdcRunner != nil {
		if _, err := s.cdcRunner.Stop(ctx, logicalcdc.TeardownOptions{}); err != nil {
			log.Err("failed to stop logical CDC runner:", err)
		}
	}

	if s.metricsCancel != nil {
		s.metricsCancel()
	}

	err := s.httpSrv.Shutdown(ctx)

	// after the last request: the activity of commands run since the last session change is saved too.
	s.flushJoeSessions()

	return err
}

// Uptime returns the server uptime.
func (s *Server) Uptime() float64 {
	instanceStatus := s.instanceStatus()
	if instanceStatus.Engine.StartedAt != nil && !instanceStatus.Engine.StartedAt.IsZero() {
		return time.Since(instanceStatus.Engine.StartedAt.Time).Truncate(time.Second).Seconds()
	}

	return 0
}

// reportLaunching reports the launch of the HTTP server.
func reportLaunching(cfg *srvCfg.Config) {
	log.Msg(fmt.Sprintf("API server started listening on %s:%d.", cfg.Host, cfg.Port))
}

// metricsHandler returns an HTTP handler that collects and exposes Prometheus metrics.
func (s *Server) metricsHandler() http.Handler {
	handler := promhttp.HandlerFor(s.metricsRegistry, promhttp.HandlerOpts{})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.metricsCollector == nil {
			http.Error(w, "metrics collector not initialized", http.StatusServiceUnavailable)
			return
		}

		s.metricsCollector.CollectAndServe(handler, w, r)
	})
}
