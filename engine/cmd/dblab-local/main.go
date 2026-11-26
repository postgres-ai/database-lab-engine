/*
2026 © Postgres.ai
*/

// Package main implements the dblab-local CLI for zero-Cloud local DBLab bootstrap,
// ZFS sleep/wake watchdog checks, and multi-agent clone TTL sweeping.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/internal/local"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultPGVersion      = 18
	defaultServerPort     = 2345
	defaultUIPort         = 2346
	defaultMaxIdleMinutes = 60
	defaultPoolName       = "dblab_pool"
	defaultDatasetName    = "dataset_1"
	defaultMountDir       = "/var/lib/dblab"
	defaultDiskFile       = "/var/lib/dblab/zfs-disk.img"
	defaultColimaProfile  = "dblab"
	defaultPoolSize       = "64G"
	defaultWatchInterval  = 15 * time.Second
	defaultSleepJump      = 30 * time.Second
	defaultAPITimeout     = 30 * time.Second
	defaultSweepIdleTTL   = 30 * time.Minute
	defaultMaxParallel    = 16
	defaultClonePrefix    = "agent"
	defaultAPIURL         = "http://127.0.0.1:2345"
	secretDirPerms        = 0o700
	secretFilePerms       = 0o600
	exitCodeOK            = 0
	exitCodeErr           = 1
)

func main() {
	os.Exit(mainExit())
}

func mainExit() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return run(ctx, os.Args[1:], os.Stdout, os.Stderr, nil)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, runner local.CommandRunner) int {
	if len(args) == 0 {
		printUsage(stderr)

		return exitCodeErr
	}

	subcmd := args[0]
	rest := args[1:]

	var err error

	switch subcmd {
	case "gen-config":
		err = runGenConfig(rest, stdout, stderr)
	case "watchdog-check":
		err = runWatchdogCheck(ctx, rest, stdout, stderr, runner)
	case "ttl-sweep":
		err = runTTLSweep(ctx, rest, stdout, stderr)
	case "help", "-h", "--help":
		printUsage(stdout)

		return exitCodeOK
	default:
		_, _ = fmt.Fprintf(stderr, "unknown subcommand %q\n", subcmd)
		printUsage(stderr)

		return exitCodeErr
	}

	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)

		return exitCodeErr
	}

	return exitCodeOK
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, `Usage: dblab-local <subcommand> [flags]

Subcommands:
  gen-config      Generate a schema-valid zero-Cloud server.yml (strips DSN passwords)
  watchdog-check  Check or recover ZFS pool, dataset mounts, and rshared propagation
  ttl-sweep       Sweep idle agent-managed clones via the local DBLab API`)
}

func runGenConfig(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("gen-config", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fromSpec := fs.String("from", "empty", "Data source: empty | pg_dump:<path> | dsn:<connstr>")
	pgVersion := fs.Int("pg-version", defaultPGVersion, "PostgreSQL major version (17, 18, 19)")
	supabase := fs.Bool("supabase", false, "Use Supabase Postgres image and supabase_admin user")
	maxIdle := fs.Uint("max-idle-minutes", defaultMaxIdleMinutes, "Auto-delete idle clones after N minutes")
	poolSize := fs.String("pool-size", defaultPoolSize, "Sparse ZFS pool max size")
	poolName := fs.String("pool-name", defaultPoolName, "ZFS pool name")
	datasetName := fs.String("dataset-name", defaultDatasetName, "ZFS dataset name")
	mountDir := fs.String("mount-dir", defaultMountDir, "Base mount directory")
	serverPort := fs.Uint("port", defaultServerPort, "DBLab API port")
	uiPort := fs.Int("ui-port", defaultUIPort, "Embedded UI port")
	token := fs.String(
		"token",
		os.Getenv("DBLAB_VERIFICATION_TOKEN"),
		"API verification token (defaults to DBLAB_VERIFICATION_TOKEN; auto-generated if omitted)",
	)
	platformStr := fs.String("platform", "", "Target platform override: macos-colima | ubuntu")
	archStr := fs.String("arch", "", "Target arch override: arm64 | amd64")
	dbImage := fs.String("db-image", "", "Database container image override")
	uiImage := fs.String("ui-image", "", "Embedded UI image override")
	disableUI := fs.Bool("disable-ui", false, "Disable embedded UI")
	outputPath := fs.String("output", "", "Write server.yml to this path with 0600 permissions (stdout if omitted)")
	pgPassFile := fs.String("pgpassword-file", "", "Optional 0600 file to write extracted DSN PGPASSWORD (never printed)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	plan, err := local.BuildBootstrapPlan(local.BootstrapOptions{
		Platform:          local.Platform(*platformStr),
		Arch:              local.Arch(*archStr),
		From:              *fromSpec,
		PGVersion:         *pgVersion,
		Supabase:          *supabase,
		MaxIdleMinutes:    *maxIdle,
		PoolSize:          *poolSize,
		PoolName:          *poolName,
		DatasetName:       *datasetName,
		MountDir:          *mountDir,
		VerificationToken: *token,
		ServerPort:        *serverPort,
		UIPort:            *uiPort,
		DisableUI:         *disableUI,
		DBImageOverride:   *dbImage,
		UIImageOverride:   *uiImage,
	})
	if err != nil {
		return err
	}

	for _, warning := range plan.Warnings {
		_, _ = fmt.Fprintf(stderr, "warning: %s\n", warning)
	}

	if *pgPassFile != "" {
		if pwd := plan.EnvVars["PGPASSWORD"]; pwd != "" {
			if err := writeSecretFile(*pgPassFile, []byte(pwd)); err != nil {
				return err
			}
		}
	}

	if *outputPath != "" {
		return local.WriteConfig(*outputPath, plan)
	}

	_, err = stdout.Write(plan.ConfigYAML)

	return err
}

func writeSecretFile(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), secretDirPerms); err != nil {
		return fmt.Errorf("failed to create secret directory: %w", err)
	}

	if err := os.WriteFile(path, content, secretFilePerms); err != nil {
		return fmt.Errorf("failed to write secret file %s: %w", path, err)
	}

	if err := os.Chmod(path, secretFilePerms); err != nil {
		return fmt.Errorf("failed to tighten permissions on %s: %w", path, err)
	}

	return nil
}

func runWatchdogCheck(
	ctx context.Context,
	args []string,
	stdout, stderr io.Writer,
	runner local.CommandRunner,
) error {
	fs := flag.NewFlagSet("watchdog-check", flag.ContinueOnError)
	fs.SetOutput(stderr)

	poolName := fs.String("pool-name", defaultPoolName, "ZFS pool name")
	mountDir := fs.String("mount-dir", defaultMountDir, "Base mount directory")
	diskFile := fs.String("disk-file", defaultDiskFile, "Sparse backing image path")
	datasetsRaw := fs.String("datasets", defaultDatasetName, "Comma-separated expected ZFS datasets")
	useColima := fs.Bool("colima", false, "Run ZFS commands inside Colima VM")
	colimaProfile := fs.String("colima-profile", defaultColimaProfile, "Colima profile name")
	useSudo := fs.Bool("sudo", false, "Run ZFS commands with sudo")
	recoverFlag := fs.Bool("recover", false, "Attempt automatic recovery if unhealthy")
	watchFlag := fs.Bool("watch", false, "Run continuous sleep/wake watchdog loop until interrupted")
	interval := fs.Duration("interval", defaultWatchInterval, "Watchdog polling interval")
	sleepJump := fs.Duration("sleep-jump", defaultSleepJump, "Clock jump threshold for sleep/wake detection")
	jsonOut := fs.Bool("json", false, "Output status as JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}

	var datasets []string

	for _, item := range strings.Split(*datasetsRaw, ",") {
		trimmed := strings.TrimSpace(item)
		if trimmed != "" {
			datasets = append(datasets, trimmed)
		}
	}

	wd := local.NewWatchdog(local.WatchdogConfig{
		PoolName:           *poolName,
		MountDir:           *mountDir,
		DiskFile:           *diskFile,
		ExpectedDatasets:   datasets,
		UseColima:          *useColima,
		ColimaProfile:      *colimaProfile,
		UseSudo:            *useSudo,
		CheckInterval:      *interval,
		SleepJumpThreshold: *sleepJump,
	}, runner, nil)

	if *watchFlag {
		err := wd.Run(ctx)
		if errors.Is(err, context.Canceled) {
			return nil
		}

		return err
	}

	var status local.HealthStatus

	var checkErr error

	if *recoverFlag {
		status, checkErr = wd.CheckAndRecover(ctx)
	} else {
		status = wd.Check(ctx)
	}

	if err := writeWatchdogStatus(stdout, status, *jsonOut); err != nil {
		return err
	}

	if checkErr != nil {
		return checkErr
	}

	if !status.Healthy {
		return fmt.Errorf("watchdog check failed: %s", strings.Join(status.Errors, "; "))
	}

	return nil
}

func writeWatchdogStatus(w io.Writer, status local.HealthStatus, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")

		return enc.Encode(status)
	}

	_, err := fmt.Fprintf(
		w,
		"healthy=%t pool_online=%t mounts_valid=%t rshared_valid=%t recovered=%t\n",
		status.Healthy, status.PoolOnline, status.MountsValid, status.RSharedValid, status.Recovered,
	)

	return err
}

func runTTLSweep(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("ttl-sweep", flag.ContinueOnError)
	fs.SetOutput(stderr)

	apiURL := fs.String("api-url", defaultAPIURL, "DBLab API base URL")
	token := fs.String("token", os.Getenv("DBLAB_VERIFICATION_TOKEN"), "DBLab verification token")
	idleTTL := fs.Duration("idle-ttl", defaultSweepIdleTTL, "Idle TTL threshold before destroying a clone")
	maxParallel := fs.Int("max-parallel", defaultMaxParallel, "Max parallel agent clones policy")
	prefix := fs.String("prefix", defaultClonePrefix, "Clone ID prefix to sweep")
	allClones := fs.Bool("all-clones", false, "Sweep all non-protected idle clones regardless of prefix")
	forceAge := fs.Bool("force-age", false, "Allow destroying clones without deleteAt based solely on creation age when activity is unknown")
	timeout := fs.Duration("timeout", defaultAPITimeout, "HTTP request timeout")
	jsonOut := fs.Bool("json", false, "Output sweep report as JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}

	reqCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	backend := &dblabHTTPBackend{
		baseURL: strings.TrimRight(*apiURL, "/"),
		token:   *token,
		client:  &http.Client{Timeout: *timeout},
		active:  make(map[string]bool),
	}

	clones, err := backend.fetchClones(reqCtx)
	if err != nil {
		return err
	}

	maxIdleTTL := *idleTTL

	for _, c := range clones {
		if c == nil || c.Metadata.MaxIdleMinutes == 0 {
			continue
		}

		if cloneMaxIdle := time.Duration(c.Metadata.MaxIdleMinutes) * time.Minute; cloneMaxIdle > maxIdleTTL {
			maxIdleTTL = cloneMaxIdle
		}
	}

	mgr := local.NewAgentCloneManager(local.AgentClonePolicy{
		MaxParallelClones: *maxParallel,
		DefaultIdleTTL:    *idleTTL,
		MaxIdleTTL:        maxIdleTTL,
		ClonePrefix:       *prefix,
	}, backend, nil)

	now := time.Now()
	prefixMatch := *prefix + "-"

	for _, c := range clones {
		if c == nil || c.ID == "" {
			continue
		}

		if !*allClones && !strings.HasPrefix(c.ID, prefixMatch) {
			continue
		}

		createdAt := now

		if c.CreatedAt != nil && !c.CreatedAt.IsZero() {
			createdAt = c.CreatedAt.Time
		}

		cloneTTL := *idleTTL
		if c.Metadata.MaxIdleMinutes > 0 {
			if perCloneTTL := time.Duration(c.Metadata.MaxIdleMinutes) * time.Minute; perCloneTTL > cloneTTL {
				cloneTTL = perCloneTTL
			}
		}

		lastActivityAt := createdAt

		switch {
		case c.DeleteAt != nil && !c.DeleteAt.IsZero():
			if c.DeleteAt.After(now) {
				backend.active[c.ID] = true
			} else if now.Sub(lastActivityAt) < cloneTTL {
				// Explicit scheduled deletion timestamp has already passed.
				lastActivityAt = now.Add(-cloneTTL - time.Second)
			}
		case !*forceAge:
			// /status does not report live Postgres session activity; when deleteAt is unset,
			// fail safe and skip destroying the clone unless --force-age is explicitly requested.
			backend.active[c.ID] = true
		}

		mgr.Track(local.ManagedClone{
			CloneID:        c.ID,
			AgentID:        c.ID,
			CreatedAt:      createdAt,
			LastActivityAt: lastActivityAt,
			IdleTTL:        cloneTTL,
			Protected:      c.IsProtected(),
		})
	}

	report := mgr.SweepIdle(reqCtx)

	if err := writeSweepReport(stdout, report, *jsonOut); err != nil {
		return err
	}

	if len(report.Errors) > 0 {
		return fmt.Errorf("ttl sweep completed with %d error(s)", len(report.Errors))
	}

	return nil
}

func writeSweepReport(w io.Writer, report local.SweepReport, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")

		return enc.Encode(report)
	}

	_, err := fmt.Fprintf(
		w,
		"destroyed=%d active_skipped=%d protected_skipped=%d errors=%d\n",
		len(report.Destroyed), len(report.ActiveSkipped), len(report.ProtectedSkipped), len(report.Errors),
	)

	return err
}

type dblabHTTPBackend struct {
	baseURL string
	token   string
	client  *http.Client
	active  map[string]bool
}

func (b *dblabHTTPBackend) fetchClones(ctx context.Context) ([]*models.Clone, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.baseURL+"/status", http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("failed to build status request: %w", err)
	}

	if b.token != "" {
		req.Header.Set("Verification-Token", b.token)
	}

	resp, err := b.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to query DBLab status at %s: %w", b.baseURL, err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("DBLab status returned HTTP %d", resp.StatusCode)
	}

	var status models.InstanceStatus

	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return nil, fmt.Errorf("failed to decode DBLab status: %w", err)
	}

	return status.Cloning.Clones, nil
}

func (b *dblabHTTPBackend) CreateClone(_ context.Context, _ local.ManagedClone) error {
	return errors.New("create clone is not supported by ttl-sweep")
}

func (b *dblabHTTPBackend) DestroyClone(ctx context.Context, cloneID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, b.baseURL+"/clone/"+cloneID, http.NoBody)
	if err != nil {
		return fmt.Errorf("failed to build destroy request: %w", err)
	}

	if b.token != "" {
		req.Header.Set("Verification-Token", b.token)
	}

	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to delete clone %s: %w", cloneID, err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("delete clone %s returned HTTP %d", cloneID, resp.StatusCode)
	}

	return nil
}

func (b *dblabHTTPBackend) CloneActive(_ context.Context, cloneID string) (bool, error) {
	return b.active[cloneID], nil
}
