/*
2026 © Postgres.ai
*/

// Package local provides local DBLab bootstrap, sleep/wake mount watchdog,
// and multi-agent clone TTL management.
package local

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/zfscmd"
)

const (
	defaultWatchdogInterval   = 15 * time.Second
	defaultSleepJumpThreshold = 30 * time.Second
	defaultPoolName           = "dblab_pool"
	defaultMountDir           = "/var/lib/dblab"
	defaultDatasetName        = "dataset_1"
	defaultColimaProfile      = "dblab"
	zfsOnlineState            = "ONLINE"
	zfsMountedYes             = "yes"
	mountPropagationShared    = "shared"
	zfsNameColumn             = "name"
	zfsMountedColumn          = "mounted"
	envCommand                = "env"
	colimaSSHBaseArgs         = 5
)

// CommandRunner executes system or VM commands; mockable for unit tests.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecRunner invokes commands using os/exec.
type ExecRunner struct{}

// Run executes the requested binary with arguments. A successful command returns its standard output
// alone, so warnings never end up in output that is parsed; a failed one returns the diagnostics as well.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return append(stdout.Bytes(), stderr.Bytes()...), err
	}

	return stdout.Bytes(), nil
}

// WatchdogConfig controls ZFS mount and sleep/wake health checks.
type WatchdogConfig struct {
	PoolName           string
	MountDir           string
	DiskFile           string
	ExpectedDatasets   []string
	UseColima          bool
	ColimaProfile      string
	UseSudo            bool
	CheckInterval      time.Duration
	SleepJumpThreshold time.Duration
}

// HealthStatus captures one watchdog verification pass and any recovery actions.
type HealthStatus struct {
	Healthy       bool
	PoolOnline    bool
	MountsValid   bool
	RSharedValid  bool
	SleepDetected bool
	Recovered     bool
	ActionsTaken  []string
	Errors        []string
	CheckedAt     time.Time
}

// Watchdog verifies ZFS pool health, dataset mounts, and rshared propagation
// across host or macOS VM sleep/wake cycles.
type Watchdog struct {
	cfg    WatchdogConfig
	runner CommandRunner
	zfs    *zfscmd.Client
	now    func() time.Time

	mu        sync.Mutex
	lastCheck time.Time
}

// NewWatchdog creates a Watchdog with defaults filled in for unset fields.
func NewWatchdog(cfg WatchdogConfig, runner CommandRunner, now func() time.Time) *Watchdog {
	cfg = normalizeWatchdogConfig(cfg)

	if runner == nil {
		runner = ExecRunner{}
	}

	if now == nil {
		now = time.Now
	}

	w := &Watchdog{
		cfg:    cfg,
		runner: runner,
		now:    now,
	}
	w.zfs = zfscmd.New(hostCommands{watchdog: w})

	return w
}

// hostCommands runs zfs and zpool where the pool lives: on this host or inside the Colima VM.
type hostCommands struct {
	watchdog *Watchdog
}

// RunStream runs the command with the requested environment and passes its standard output on.
func (h hostCommands) RunStream(
	ctx context.Context,
	name string,
	args []string,
	opts runners.StreamOptions,
) (*runners.StreamResult, error) {
	out, err := h.watchdog.execWithEnv(ctx, opts.Env, name, args...)
	if err != nil {
		return &runners.StreamResult{Stderr: strings.TrimSpace(string(out))}, err
	}

	if opts.Stdout != nil {
		_, _ = opts.Stdout.Write(out)
	}

	return &runners.StreamResult{}, nil
}

func normalizeWatchdogConfig(cfg WatchdogConfig) WatchdogConfig {
	if cfg.PoolName == "" {
		cfg.PoolName = defaultPoolName
	}

	if cfg.MountDir == "" {
		cfg.MountDir = defaultMountDir
	}

	if len(cfg.ExpectedDatasets) == 0 {
		cfg.ExpectedDatasets = []string{defaultDatasetName}
	}

	if cfg.ColimaProfile == "" {
		cfg.ColimaProfile = defaultColimaProfile
	}

	if cfg.CheckInterval <= 0 {
		cfg.CheckInterval = defaultWatchdogInterval
	}

	if cfg.SleepJumpThreshold <= 0 {
		cfg.SleepJumpThreshold = defaultSleepJumpThreshold
	}

	return cfg
}

// Check evaluates ZFS pool state, dataset mounts, and rshared propagation without modifying state.
func (w *Watchdog) Check(ctx context.Context) HealthStatus {
	checkedAt := w.now()
	sleepDetected := w.detectSleepJump(checkedAt)

	status := HealthStatus{
		SleepDetected: sleepDetected,
		CheckedAt:     checkedAt,
	}

	poolOnline, poolErr := w.checkPoolOnline(ctx)
	status.PoolOnline = poolOnline

	if poolErr != nil {
		status.Errors = append(status.Errors, poolErr.Error())
	}

	mountsValid, mountErr := w.checkDatasetsMounted(ctx)
	status.MountsValid = mountsValid

	if mountErr != nil {
		status.Errors = append(status.Errors, mountErr.Error())
	}

	rsharedValid, propErr := w.checkRShared(ctx)
	status.RSharedValid = rsharedValid

	if propErr != nil {
		status.Errors = append(status.Errors, propErr.Error())
	}

	status.Healthy = status.PoolOnline && status.MountsValid && status.RSharedValid

	return status
}

// CheckAndRecover runs Check and attempts automatic loop re-attach, pool import,
// dataset remount, and rshared propagation repair when unhealthy or after sleep/wake.
func (w *Watchdog) CheckAndRecover(ctx context.Context) (HealthStatus, error) {
	initial := w.Check(ctx)

	if initial.Healthy && !initial.SleepDetected {
		return initial, nil
	}

	var actions []string

	if !initial.RSharedValid {
		if err := w.repairRShared(ctx); err == nil {
			actions = append(actions, "mount --make-rshared "+w.cfg.MountDir)
		}
	}

	if !initial.PoolOnline {
		if w.cfg.DiskFile != "" {
			if attached, err := w.ensureLoopDevice(ctx); err == nil && attached {
				actions = append(actions, "losetup -fP "+w.cfg.DiskFile)
			}
		}

		if err := w.importPool(ctx); err == nil {
			actions = append(actions, "zpool import -f -N "+w.cfg.PoolName)
		}
	}

	if !initial.MountsValid || !initial.PoolOnline || initial.SleepDetected {
		if err := w.mountAllDatasets(ctx); err == nil {
			actions = append(actions, "zfs mount -a")
		}
	}

	final := w.recheckWithoutSleepUpdate(ctx, initial.SleepDetected)
	final.ActionsTaken = actions
	final.Recovered = !initial.Healthy && final.Healthy

	if !final.Healthy {
		return final, fmt.Errorf("zfs mount recovery incomplete for pool %s: %s",
			w.cfg.PoolName, strings.Join(final.Errors, "; "))
	}

	return final, nil
}

// Run executes periodic CheckAndRecover passes until ctx is canceled.
func (w *Watchdog) Run(ctx context.Context) error {
	if _, err := w.CheckAndRecover(ctx); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}

	ticker := time.NewTicker(w.cfg.CheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			_, _ = w.CheckAndRecover(ctx)
		}
	}
}

func (w *Watchdog) recheckWithoutSleepUpdate(ctx context.Context, sleepDetected bool) HealthStatus {
	status := HealthStatus{
		SleepDetected: sleepDetected,
		CheckedAt:     w.now(),
	}

	poolOnline, poolErr := w.checkPoolOnline(ctx)
	status.PoolOnline = poolOnline

	if poolErr != nil {
		status.Errors = append(status.Errors, poolErr.Error())
	}

	mountsValid, mountErr := w.checkDatasetsMounted(ctx)
	status.MountsValid = mountsValid

	if mountErr != nil {
		status.Errors = append(status.Errors, mountErr.Error())
	}

	rsharedValid, propErr := w.checkRShared(ctx)
	status.RSharedValid = rsharedValid

	if propErr != nil {
		status.Errors = append(status.Errors, propErr.Error())
	}

	status.Healthy = status.PoolOnline && status.MountsValid && status.RSharedValid

	return status
}

func (w *Watchdog) detectSleepJump(now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.lastCheck.IsZero() {
		w.lastCheck = now

		return false
	}

	elapsed := now.Sub(w.lastCheck)
	w.lastCheck = now

	return elapsed > w.cfg.CheckInterval+w.cfg.SleepJumpThreshold
}

func (w *Watchdog) checkPoolOnline(ctx context.Context) (bool, error) {
	health, err := w.zfs.PoolHealth(ctx, w.cfg.PoolName)
	if err != nil {
		return false, fmt.Errorf("pool %s unavailable: %w", w.cfg.PoolName, err)
	}

	if health != zfsOnlineState {
		return false, fmt.Errorf("pool %s state is %q, expected %s", w.cfg.PoolName, health, zfsOnlineState)
	}

	return true, nil
}

func (w *Watchdog) checkDatasetsMounted(ctx context.Context) (bool, error) {
	records, err := w.zfs.List(ctx, zfscmd.ListOptions{
		Scope:   zfscmd.Scope{Targets: []string{w.cfg.PoolName}, Recursive: true},
		Columns: []string{zfsNameColumn, zfsMountedColumn},
	})
	if err != nil {
		return false, fmt.Errorf("failed to list datasets for %s: %w", w.cfg.PoolName, err)
	}

	mountedMap := make(map[string]bool, len(records))

	for _, record := range records {
		row := record.Reader()
		mountedMap[row.Raw(zfsNameColumn)] = row.Raw(zfsMountedColumn) == zfsMountedYes

		if err := row.Err(); err != nil {
			return false, err
		}
	}

	var unmounted []string

	for _, ds := range w.cfg.ExpectedDatasets {
		fullName := ds
		if !strings.HasPrefix(ds, w.cfg.PoolName+"/") && ds != w.cfg.PoolName {
			fullName = w.cfg.PoolName + "/" + ds
		}

		if !mountedMap[fullName] {
			unmounted = append(unmounted, fullName)
		}
	}

	if len(unmounted) > 0 {
		return false, fmt.Errorf("unmounted datasets: %s", strings.Join(unmounted, ", "))
	}

	return true, nil
}

func (w *Watchdog) checkRShared(ctx context.Context) (bool, error) {
	out, err := w.execHostOrVM(ctx, "findmnt", "-no", "PROPAGATION", w.cfg.MountDir)
	if err != nil {
		return false, fmt.Errorf("failed to inspect mount propagation on %s: %w", w.cfg.MountDir, err)
	}

	prop := strings.TrimSpace(string(out))
	if prop != mountPropagationShared {
		return false, fmt.Errorf("mount %s propagation is %q, expected %s", w.cfg.MountDir, prop, mountPropagationShared)
	}

	return true, nil
}

func (w *Watchdog) ensureLoopDevice(ctx context.Context) (bool, error) {
	out, err := w.execHostOrVM(ctx, "losetup", "-j", w.cfg.DiskFile)
	if err == nil && strings.TrimSpace(string(out)) != "" {
		return false, nil
	}

	if _, err := w.execHostOrVM(ctx, "losetup", "-fP", w.cfg.DiskFile); err != nil {
		return false, err
	}

	return true, nil
}

func (w *Watchdog) importPool(ctx context.Context) error {
	return w.zfs.PoolImport(ctx, w.cfg.PoolName)
}

func (w *Watchdog) mountAllDatasets(ctx context.Context) error {
	return w.zfs.MountAll(ctx)
}

func (w *Watchdog) repairRShared(ctx context.Context) error {
	_, _ = w.execHostOrVM(ctx, "mount", "--bind", w.cfg.MountDir, w.cfg.MountDir)
	_, err := w.execHostOrVM(ctx, "mount", "--make-rshared", w.cfg.MountDir)

	return err
}

func (w *Watchdog) execHostOrVM(ctx context.Context, name string, args ...string) ([]byte, error) {
	return w.execWithEnv(ctx, nil, name, args...)
}

// execWithEnv runs a command on this host or inside the Colima VM, through sudo when configured,
// with env ("NAME=value" entries) added to its environment. The entries are set outside sudo,
// the same way the engine sets them, so they also reach a command that runs over ssh.
func (w *Watchdog) execWithEnv(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	command := make([]string, 0, len(env)+len(args)+colimaSSHBaseArgs)

	if w.cfg.UseColima {
		command = append(command, "colima", "ssh", "--profile", w.cfg.ColimaProfile, "--")
	}

	if len(env) > 0 {
		command = append(command, envCommand)
		command = append(command, env...)
	}

	if w.cfg.UseSudo {
		command = append(command, "sudo")
	}

	command = append(command, name)
	command = append(command, args...)

	return w.runner.Run(ctx, command[0], command[1:]...)
}
