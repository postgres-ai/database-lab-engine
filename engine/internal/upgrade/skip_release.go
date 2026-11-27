/*
2026 © Postgres.ai
*/

package upgrade

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	flagUsername = "--username"
	flagHost     = "--host"
	flagPort     = "--port"

	defaultParallelJobs = 4
	// checksumsDefaultFrom is the first major whose initdb enables data checksums by default.
	checksumsDefaultFrom = 18
)

// CommandRunner runs one program with its arguments. Arguments are passed as argv, never
// through a shell.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

// CloneLayout is where the clone keeps its data and where the target binaries live.
type CloneLayout struct {
	// CloneDir is the clone's mount point; every path the upgrade writes must be inside it.
	CloneDir   string
	DataDir    string
	NewDataDir string
	DumpDir    string
	// OldBinDir and NewBinDir are formatted with the major, e.g. /usr/lib/postgresql/%d/bin.
	BinDirPattern string
	SocketDir     string
	Port          int
	NewPort       int
	Username      string
	Database      string
	Jobs          int
	// Encoding, LCCollate, LCCtype and DataChecksums must match the old cluster: pg_upgrade
	// rejects a target initialized differently.
	Encoding      string
	LCCollate     string
	LCCtype       string
	DataChecksums bool
}

// Step is one command of an upgrade plan.
type Step struct {
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

// StepResult is the outcome of one executed step.
type StepResult struct {
	Step   Step   `json:"step"`
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
}

// Plan is an ordered upgrade plan with the preflight it was built from.
type Plan struct {
	Preflight models.UpgradePreflightResult `json:"preflight"`
	Steps     []Step                        `json:"steps"`
}

// RunResult is the outcome of an executed plan.
type RunResult struct {
	Plan         Plan                              `json:"plan"`
	Executed     []StepResult                      `json:"executed"`
	Succeeded    bool                              `json:"succeeded"`
	Verification *models.UpgradeVerificationReport `json:"verification,omitempty"`
}

// VerifyFunc verifies the upgraded clone once every step has succeeded.
type VerifyFunc func(ctx context.Context) (*models.UpgradeVerificationReport, error)

// ErrNotReady is returned when the preflight reports blockers.
var ErrNotReady = errors.New("upgrade preflight reported blockers")

// Orchestrator builds and executes skip-release upgrade plans for one isolated clone.
type Orchestrator struct {
	Runner           CommandRunner
	MaxPGUpgradeJump int
}

// Plan runs the preflight and lists the commands of the selected strategy.
func (o *Orchestrator) Plan(req models.SkipReleaseUpgradeRequest, layout CloneLayout, iso *IsolationInput) (Plan, error) {
	pre := Preflight(PreflightInput{Request: req, MaxPGUpgradeJump: o.MaxPGUpgradeJump, Isolation: iso})
	plan := Plan{Preflight: pre, Steps: []Step{}}

	if !pre.Ready {
		return plan, ErrNotReady
	}

	if err := validateLayout(layout); err != nil {
		return plan, err
	}

	if layout.Jobs <= 0 {
		layout.Jobs = defaultParallelJobs
	}

	switch pre.Strategy {
	case models.UpgradeStrategyPGUpgrade:
		plan.Steps = pgUpgradeSteps(req, layout)
	case models.UpgradeStrategyLogical:
		plan.Steps = logicalSteps(req, layout)
	default:
		return plan, fmt.Errorf("unsupported strategy %q", pre.Strategy)
	}

	plan.Steps = append(plan.Steps, postUpgradeSteps(req, layout, pre.Strategy)...)

	return plan, nil
}

// Run executes the plan step by step and stops at the first failure. The old data directory is
// never removed here: the caller promotes the new one only after Run succeeds.
func (o *Orchestrator) Run(ctx context.Context, req models.SkipReleaseUpgradeRequest, layout CloneLayout, iso *IsolationInput,
	verify VerifyFunc) (RunResult, error) {
	if o.Runner == nil {
		return RunResult{}, errors.New("no command runner configured")
	}

	plan, err := o.Plan(req, layout, iso)
	res := RunResult{Plan: plan, Executed: []StepResult{}}

	if err != nil {
		return res, err
	}

	for _, step := range plan.Steps {
		if err := ctx.Err(); err != nil {
			return res, err
		}

		out, err := o.Runner.Run(ctx, step.Command, step.Args...)
		sr := StepResult{Step: step, Output: out}

		if err != nil {
			sr.Error = err.Error()
			res.Executed = append(res.Executed, sr)

			return res, fmt.Errorf("step %q failed: %w", step.Name, err)
		}

		res.Executed = append(res.Executed, sr)
	}

	res.Succeeded = true

	if !req.RunVerification || verify == nil {
		return res, nil
	}

	report, err := verify(ctx)
	if err != nil {
		return res, fmt.Errorf("verification failed: %w", err)
	}

	res.Verification = report

	return res, nil
}

func validateLayout(l CloneLayout) error {
	if l.CloneDir == "" || l.BinDirPattern == "" || l.SocketDir == "" {
		return errors.New("clone layout needs cloneDir, binDirPattern and socketDir")
	}

	if strings.Count(l.BinDirPattern, "%d") != 1 {
		return fmt.Errorf("binDirPattern %q must contain exactly one %%d", l.BinDirPattern)
	}

	root := path.Clean(l.CloneDir)

	for _, p := range []string{l.DataDir, l.NewDataDir, l.DumpDir} {
		if p == "" {
			return errors.New("clone layout needs dataDir, newDataDir and dumpDir")
		}

		if !path.IsAbs(p) || !strings.HasPrefix(path.Clean(p), root+"/") {
			return fmt.Errorf("path %q is outside the clone directory %q", p, l.CloneDir)
		}
	}

	return nil
}

func binDir(l CloneLayout, major int) string {
	return fmt.Sprintf(l.BinDirPattern, major)
}

func initdbStep(req models.SkipReleaseUpgradeRequest, l CloneLayout) Step {
	args := []string{"--pgdata", l.NewDataDir, flagUsername, l.Username}

	for _, opt := range [][2]string{{"--encoding", l.Encoding}, {"--lc-collate", l.LCCollate}, {"--lc-ctype", l.LCCtype}} {
		if opt[1] != "" {
			args = append(args, opt[0], opt[1])
		}
	}

	switch {
	case l.DataChecksums:
		args = append(args, "--data-checksums")
	case req.TargetPGMajor >= checksumsDefaultFrom:
		args = append(args, "--no-data-checksums")
	}

	return Step{Name: "initdb target cluster", Command: path.Join(binDir(l, req.TargetPGMajor), "initdb"), Args: args}
}

func pgUpgradeSteps(req models.SkipReleaseUpgradeRequest, l CloneLayout) []Step {
	mode := "--link"
	if req.TransferMode == models.TransferModeClone {
		mode = "--clone"
	}

	base := []string{
		"--old-bindir", binDir(l, req.SourcePGMajor),
		"--new-bindir", binDir(l, req.TargetPGMajor),
		"--old-datadir", l.DataDir,
		"--new-datadir", l.NewDataDir,
		flagUsername, l.Username,
		"--socketdir", l.SocketDir,
		"--jobs", strconv.Itoa(l.Jobs),
		mode,
	}
	pgUpgrade := path.Join(binDir(l, req.TargetPGMajor), "pg_upgrade")

	return []Step{
		initdbStep(req, l),
		{Name: "pg_upgrade check", Command: pgUpgrade, Args: append(append([]string{}, base...), "--check")},
		{Name: "pg_upgrade " + strings.TrimPrefix(mode, "--"), Command: pgUpgrade, Args: base},
		pgCtlStart(req, l, l.NewDataDir, l.Port),
	}
}

func logicalSteps(req models.SkipReleaseUpgradeRequest, l CloneLayout) []Step {
	newBin := binDir(l, req.TargetPGMajor)
	port := strconv.Itoa(l.Port)
	newPort := strconv.Itoa(l.NewPort)

	return []Step{
		initdbStep(req, l),
		pgCtlStart(req, l, l.NewDataDir, l.NewPort),
		{Name: "dump globals", Command: path.Join(newBin, "pg_dumpall"),
			Args: []string{"--globals-only", flagHost, l.SocketDir, flagPort, port, flagUsername, l.Username,
				"--file", path.Join(l.DumpDir, "globals.sql")}},
		{Name: "restore globals", Command: path.Join(newBin, "psql"),
			Args: []string{flagHost, l.SocketDir, flagPort, newPort, flagUsername, l.Username, "--dbname", "postgres",
				"--set", "ON_ERROR_STOP=0", "--file", path.Join(l.DumpDir, "globals.sql")}},
		{Name: "pg_dump", Command: path.Join(newBin, "pg_dump"),
			Args: []string{flagHost, l.SocketDir, flagPort, port, flagUsername, l.Username, "--dbname", l.Database,
				"--format", "directory", "--jobs", strconv.Itoa(l.Jobs), "--file", path.Join(l.DumpDir, l.Database)}},
		{Name: "create database", Command: path.Join(newBin, "createdb"),
			Args: []string{flagHost, l.SocketDir, flagPort, newPort, flagUsername, l.Username, l.Database}},
		{Name: "pg_restore", Command: path.Join(newBin, "pg_restore"),
			Args: []string{flagHost, l.SocketDir, flagPort, newPort, flagUsername, l.Username, "--dbname", l.Database,
				"--jobs", strconv.Itoa(l.Jobs), "--no-owner", path.Join(l.DumpDir, l.Database)}},
	}
}

func pgCtlStart(req models.SkipReleaseUpgradeRequest, l CloneLayout, dataDir string, port int) Step {
	return Step{Name: "start target cluster", Command: path.Join(binDir(l, req.TargetPGMajor), "pg_ctl"),
		Args: []string{"start", "--pgdata", dataDir, "--log", path.Join(l.CloneDir, "pg_ctl_target.log"), "--wait",
			"--options", fmt.Sprintf("-p %d -k %s -c listen_addresses=''", port, l.SocketDir)}}
}

func postUpgradeSteps(req models.SkipReleaseUpgradeRequest, l CloneLayout, strategy models.UpgradeStrategy) []Step {
	newBin := binDir(l, req.TargetPGMajor)
	port := l.Port

	if strategy == models.UpgradeStrategyLogical {
		port = l.NewPort
	}

	conn := []string{flagHost, l.SocketDir, flagPort, strconv.Itoa(port), flagUsername, l.Username}
	steps := make([]Step, 0, len(req.Extensions)+1)

	for _, ext := range req.Extensions {
		steps = append(steps, Step{Name: "update extension " + ext, Command: path.Join(newBin, "psql"),
			Args: append(append([]string{}, conn...), "--dbname", l.Database, "--set", "ON_ERROR_STOP=1",
				"--command", fmt.Sprintf(`alter extension "%s" update`, strings.ReplaceAll(ext, `"`, `""`)))})
	}

	analyze := append(append([]string{}, conn...), "--all", "--analyze-in-stages")

	// pg_upgrade of 18+ carries statistics over, so only relations without them need analyzing.
	if strategy == models.UpgradeStrategyPGUpgrade && req.TargetPGMajor >= statsPreservedFrom {
		analyze = append(analyze, "--missing-stats-only")
	}

	return append(steps, Step{Name: "analyze", Command: path.Join(newBin, "vacuumdb"), Args: analyze})
}
