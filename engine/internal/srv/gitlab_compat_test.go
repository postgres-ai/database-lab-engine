/*
2026 © Postgres.ai
*/

package srv

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/cloning"
	"gitlab.com/postgres-ai/database-lab/v3/internal/observer"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones/zfs"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/dbmarker"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/physical"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/metrics"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	v5 "gitlab.com/postgres-ai/database-lab/v3/internal/srv/v5"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/ws"
	"gitlab.com/postgres-ai/database-lab/v3/internal/telemetry"
	"gitlab.com/postgres-ai/database-lab/v3/internal/webhooks"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi/types"
	platformClient "gitlab.com/postgres-ai/database-lab/v3/pkg/client/platform"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	compatSharedToken   = "gitlab-shared-verification-token"
	compatPersonalToken = "gitlab-personal-token-alice"
	compatPlatformToken = "gitlab-platform-org-token"
	compatPoolName      = "dblab_pool"
	compatInitialSnapID = "dblab_pool@snapshot_20261125000000"
	compatSecondSnapID  = "dblab_pool/branch/main@snapshot_20261125010000"
)

type fakeZFSSnap struct {
	name          string
	parent        string
	child         string
	branch        string
	root          string
	dsa           string
	message       string
	clones        string
	protectedTill string
	deleteAt      string
	creationUnix  int64
}

// compatZFSRunner simulates the subset of ZFS CLI commands executed by pool.Manager and srv handlers
// so tests exercise the full production ZFS FSManager + Server routing stack without needing ZFS.
type compatZFSRunner struct {
	mu        sync.Mutex
	poolName  string
	mountDir  string
	snapshots map[string]*fakeZFSSnap
	snapOrder []string
	datasets  map[string]map[string]string // target -> prop -> value
}

func newCompatZFSRunner(poolName, mountDir string) *compatZFSRunner {
	now := time.Now().UTC().Unix()

	r := &compatZFSRunner{
		poolName: poolName,
		mountDir: mountDir,
		snapshots: map[string]*fakeZFSSnap{
			compatInitialSnapID: {
				name:         compatInitialSnapID,
				parent:       "-",
				child:        compatSecondSnapID,
				branch:       "-",
				root:         "-",
				dsa:          "20261125000000",
				message:      "-",
				clones:       "-",
				creationUnix: now - 3600,
			},
			compatSecondSnapID: {
				name:         compatSecondSnapID,
				parent:       compatInitialSnapID,
				child:        "-",
				branch:       "main",
				root:         "-",
				dsa:          "20261125010000",
				message:      "-",
				clones:       "-",
				creationUnix: now - 600,
			},
		},
		snapOrder: []string{compatSecondSnapID, compatInitialSnapID},
		datasets: map[string]map[string]string{
			poolName:                  {},
			poolName + "/branch/main": {},
		},
	}

	return r
}

func (r *compatZFSRunner) Run(cmd string, _ ...bool) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	switch {
	case strings.HasPrefix(cmd, "zfs set "):
		return r.handleSet(cmd)

	case strings.HasPrefix(cmd, "zfs get -H -o property,value -s local "):
		return r.handleGetProtection(cmd)

	case strings.HasPrefix(cmd, "zfs get -H -o name,property,value -s local -t snapshot "):
		return r.handleListProtection()

	case strings.HasPrefix(cmd, "zfs get -H -o value "):
		return r.handleGetSingle(cmd)

	case strings.HasPrefix(cmd, "zfs list -H -t snapshot -S ") && strings.Contains(cmd, "-o dle:branch,name"):
		return r.handleListAllBranches(), nil

	case strings.HasPrefix(cmd, "zfs list -H -t snapshot -o dle:branch,name "):
		return r.handleListAllBranches(), nil

	case strings.HasPrefix(cmd, "zfs list -H -t snapshot -o name,dle:parent,dle:child,dle:branch,dle:root,dblab:datastateat,dle:message,clones,dle:protected_till,dle:delete_at"):
		return r.handleGetRepoOrSnapshotProps(cmd)

	case strings.HasPrefix(cmd, "zfs list -Ho name,mountpoint -t filesystem"):
		return fmt.Sprintf("%s\t%s\n", r.poolName, filepath.Join(r.mountDir, r.poolName)), nil

	case strings.HasPrefix(cmd, "zfs list -po ") && strings.Contains(cmd, "-t filesystem"):
		return r.handleListFilesystems(), nil

	case strings.HasPrefix(cmd, "zfs list -po ") && strings.Contains(cmd, "-t snapshot"):
		return r.handleListSnapshots(), nil

	case strings.HasPrefix(cmd, "zfs list -H -o name -r "):
		return r.handleActiveDatasets(cmd), nil

	case strings.HasPrefix(cmd, "zfs clone "):
		return r.handleClone(cmd), nil

	case strings.HasPrefix(cmd, "zfs snapshot "):
		r.handleSnapshot(cmd)

		return "", nil

	case strings.HasPrefix(cmd, "zfs destroy "):
		r.handleDestroy(cmd)

		return "", nil

	case strings.HasPrefix(cmd, "zfs create "):
		fields := strings.Fields(cmd)
		if len(fields) > 0 {
			ds := fields[len(fields)-1]
			if _, ok := r.datasets[ds]; !ok {
				r.datasets[ds] = map[string]string{}
			}
		}

		return "", nil
	}

	return "", nil
}

func (r *compatZFSRunner) handleSet(cmd string) (string, error) {
	after := strings.TrimPrefix(cmd, "zfs set ")
	prop, rest, _ := strings.Cut(after, "=")
	closingQuote := strings.LastIndex(rest, `"`)
	if closingQuote <= 0 {
		return "", nil
	}

	val, err := strconv.Unquote(rest[:closingQuote+1])
	if err != nil {
		return "", err
	}

	target := strings.TrimSpace(rest[closingQuote+1:])

	if snap, ok := r.snapshots[target]; ok {
		r.setSnapProp(snap, prop, val)
		return "", nil
	}

	if _, ok := r.datasets[target]; !ok {
		r.datasets[target] = map[string]string{}
	}

	r.datasets[target][prop] = val

	return "", nil
}

func (r *compatZFSRunner) setSnapProp(snap *fakeZFSSnap, prop, val string) {
	if val == "" {
		val = "-"
	}

	switch prop {
	case "dle:branch":
		snap.branch = val
	case "dle:parent":
		snap.parent = val
	case "dle:child":
		snap.child = val
	case "dle:root":
		snap.root = val
	case "dblab:datastateat":
		snap.dsa = val
	case "dle:message":
		snap.message = val
	case "dle:protected_till":
		snap.protectedTill = val
	case "dle:delete_at":
		snap.deleteAt = val
	}
}

func (r *compatZFSRunner) getSnapProp(snap *fakeZFSSnap, prop string) string {
	var v string

	switch prop {
	case "dle:branch":
		v = snap.branch
	case "dle:parent":
		v = snap.parent
	case "dle:child":
		v = snap.child
	case "dle:root":
		v = snap.root
	case "dblab:datastateat":
		v = snap.dsa
	case "dle:message":
		v = snap.message
	case "clones":
		v = snap.clones
	case "dle:protected_till":
		v = snap.protectedTill
	case "dle:delete_at":
		v = snap.deleteAt
	}

	if v == "" {
		return "-"
	}

	return v
}

func (r *compatZFSRunner) handleGetProtection(cmd string) (string, error) {
	after := strings.TrimPrefix(cmd, "zfs get -H -o property,value -s local ")
	propsPart, target, _ := strings.Cut(after, " ")
	target = strings.TrimSpace(target)

	var b strings.Builder

	for _, prop := range strings.Split(propsPart, ",") {
		val := "-"
		if snap, ok := r.snapshots[target]; ok {
			val = r.getSnapProp(snap, prop)
		} else if ds, ok := r.datasets[target]; ok {
			if stored, exists := ds[prop]; exists && stored != "" {
				val = stored
			}
		}

		b.WriteString(prop + "\t" + val + "\n")
	}

	return b.String(), nil
}

func (r *compatZFSRunner) handleListProtection() (string, error) {
	var b strings.Builder

	for _, name := range r.snapOrder {
		snap, ok := r.snapshots[name]
		if !ok {
			continue
		}

		if snap.protectedTill != "" && snap.protectedTill != "-" {
			b.WriteString(snap.name + "\tdle:protected_till\t" + snap.protectedTill + "\n")
		}

		if snap.deleteAt != "" && snap.deleteAt != "-" {
			b.WriteString(snap.name + "\tdle:delete_at\t" + snap.deleteAt + "\n")
		}
	}

	return b.String(), nil
}

func (r *compatZFSRunner) handleGetSingle(cmd string) (string, error) {
	after := strings.TrimPrefix(cmd, "zfs get -H -o value ")
	prop, target, _ := strings.Cut(after, " ")
	target = strings.TrimSpace(target)

	if snap, ok := r.snapshots[target]; ok {
		return r.getSnapProp(snap, prop) + "\n", nil
	}

	if ds, ok := r.datasets[target]; ok {
		if v, exists := ds[prop]; exists && v != "" {
			return v + "\n", nil
		}
	}

	return "-\n", nil
}

func (r *compatZFSRunner) handleListAllBranches() string {
	var b strings.Builder

	for _, name := range r.snapOrder {
		snap, ok := r.snapshots[name]
		if !ok || snap.branch == "" || snap.branch == "-" {
			continue
		}

		b.WriteString(snap.branch + "\t" + snap.name + "\n")
	}

	return b.String()
}

func (r *compatZFSRunner) formatRepoLine(snap *fakeZFSSnap) string {
	return strings.Join([]string{
		snap.name,
		r.getSnapProp(snap, "dle:parent"),
		r.getSnapProp(snap, "dle:child"),
		r.getSnapProp(snap, "dle:branch"),
		r.getSnapProp(snap, "dle:root"),
		r.getSnapProp(snap, "dblab:datastateat"),
		r.getSnapProp(snap, "dle:message"),
		r.getSnapProp(snap, "clones"),
		r.getSnapProp(snap, "dle:protected_till"),
		r.getSnapProp(snap, "dle:delete_at"),
	}, "\t")
}

func (r *compatZFSRunner) handleGetRepoOrSnapshotProps(cmd string) (string, error) {
	fields := strings.Fields(cmd)
	last := fields[len(fields)-1]

	// GetSnapshotProperties targets a single snapshot (contains "@").
	if strings.Contains(last, "@") {
		snap, ok := r.snapshots[last]
		if !ok {
			return "", fmt.Errorf("cannot open '%s': dataset does not exist", last)
		}

		return r.formatRepoLine(snap) + "\n", nil
	}

	var b strings.Builder

	for _, name := range r.snapOrder {
		snap, ok := r.snapshots[name]
		if !ok {
			continue
		}

		b.WriteString(r.formatRepoLine(snap) + "\n")
	}

	return b.String(), nil
}

func (r *compatZFSRunner) handleListFilesystems() string {
	now := time.Now().UTC().Unix()
	header := "NAME\tUSED\tMOUNTPOINT\tCOMPRESSRATIO\tAVAILABLE\tTYPE\tORIGIN\tCREATION\tREFER\tLREFER\tLUSED\tUSEDSNAP\tUSEDCHILD\tDSA\tBRANCH\tMSG"
	line := fmt.Sprintf(
		"%s\t104857600\t%s\t1.50x\t10737418240\tfilesystem\t-\t%d\t104857600\t157286400\t157286400\t10485760\t20971520\t20261125010000\t-\t-",
		r.poolName, filepath.Join(r.mountDir, r.poolName), now,
	)

	return header + "\n" + line
}

func (r *compatZFSRunner) handleListSnapshots() string {
	header := "NAME\tUSED\tMOUNTPOINT\tCOMPRESSRATIO\tAVAILABLE\tTYPE\tORIGIN\tCREATION\tREFER\tLREFER\tLUSED\tUSEDSNAP\tUSEDCHILD\tDSA\tBRANCH\tMSG"
	lines := []string{header}

	for _, name := range r.snapOrder {
		snap, ok := r.snapshots[name]
		if !ok {
			continue
		}

		lines = append(lines, fmt.Sprintf(
			"%s\t1048576\t-\t1.50x\t-\tsnapshot\t-\t%d\t104857600\t157286400\t-\t-\t-\t%s\t%s\t%s",
			snap.name,
			snap.creationUnix,
			r.getSnapProp(snap, "dblab:datastateat"),
			r.getSnapProp(snap, "dle:branch"),
			r.getSnapProp(snap, "dle:message"),
		))
	}

	return strings.Join(lines, "\n")
}

func (r *compatZFSRunner) handleActiveDatasets(cmd string) string {
	fields := strings.Fields(cmd)
	target := fields[len(fields)-1]

	var out []string

	for ds := range r.datasets {
		if ds != target && strings.HasPrefix(ds, target+"/") {
			out = append(out, ds)
		}
	}

	return strings.Join(out, "\n")
}

func (r *compatZFSRunner) handleClone(cmd string) string {
	fields := strings.Fields(cmd)
	if len(fields) > 0 {
		targetDS := fields[len(fields)-1]
		if _, ok := r.datasets[targetDS]; !ok {
			r.datasets[targetDS] = map[string]string{}
		}
	}

	return ""
}

func (r *compatZFSRunner) handleSnapshot(cmd string) {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return
	}

	snapName := fields[len(fields)-1]
	r.snapshots[snapName] = &fakeZFSSnap{
		name:         snapName,
		parent:       "-",
		child:        "-",
		branch:       "-",
		root:         "-",
		dsa:          time.Now().UTC().Format("20060102150405"),
		message:      "-",
		clones:       "-",
		creationUnix: time.Now().UTC().Unix(),
	}
	r.snapOrder = append([]string{snapName}, r.snapOrder...)
}

func (r *compatZFSRunner) handleDestroy(cmd string) {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return
	}

	target := fields[len(fields)-1]
	if strings.Contains(target, "@") {
		delete(r.snapshots, target)
		r.snapOrder = slices.DeleteFunc(r.snapOrder, func(s string) bool { return s == target })

		return
	}

	// Recursive dataset destroy removes the dataset, its children, and their snapshots.
	for ds := range r.datasets {
		if ds == target || strings.HasPrefix(ds, target+"/") {
			delete(r.datasets, ds)
		}
	}

	for name := range r.snapshots {
		ds, _, _ := strings.Cut(name, "@")
		if ds == target || strings.HasPrefix(ds, target+"/") {
			delete(r.snapshots, name)
		}
	}

	r.snapOrder = slices.DeleteFunc(r.snapOrder, func(s string) bool {
		_, exists := r.snapshots[s]
		return !exists
	})
}

type gitlabCompatEnv struct {
	server         *Server
	httpServer     *httptest.Server
	client         *dblabapi.Client
	personalClient *dblabapi.Client
	zfsRunner      *compatZFSRunner
	mountDir       string
}

func newGitLabCompatEnv(t *testing.T) *gitlabCompatEnv {
	t.Helper()

	mountDir := t.TempDir()
	dataDir := filepath.Join(mountDir, compatPoolName, "data")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(mountDir, compatPoolName, "observer"), 0o755))

	// Write a valid DBMarker so pool.Manager discovers the pool as active with a real dataStateAt.
	marker := dbmarker.NewMarker(dataDir)
	require.NoError(t, marker.CreateConfig())
	require.NoError(t, marker.SaveConfig(&dbmarker.Config{DataStateAt: "20261125010000"}))

	// Provide stub lsblk and docker binaries in PATH so tests are deterministic across macOS/Linux
	// and never touch host block devices or a live Docker daemon.
	stubBinDir := t.TempDir()
	lsblkStub := filepath.Join(stubBinDir, "lsblk")
	require.NoError(t, os.WriteFile(lsblkStub, []byte("#!/bin/sh\necho '{\"blockdevices\":[]}'\n"), 0o755))
	dockerStub := filepath.Join(stubBinDir, "docker")
	require.NoError(t, os.WriteFile(dockerStub, []byte("#!/bin/sh\necho 'docker disabled in unit test' >&2\nexit 1\n"), 0o755))
	t.Setenv("PATH", stubBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Fake Platform HTTP server supporting personal token authentication and billing usage checks.
	platformSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/rpc/dblab_token_check":
			var req platformClient.TokenCheckRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}

			switch req.Token {
			case compatPlatformToken:
				_ = json.NewEncoder(w).Encode(platformClient.TokenCheckResponse{
					OrganizationID: 42,
					Personal:       false,
				})
			case compatPersonalToken:
				_ = json.NewEncoder(w).Encode(platformClient.TokenCheckResponse{
					OrganizationID: 42,
					Personal:       true,
					Email:          "alice@gitlab.example",
				})
			default:
				_ = json.NewEncoder(w).Encode(platformClient.TokenCheckResponse{
					APIResponse: platformClient.APIResponse{Code: "UNAUTHORIZED", Message: "invalid token"},
				})
			}

		case "/rpc/telemetry_usage":
			_ = json.NewEncoder(w).Encode(platformClient.EditionResponse{
				BillingResponse: platformClient.BillingResponse{
					Result:        "OK",
					BillingActive: true,
				},
			})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(platformSrv.Close)

	platformSvc, err := platform.New(context.Background(), platform.Config{
		URL:                 platformSrv.URL,
		OrgKey:              "gitlab-org-key",
		AccessToken:         compatPlatformToken,
		EnablePersonalToken: true,
		EnableTelemetry:     false,
	}, "gitlab-compat-instance")
	require.NoError(t, err)

	zfsRunner := newCompatZFSRunner(compatPoolName, mountDir)

	pm := pool.NewPoolManager(&pool.Config{
		MountDir:          mountDir,
		DataSubDir:        "data",
		CloneSubDir:       "clones",
		SocketSubDir:      "sockets",
		ObserverSubDir:    "observer",
		PreSnapshotSuffix: "_pre",
	}, zfsRunner, pool.WithFSInfo(func(string) (string, error) {
		return zfs.PoolMode, nil
	}))
	require.NoError(t, pm.ReloadPools())

	prov, err := provision.New(
		context.Background(),
		&provision.Config{
			PortPool:    provision.PortPool{From: 6100, To: 6120},
			DockerImage: "postgresai/extended-postgres:16",
		},
		&resources.DB{Username: "postgres", DBName: "gitlabhq_production"},
		nil,
		pm,
		"gitlab-compat-instance",
		"dblab-net",
		"127.0.0.1",
	)
	require.NoError(t, err)

	globalCfg := &global.Config{
		Engine:   "postgres",
		Database: global.Database{Username: "postgres", DBName: "gitlabhq_production"},
	}

	tmAgent := telemetry.New(platformSvc, "gitlab-compat-instance")
	webhookCh := make(chan webhooks.EventTyper, 64)
	observingCh := make(chan string, 16)

	cloningSvc := cloning.NewBase(&cloning.Config{
		AccessHost:     "localhost",
		MaxIdleMinutes: 120,
	}, globalCfg, prov, tmAgent, observingCh, webhookCh)
	require.NoError(t, cloningSvc.ReloadSnapshots())

	retrievalSvc := &retrieval.Retrieval{}
	retrievalSvc.State.SetMode(models.Logical)
	retrievalSvc.State.SetStatus(models.Finished)

	observerSvc := observer.NewObserver(nil, &observer.Config{}, pm)
	tokenKeeper, err := ws.NewTokenKeeper()
	require.NoError(t, err)

	metricsRegistry := prometheus.NewRegistry()
	m := metrics.NewMetrics()
	require.NoError(t, m.Register(metricsRegistry))

	syncMonitor := physical.NewSyncLagMonitor(physical.SyncLagAlertConfig{})
	require.NoError(t, syncMonitor.Metrics().Register(metricsRegistry))

	engProps := &global.EngineProps{
		InstanceID:    "gitlab-compat-instance",
		BillingActive: true,
	}

	startedAt := time.Now().Truncate(time.Second)
	collector, err := metrics.NewCollector(m, cloningSvc, retrievalSvc, pm, engProps, nil, startedAt)
	require.NoError(t, err)

	srv := &Server{
		Config: &srvCfg.Config{
			VerificationToken: compatSharedToken,
			Host:              "127.0.0.1",
			Port:              0,
		},
		globalCfg:            *globalCfg,
		engProps:             engProps,
		Cloning:              cloningSvc,
		provisioner:          prov,
		Retrieval:            retrievalSvc,
		Platform:             platformSvc,
		Observer:             observerSvc,
		wsService:            WSService{tokenKeeper: tokenKeeper},
		pm:                   pm,
		tm:                   tmAgent,
		startedAt:            models.NewLocalTime(startedAt),
		webhookCh:            webhookCh,
		metricsRegistry:      metricsRegistry,
		metricsCollector:     collector,
		syncMonitor:          syncMonitor,
		governancePolicyPath: filepath.Join(t.TempDir(), "governance_policy.json"),
	}

	httpSrv := httptest.NewServer(srv.newRouter())
	t.Cleanup(httpSrv.Close)

	client, err := dblabapi.NewClient(dblabapi.Options{
		Host:              httpSrv.URL,
		VerificationToken: compatSharedToken,
		RequestTimeout:    10 * time.Second,
	})
	require.NoError(t, err)

	personalClient, err := dblabapi.NewClient(dblabapi.Options{
		Host:              httpSrv.URL,
		VerificationToken: compatPersonalToken,
		RequestTimeout:    10 * time.Second,
	})
	require.NoError(t, err)

	return &gitlabCompatEnv{
		server:         srv,
		httpServer:     httpSrv,
		client:         client,
		personalClient: personalClient,
		zfsRunner:      zfsRunner,
		mountDir:       mountDir,
	}
}

func (e *gitlabCompatEnv) rawRequest(t *testing.T, method, path, token string, body any) (int, http.Header, []byte) {
	t.Helper()

	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)

		reader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(context.Background(), method, e.httpServer.URL+path, reader)
	require.NoError(t, err)

	if token != "" {
		req.Header.Set(mw.VerificationTokenHeader, token)
	}

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return resp.StatusCode, resp.Header, data
}

func assertNoV5Envelope(t *testing.T, raw []byte, contextMsg string) {
	t.Helper()

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		// Arrays (e.g. /snapshots, /clones, /branches) are inherently unwrapped 4.2 shapes.
		return
	}

	_, hasOK := obj["ok"]
	_, hasRequestID := obj["requestId"]
	_, hasExitCode := obj["exitCode"]
	_, hasData := obj["data"]

	assert.False(t, hasOK && hasRequestID && hasExitCode && hasData,
		"%s must return exact 4.2 JSON without v5 {ok,requestId,exitCode,data} envelope; got: %s",
		contextMsg, string(raw))
}

func TestGitLab42Compat_UnauthenticatedRoutesAndV5EnvelopeIsolation(t *testing.T) {
	env := newGitLabCompatEnv(t)

	t.Run("GET /healthz and POST /healthz succeed unauthenticated with exact 4.2 JSON", func(t *testing.T) {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			code, _, body := env.rawRequest(t, method, "/healthz", "", nil)
			require.Equal(t, http.StatusOK, code, method)
			assertNoV5Envelope(t, body, method+" /healthz")

			var eng models.Engine
			require.NoError(t, json.Unmarshal(body, &eng))
			assert.NotEmpty(t, eng.Version)
			assert.Equal(t, global.StandardEdition, eng.Edition)
			assert.Equal(t, "gitlab-compat-instance", eng.InstanceID)
		}

		// dblabapi.Client.Health round-trip
		health, err := env.client.Health(context.Background())
		require.NoError(t, err)
		assert.NotEmpty(t, health.Version)
		assert.Equal(t, "gitlab-compat-instance", health.InstanceID)
	})

	t.Run("GET /metrics succeeds unauthenticated in Prometheus format", func(t *testing.T) {
		code, _, body := env.rawRequest(t, http.MethodGet, "/metrics", "", nil)
		require.Equal(t, http.StatusOK, code)
		assert.Contains(t, string(body), "dblab_")
	})

	t.Run("legacy root routes return unwrapped 4.2 JSON while /api/v5/* wraps in v5 envelope", func(t *testing.T) {
		paths := []string{"/healthz", "/status", "/snapshots", "/clones", "/branches", "/instance/retrieval"}
		for _, p := range paths {
			rootCode, _, rootBody := env.rawRequest(t, http.MethodGet, p, compatSharedToken, nil)
			require.Equal(t, http.StatusOK, rootCode, "root %s", p)
			assertNoV5Envelope(t, rootBody, "GET "+p)

			v5Code, v5Headers, v5Body := env.rawRequest(t, http.MethodGet, "/api/v5"+p, compatSharedToken, nil)
			require.Equal(t, http.StatusOK, v5Code, "v5 %s", p)

			var reply v5Reply
			require.NoError(t, json.Unmarshal(v5Body, &reply), string(v5Body))
			assert.True(t, reply.OK, "v5 %s", p)
			assert.NotEmpty(t, reply.RequestID)
			assert.Equal(t, reply.RequestID, v5Headers.Get(v5.RequestIDHeader))
			assert.Equal(t, int(v5.ExitOK), reply.ExitCode)
			assert.NotEmpty(t, reply.Data)
		}
	})
}

func TestGitLab42Compat_AuthAndAdminMWBoundary(t *testing.T) {
	env := newGitLabCompatEnv(t)

	t.Run("missing or invalid token rejected with 401 and 4.2 models.Error shape", func(t *testing.T) {
		for _, token := range []string{"", "wrong-token"} {
			code, _, body := env.rawRequest(t, http.MethodGet, "/status", token, nil)
			require.Equal(t, http.StatusUnauthorized, code)
			assertNoV5Envelope(t, body, "401 /status")

			var apiErr models.Error
			require.NoError(t, json.Unmarshal(body, &apiErr))
			assert.Equal(t, models.ErrCodeUnauthorized, apiErr.Code)
		}
	})

	t.Run("personal token works on standard 4.2 routes", func(t *testing.T) {
		status, err := env.personalClient.Status(context.Background())
		require.NoError(t, err)
		assert.Equal(t, models.StatusOK, status.Status.Code)

		snaps, err := env.personalClient.ListSnapshots(context.Background())
		require.NoError(t, err)
		assert.NotEmpty(t, snaps)

		branches, err := env.personalClient.ListBranches(context.Background())
		require.NoError(t, err)
		assert.Contains(t, branches, "main")
	})

	t.Run("AdminMW strictly rejects personal tokens on all /admin/* routes (#f6e3b6e3)", func(t *testing.T) {
		adminEndpoints := []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/admin/ws-auth"},
			{http.MethodGet, "/admin/config"},
			{http.MethodGet, "/admin/config.yaml"},
			{http.MethodPost, "/admin/config"},
			{http.MethodPost, "/admin/test-db-source"},
			{http.MethodGet, "/admin/billing-status"},
			{http.MethodPost, "/admin/activate"},
		}

		for _, ep := range adminEndpoints {
			code, _, body := env.rawRequest(t, ep.method, ep.path, compatPersonalToken, nil)
			assert.Equal(t, http.StatusUnauthorized, code,
				"personal token must be rejected on %s %s, got body: %s", ep.method, ep.path, string(body))

			var apiErr models.Error
			require.NoError(t, json.Unmarshal(body, &apiErr))
			assert.Equal(t, models.ErrCodeUnauthorized, apiErr.Code)
		}
	})

	t.Run("AdminMW accepts shared Verification-Token on /admin/* routes", func(t *testing.T) {
		code, _, body := env.rawRequest(t, http.MethodGet, "/admin/ws-auth", compatSharedToken, nil)
		require.Equal(t, http.StatusOK, code, string(body))
		assertNoV5Envelope(t, body, "GET /admin/ws-auth")

		var wsResp map[string]string
		require.NoError(t, json.Unmarshal(body, &wsResp))
		assert.NotEmpty(t, wsResp["token"])

		code, _, body = env.rawRequest(t, http.MethodGet, "/admin/billing-status", compatSharedToken, nil)
		require.Equal(t, http.StatusOK, code, string(body))
		assertNoV5Envelope(t, body, "GET /admin/billing-status")

		var billing platformClient.BillingResponse
		require.NoError(t, json.Unmarshal(body, &billing))
		assert.True(t, billing.BillingActive)

		code, _, body = env.rawRequest(t, http.MethodPost, "/admin/activate", compatSharedToken, nil)
		require.Equal(t, http.StatusOK, code, string(body))
		assertNoV5Envelope(t, body, "POST /admin/activate")

		// POST /admin/test-db-source is authenticated (passes AdminMW) and validates request payload.
		code, _, body = env.rawRequest(t, http.MethodPost, "/admin/test-db-source", compatSharedToken, nil)
		assert.Equal(t, http.StatusBadRequest, code, string(body))
	})
}

func TestGitLab42Compat_StatusRetrievalAndFullRefresh(t *testing.T) {
	env := newGitLabCompatEnv(t)
	ctx := context.Background()

	t.Run("GET /status returns exact 4.2 contract and parses cleanly via dblabapi.Client", func(t *testing.T) {
		code, _, body := env.rawRequest(t, http.MethodGet, "/status", compatSharedToken, nil)
		require.Equal(t, http.StatusOK, code)
		assertNoV5Envelope(t, body, "GET /status")

		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &raw))
		for _, field := range []string{"status", "engine", "pools", "cloning", "provisioner", "retrieving"} {
			assert.Contains(t, raw, field, "GET /status must contain 4.2 field %q", field)
		}

		status, err := env.client.Status(ctx)
		require.NoError(t, err)
		assert.Equal(t, models.StatusOK, status.Status.Code)
		assert.NotEmpty(t, status.Engine.Version)
		assert.Equal(t, models.Logical, status.Retrieving.Mode)
		assert.Equal(t, models.Finished, status.Retrieving.Status)
		require.Len(t, status.Pools, 1)
		assert.Equal(t, compatPoolName, status.Pools[0].Name)
		assert.Empty(t, status.Cloning.Clones)
	})

	t.Run("GET /instance/retrieval returns exact 4.2 Retrieving shape", func(t *testing.T) {
		code, _, body := env.rawRequest(t, http.MethodGet, "/instance/retrieval", compatSharedToken, nil)
		require.Equal(t, http.StatusOK, code)
		assertNoV5Envelope(t, body, "GET /instance/retrieval")

		var retr models.Retrieving
		require.NoError(t, json.Unmarshal(body, &retr))
		assert.Equal(t, models.Logical, retr.Mode)
		assert.Equal(t, models.Finished, retr.Status)
	})

	t.Run("POST /full-refresh validates busy state and responds cleanly via dblabapi.Client", func(t *testing.T) {
		// Hold the refresh slot to verify busy rejection without starting a real retrieval pipeline.
		require.NoError(t, env.server.Retrieval.State.TryStartRefresh())
		defer env.server.Retrieval.State.FinishRefresh()

		_, err := env.client.FullRefresh(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), retrieval.ErrRefreshInProgress.Error())
	})
}

func TestGitLab42Compat_SnapshotsAndBranchesLifecycle(t *testing.T) {
	env := newGitLabCompatEnv(t)
	ctx := context.Background()

	t.Run("snapshots list, get, patch protection, and delete protection guard", func(t *testing.T) {
		snaps, err := env.client.ListSnapshots(ctx)
		require.NoError(t, err)
		require.Len(t, snaps, 2)

		// GET /snapshot/{id} works with both raw and encoded IDs.
		code, _, body := env.rawRequest(t, http.MethodGet, "/snapshot/"+compatSecondSnapID, compatSharedToken, nil)
		require.Equal(t, http.StatusOK, code, string(body))
		assertNoV5Envelope(t, body, "GET /snapshot/{id}")

		var snap models.Snapshot
		require.NoError(t, json.Unmarshal(body, &snap))
		assert.Equal(t, compatSecondSnapID, snap.ID)
		assert.Equal(t, compatPoolName, snap.Pool)

		// PATCH /snapshot/{id} toggles protection via dblabapi.Client.UpdateSnapshot.
		protect := true
		updated, err := env.client.UpdateSnapshot(ctx, compatSecondSnapID, types.SnapshotUpdateRequest{Protected: &protect})
		require.NoError(t, err)
		assert.True(t, updated.Protected)

		// Protected snapshot cannot be deleted.
		err = env.client.DeleteSnapshot(ctx, types.SnapshotDestroyRequest{SnapshotID: compatSecondSnapID})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is protected")

		// Unprotect snapshot.
		protect = false
		updated, err = env.client.UpdateSnapshot(ctx, compatSecondSnapID, types.SnapshotUpdateRequest{Protected: &protect})
		require.NoError(t, err)
		assert.False(t, updated.Protected)
	})

	t.Run("branches list, create, log, get commit, patch protection, and delete", func(t *testing.T) {
		branches, err := env.client.ListBranches(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"main"}, branches)

		views, err := env.client.ListBranchesView(ctx)
		require.NoError(t, err)
		require.Len(t, views, 1)
		assert.Equal(t, "main", views[0].Name)
		assert.Equal(t, compatSecondSnapID, views[0].SnapshotID)

		// POST /branch via dblabapi.Client.CreateBranch.
		created, err := env.client.CreateBranch(ctx, types.BranchCreateRequest{
			BranchName: "001-gitlab-feature",
			BaseBranch: "main",
		})
		require.NoError(t, err)
		assert.Equal(t, "001-gitlab-feature", created.Name)

		branches, err = env.client.ListBranches(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"001-gitlab-feature", "main"}, branches)

		// GET /branch/{branchName}/log via dblabapi.Client.BranchLog.
		logEntries, err := env.client.BranchLog(ctx, types.LogRequest{BranchName: "001-gitlab-feature"})
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(logEntries), 2)

		// GET /branch/snapshot/{id} returns commit details without v5 envelope.
		code, _, body := env.rawRequest(t, http.MethodGet, "/branch/snapshot/"+logEntries[0].ID, compatSharedToken, nil)
		require.Equal(t, http.StatusOK, code, string(body))
		assertNoV5Envelope(t, body, "GET /branch/snapshot/{id}")

		var commit models.SnapshotDetails
		require.NoError(t, json.Unmarshal(body, &commit))
		assert.Equal(t, logEntries[0].ID, commit.ID)

		// PATCH /branch/{branchName} protects the branch, blocking DELETE.
		protect := true
		patched, err := env.client.UpdateBranch(ctx, "001-gitlab-feature", types.BranchUpdateRequest{Protected: &protect})
		require.NoError(t, err)
		assert.True(t, patched.Protected)

		err = env.client.DeleteBranch(ctx, types.BranchDeleteRequest{BranchName: "001-gitlab-feature"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is protected")

		// Unprotect and delete the branch.
		protect = false
		patched, err = env.client.UpdateBranch(ctx, "001-gitlab-feature", types.BranchUpdateRequest{Protected: &protect})
		require.NoError(t, err)
		assert.False(t, patched.Protected)

		require.NoError(t, env.client.DeleteBranch(ctx, types.BranchDeleteRequest{BranchName: "001-gitlab-feature"}))

		branches, err = env.client.ListBranches(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"main"}, branches)
	})
}

func TestGitLab42Compat_ClonesAndObservationLifecycle(t *testing.T) {
	env := newGitLabCompatEnv(t)
	ctx := context.Background()

	t.Run("clone create, list, get, patch protection, reset/upgrade wiring, and destroy", func(t *testing.T) {
		// Initially empty clone list on both GET /clones and dblabapi.Client.ListClones.
		clones, err := env.client.ListClones(ctx)
		require.NoError(t, err)
		assert.Empty(t, clones)

		code, _, body := env.rawRequest(t, http.MethodGet, "/clones", compatSharedToken, nil)
		require.Equal(t, http.StatusOK, code)
		assertNoV5Envelope(t, body, "GET /clones")

		// POST /clone via dblabapi.Client.CreateCloneAsync (governance default empty policy allows).
		cloneReq := types.CloneCreateRequest{
			ID:        "gitlab-clone-1",
			Protected: false,
			Branch:    "main",
			DB: &types.DatabaseRequest{
				Username:   "gitlab_user",
				Password:   "StrongCompatPassword!2026",
				Restricted: true,
				DBName:     "gitlabhq-production",
			},
		}

		created, err := env.client.CreateCloneAsync(ctx, cloneReq)
		require.NoError(t, err)
		assert.Equal(t, "gitlab-clone-1", created.ID)
		assert.Equal(t, "main", created.Branch)
		assert.Equal(t, "gitlab_user", created.DB.Username)
		assert.Equal(t, "gitlabhq-production", created.DB.DBName)

		// Wait for the background provisioning goroutine (no Docker daemon in unit tests) to settle,
		// then mark the clone OK to exercise steady-state 4.2 endpoints deterministically.
		require.Eventually(t, func() bool {
			c, getErr := env.server.Cloning.GetClone("gitlab-clone-1")
			return getErr == nil && c.Status.Code != models.StatusCreating
		}, 5*time.Second, 10*time.Millisecond)

		require.NoError(t, env.server.Cloning.UpdateCloneStatus("gitlab-clone-1", models.Status{
			Code:    models.StatusOK,
			Message: models.CloneMessageOK,
		}))

		// GET /clone/{id} via raw HTTP (no v5 envelope) and dblabapi.Client.GetClone.
		code, _, body = env.rawRequest(t, http.MethodGet, "/clone/gitlab-clone-1", compatSharedToken, nil)
		require.Equal(t, http.StatusOK, code)
		assertNoV5Envelope(t, body, "GET /clone/{id}")

		fetched, err := env.client.GetClone(ctx, "gitlab-clone-1")
		require.NoError(t, err)
		assert.Equal(t, "gitlab-clone-1", fetched.ID)
		assert.Equal(t, models.StatusOK, fetched.Status.Code)

		// GET /clones returns our clone.
		clones, err = env.client.ListClones(ctx)
		require.NoError(t, err)
		require.Len(t, clones, 1)
		assert.Equal(t, "gitlab-clone-1", clones[0].ID)

		// PATCH /clone/{id} enables protection; DELETE must refuse protected clone.
		updated, err := env.client.UpdateClone(ctx, "gitlab-clone-1", types.CloneUpdateRequest{Protected: true})
		require.NoError(t, err)
		assert.True(t, updated.Protected)

		err = env.client.DestroyCloneAsync(ctx, "gitlab-clone-1")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "clone is protected")

		// POST /clone/{id}/reset validates mutually exclusive latest + snapshotID.
		err = env.client.ResetCloneAsync(ctx, "gitlab-clone-1", types.ResetCloneRequest{
			Latest:     true,
			SnapshotID: compatSecondSnapID,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must not be specified together")

		// POST /clone/{id}/upgrade is wired and reports bad request when pgUpgradeImage is unset.
		_, err = env.client.UpgradeCloneAsync(ctx, "gitlab-clone-1", types.CloneUpgradeRequest{})
		require.Error(t, err)

		// Unprotect and destroy clone cleanly.
		updated, err = env.client.UpdateClone(ctx, "gitlab-clone-1", types.CloneUpdateRequest{Protected: false})
		require.NoError(t, err)
		assert.False(t, updated.Protected)

		require.NoError(t, env.client.DestroyCloneAsync(ctx, "gitlab-clone-1"))

		// Verify deleted clone returns 404 NOT_FOUND.
		code, _, body = env.rawRequest(t, http.MethodGet, "/clone/gitlab-clone-1", compatSharedToken, nil)
		require.Equal(t, http.StatusNotFound, code)

		var apiErr models.Error
		require.NoError(t, json.Unmarshal(body, &apiErr))
		assert.Equal(t, models.ErrCodeNotFound, apiErr.Code)
	})

	t.Run("observation start/stop wiring plus summary and artifact download via dblabapi.Client", func(t *testing.T) {
		// POST /observation/start and /observation/stop validate null/missing payloads (not 404/500).
		code, _, body := env.rawRequest(t, http.MethodPost, "/observation/start", compatSharedToken, nil)
		assert.Equal(t, http.StatusBadRequest, code, string(body))

		code, _, body = env.rawRequest(t, http.MethodPost, "/observation/stop", compatSharedToken, map[string]string{"clone_id": "missing"})
		assert.Equal(t, http.StatusNotFound, code, string(body))

		// Register an ObservingClone with real summary & artifact files on disk and round-trip both
		// GET /observation/summary/{clone_id}/{session_id} and GET /observation/download.
		const (
			obsCloneID   = "gitlab-obs-clone"
			obsSessionID = uint64(4242)
		)

		obsClone := observer.NewObservingClone(types.Config{}, nil)
		env.server.Observer.AddObservingClone(obsCloneID, "main", 0, 6105, obsClone)
		obsClone.AddArtifact(obsSessionID)

		artifactPath := obsClone.BuildArtifactPath(obsSessionID, "pg_stat_statements")
		require.NoError(t, os.MkdirAll(filepath.Dir(artifactPath), 0o755))

		artifactContent := `[{"query":"select 1","calls":1}]`
		require.NoError(t, os.WriteFile(artifactPath, []byte(artifactContent), 0o600))

		// summary.json lives in the session directory (parent of artifacts/).
		summaryPath := filepath.Join(filepath.Dir(filepath.Dir(artifactPath)), "summary.json")
		summaryObj := observer.SummaryArtifact{
			SessionID:     obsSessionID,
			CloneID:       obsCloneID,
			ArtifactTypes: []string{"pg_stat_statements"},
		}
		summaryBytes, err := json.Marshal(summaryObj)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(summaryPath, summaryBytes, 0o600))

		// Round-trip GET /observation/summary/{clone_id}/{session_id}.
		summary, err := env.client.SummaryObservation(ctx, obsCloneID, strconv.FormatUint(obsSessionID, 10))
		require.NoError(t, err)
		assert.Equal(t, obsSessionID, summary.SessionID)
		assert.Equal(t, obsCloneID, summary.CloneID)
		assert.Equal(t, []string{"pg_stat_statements"}, summary.ArtifactTypes)

		// Round-trip GET /observation/download.
		stream, err := env.client.DownloadArtifact(ctx, obsCloneID, strconv.FormatUint(obsSessionID, 10), "pg_stat_statements")
		require.NoError(t, err)
		defer func() { _ = stream.Close() }()

		downloaded, err := io.ReadAll(stream)
		require.NoError(t, err)
		assert.JSONEq(t, artifactContent, string(downloaded))

		// Invalid artifact type returns 400 BAD_REQUEST.
		code, _, _ = env.rawRequest(t, http.MethodGet, "/observation/download?clone_id=gitlab-obs-clone&session_id=4242&artifact_type=bad_type", compatSharedToken, nil)
		assert.Equal(t, http.StatusBadRequest, code)
	})
}

func TestGitLab42Compat_ResetTargetSnapshot(t *testing.T) {
	env := newGitLabCompatEnv(t)

	// the clone's branch has its head on the older snapshot, so a lookup by branch head and the
	// instance's latest snapshot give different answers.
	env.zfsRunner.snapshots[compatInitialSnapID].branch = "feature"

	latest, err := env.server.Cloning.GetLatestSnapshot()
	require.NoError(t, err)
	require.Equal(t, compatSecondSnapID, latest.ID)

	branches, err := env.server.pm.First().ListBranches()
	require.NoError(t, err)
	require.Equal(t, compatInitialSnapID, branches["feature"])

	clone := &models.Clone{Branch: "feature", Snapshot: &models.Snapshot{ID: compatInitialSnapID}}

	testCases := []struct {
		name     string
		options  types.ResetCloneRequest
		expected string
	}{
		{name: "explicit snapshot wins", options: types.ResetCloneRequest{SnapshotID: compatInitialSnapID}, expected: compatInitialSnapID},
		{name: "no option keeps the clone snapshot", options: types.ResetCloneRequest{}, expected: compatInitialSnapID},
		{name: "latest is the instance latest snapshot", options: types.ResetCloneRequest{Latest: true}, expected: latest.ID},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, env.server.resolveResetTargetSnapshot(clone, tc.options))
		})
	}

	t.Run("no cloning service resolves nothing for latest", func(t *testing.T) {
		assert.Empty(t, (&Server{}).resolveResetTargetSnapshot(clone, types.ResetCloneRequest{Latest: true}))
	})
}

func TestGitLab42Compat_PolicyDenialDecodesAsError(t *testing.T) {
	env := newGitLabCompatEnv(t)

	_, err := env.server.getGovernance().policy.Set(models.QuotaPolicy{RequireMaskedForAgents: true})
	require.NoError(t, err)

	_, err = env.personalClient.CreateCloneAsync(context.Background(), types.CloneCreateRequest{
		ID:     "denied-clone",
		Branch: "main",
		DB:     &types.DatabaseRequest{Username: "gitlab_user", Password: "StrongCompatPassword!2026", DBName: "postgres"},
	})

	var apiErr models.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, models.ErrCodeForbidden, apiErr.Code)
	assert.NotEmpty(t, apiErr.Message)
}
