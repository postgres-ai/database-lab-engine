/*
2026 © Postgres.ai
*/

// Package cloud plans Cloud DBLab deployments: local NVMe pools, multi-disk ZFS layouts,
// the multi-cloud instance matrix, private connectivity and monitoring-linked plan history.
package cloud

import (
	"errors"
	"fmt"
	"math"
	"strconv"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	// DefaultPoolName is the pool name DBLab uses out of the box.
	DefaultPoolName = "dblab_pool"
	// DefaultMountpoint is where DBLab expects the pool.
	DefaultMountpoint = "/var/lib/dblab/dblab_pool"
	// DefaultPGData is the data directory reseed restores into.
	DefaultPGData = "/var/lib/dblab/dblab_pool/data"

	// BackupWALG restores with WAL-G.
	BackupWALG = "walg"
	// BackupPgBackRest restores with pgBackRest.
	BackupPgBackRest = "pgbackrest"

	// assumedRestoreMiBps is a conservative restore throughput from object storage onto local
	// NVMe, used only to size the reseed estimate.
	assumedRestoreMiBps = 500
	mibPerTiB           = 1024 * 1024
	secondsPerMinute    = 60

	// MaxTargetTiB bounds multi-disk pool capacity so a request cannot force huge vdev allocations.
	MaxTargetTiB float64 = 10000
	// MinDiskSizeTiB bounds individual volume size so a request cannot allocate millions of tiny disks.
	MinDiskSizeTiB float64 = 0.1
	// MaxVdevWidth bounds disks per vdev in a generated pool plan.
	MaxVdevWidth = 32
	// MaxPoolDisks bounds the total number of disks in a single generated pool plan.
	MaxPoolDisks = 4096
)

// zfsCreateOptions are the dataset defaults DBLab recommends for PostgreSQL pools.
var zfsCreateOptions = []string{"-f", "-o", "ashift=12", "-O", "compression=on", "-O", "atime=off",
	"-O", "recordsize=128k", "-O", "logbias=throughput", "-m", DefaultMountpoint}

// ReseedPlan restores an empty ephemeral NVMe pool from backups after the instance lost its disks.
type ReseedPlan struct {
	BackupTool       string     `json:"backupTool"`
	Trigger          string     `json:"trigger"`
	Steps            []PlanStep `json:"steps"`
	EstimatedMinutes int        `json:"estimatedMinutes"`
	Warnings         []string   `json:"warnings"`
}

// PlanStep is one command of a generated plan.
type PlanStep struct {
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

// PoolPlan is a generated ZFS pool layout.
type PoolPlan struct {
	Name        string   `json:"name"`
	Layout      string   `json:"layout"`
	DataDevices []string `json:"dataDevices"`
	CacheDevice string   `json:"cacheDevice,omitempty"`
	LogDevice   string   `json:"logDevice,omitempty"`
	DiskCount   int      `json:"diskCount"`
	DiskSizeTiB float64  `json:"diskSizeTiB"`
	VdevCount   int      `json:"vdevCount"`
	UsableTiB   float64  `json:"usableTiB"`
	Create      PlanStep `json:"create"`
	Warnings    []string `json:"warnings"`
}

// GenerateReseedPlan builds the boot-time recovery for a pool that lives entirely on ephemeral
// NVMe: recreate the pool, fetch the latest base backup, replay WAL, then let DBLab snapshot it.
func GenerateReseedPlan(p models.CloudProfileConfig, nvmeDevices []string) (ReseedPlan, error) {
	if len(nvmeDevices) == 0 {
		return ReseedPlan{}, errors.New("reseed needs at least one local NVMe device")
	}

	tool := p.BackupTool
	if tool == "" {
		tool = BackupWALG
	}

	pool := PlanStep{Name: "recreate pool on local nvme", Command: "zpool",
		Args: append(append(append([]string{"create"}, zfsCreateOptions...), DefaultPoolName), nvmeDevices...)}

	plan := ReseedPlan{
		BackupTool: tool,
		Trigger:    fmt.Sprintf("zpool import %s fails at boot: the ephemeral devices came back empty", DefaultPoolName),
		Steps:      []PlanStep{pool},
		Warnings:   []string{"clones and branches do not survive a stop; anything worth keeping must be pushed to the source"},
	}

	switch tool {
	case BackupWALG:
		plan.Steps = append(plan.Steps,
			PlanStep{Name: "fetch base backup", Command: "wal-g", Args: []string{"backup-fetch", DefaultPGData, "LATEST"}},
			PlanStep{Name: "enable wal replay", Command: "touch", Args: []string{DefaultPGData + "/recovery.signal"}},
		)
	case BackupPgBackRest:
		plan.Steps = append(plan.Steps,
			PlanStep{Name: "restore base backup", Command: "pgbackrest",
				Args: []string{"--stanza=dblab", "--pg1-path=" + DefaultPGData, "--type=standby", "--delta", "restore"}},
		)
	default:
		return ReseedPlan{}, fmt.Errorf("unknown backup tool %q, expected %s or %s", tool, BackupWALG, BackupPgBackRest)
	}

	plan.Steps = append(plan.Steps,
		PlanStep{Name: "restart dblab engine", Command: "docker", Args: []string{"restart", "dblab_server"}})

	if math.IsNaN(p.DataSizeTiB) || math.IsInf(p.DataSizeTiB, 0) || p.DataSizeTiB < 0 || p.DataSizeTiB > MaxTargetTiB {
		return ReseedPlan{}, fmt.Errorf("dataSizeTiB must be between 0 and %.0f TiB", MaxTargetTiB)
	}

	if p.DataSizeTiB > 0 {
		seconds := p.DataSizeTiB * mibPerTiB / assumedRestoreMiBps
		plan.EstimatedMinutes = int(math.Ceil(seconds / secondsPerMinute))
	}

	return plan, nil
}

// GenerateL2ARCSLOGPlan keeps data on durable network disks and adds local NVMe as optional read
// cache and intent log. L2ARC/SLOG is postponed for standard deployments: prefer direct ephemeral
// NVMe with fast automated reseed for smaller databases, or a 3-node DBLab cluster (1 primary +
// 2 standbys) for production HA setups. Keep this mode strictly optional for specialized setups.
func GenerateL2ARCSLOGPlan(pool PoolPlan, nvmeDevices []string) (PoolPlan, error) {
	if len(pool.DataDevices) == 0 {
		return PoolPlan{}, errors.New("l2arc_slog needs at least one durable data device")
	}

	if len(nvmeDevices) == 0 {
		return PoolPlan{}, errors.New("l2arc_slog needs at least one local NVMe device")
	}

	pool.CacheDevice = nvmeDevices[0]
	pool.Create.Args = append(append([]string{}, pool.Create.Args...), "cache", pool.CacheDevice)

	if len(nvmeDevices) > 1 {
		pool.LogDevice = nvmeDevices[1]
		pool.Create.Args = append(pool.Create.Args, "log", pool.LogDevice)
	}

	if pool.LogDevice == "" {
		pool.Warnings = append(pool.Warnings, "one nvme device: used as l2arc only, no slog")
	}

	pool.Warnings = append(pool.Warnings,
		"l2arc/slog is optional and postponed for most setups; "+
			"prefer ephemeral nvme with fast reseed for smaller dbs, or a 3-node cluster (2 standbys) for ha",
		"after a stop the cache and log devices come back empty; import with zpool import -m and re-add them")

	return pool, nil
}

// raidzParity maps a raidz layout to its parity disks per vdev.
//
//nolint:mnd // parity per layout
var raidzParity = map[models.VdevLayout]int{models.VdevRAIDZ1: 1, models.VdevRAIDZ2: 2}

// defaultRaidzWidth is the number of disks per raidz vdev when none is given.
//
//nolint:mnd // common raidz widths
var defaultRaidzWidth = map[models.VdevLayout]int{models.VdevRAIDZ1: 5, models.VdevRAIDZ2: 6}

// GenerateMultiDiskPlan lays out a pool across as many durable disks as the target capacity
// needs. A single EBS or Persistent Disk volume tops out at 64 TiB, so larger pools must stripe
// several vdevs.
func GenerateMultiDiskPlan(p models.CloudProfileConfig, devicePrefix string) (PoolPlan, error) {
	v := p.MultiDiskVdevs
	if math.IsNaN(v.TargetTiB) || math.IsInf(v.TargetTiB, 0) || v.TargetTiB <= 0 {
		return PoolPlan{}, errors.New("multiDiskVdevs.targetTiB must be positive")
	}

	if v.TargetTiB > MaxTargetTiB {
		return PoolPlan{}, fmt.Errorf("multiDiskVdevs.targetTiB %.2f exceeds maximum %.0f TiB", v.TargetTiB, MaxTargetTiB)
	}

	maxDisk := MaxDiskTiB(p.Provider)
	if maxDisk <= 0 {
		return PoolPlan{}, fmt.Errorf("unknown provider %q", p.Provider)
	}

	diskSize := v.DiskSizeTiB
	if math.IsNaN(diskSize) || math.IsInf(diskSize, 0) || diskSize < 0 {
		return PoolPlan{}, errors.New("multiDiskVdevs.diskSizeTiB must be non-negative")
	}

	if diskSize == 0 {
		diskSize = maxDisk
	}

	if diskSize < MinDiskSizeTiB {
		return PoolPlan{}, fmt.Errorf("multiDiskVdevs.diskSizeTiB %.4f must be at least %.1f TiB", diskSize, MinDiskSizeTiB)
	}

	if diskSize > maxDisk {
		return PoolPlan{}, fmt.Errorf("disk size %.0f TiB exceeds the %s volume limit of %.0f TiB", diskSize, p.Provider, maxDisk)
	}

	layout := v.Layout
	if layout == "" {
		layout = models.VdevStripe
	}

	width, dataPerVdev, err := vdevGeometry(layout, v.VdevWidth)
	if err != nil {
		return PoolPlan{}, err
	}

	vdevs := int(math.Ceil(v.TargetTiB / (diskSize * float64(dataPerVdev))))

	disks := vdevs * width
	if disks > MaxPoolDisks {
		return PoolPlan{}, fmt.Errorf("pool plan requires %d disks, which exceeds maximum %d", disks, MaxPoolDisks)
	}

	devices := make([]string, disks)

	for i := range devices {
		devices[i] = devicePrefix + strconv.Itoa(i+1)
	}

	args := append(append([]string{"create"}, zfsCreateOptions...), DefaultPoolName)

	for i := 0; i < vdevs; i++ {
		if layout != models.VdevStripe {
			args = append(args, string(layout))
		}

		args = append(args, devices[i*width:(i+1)*width]...)
	}

	plan := PoolPlan{Name: DefaultPoolName, Layout: string(layout), DataDevices: devices, DiskCount: disks, DiskSizeTiB: diskSize,
		VdevCount: vdevs, UsableTiB: float64(vdevs*dataPerVdev) * diskSize, Create: PlanStep{Name: "create pool", Command: "zpool", Args: args},
		Warnings: []string{}}

	if layout == models.VdevStripe && disks > 1 {
		plan.Warnings = append(plan.Warnings, "stripe has no redundancy; one lost volume loses the pool, so reseed must be possible")
	}

	return plan, nil
}

// vdevGeometry returns the disks per vdev and the data disks among them.
func vdevGeometry(layout models.VdevLayout, width int) (int, int, error) {
	const mirrorWidth = 2

	switch layout {
	case models.VdevStripe:
		return 1, 1, nil
	case models.VdevMirror:
		return mirrorWidth, 1, nil
	case models.VdevRAIDZ1, models.VdevRAIDZ2:
		parity := raidzParity[layout]

		if width == 0 {
			width = defaultRaidzWidth[layout]
		}

		if width <= parity+1 {
			return 0, 0, fmt.Errorf("%s needs more than %d disks per vdev", layout, parity+1)
		}

		if width > MaxVdevWidth {
			return 0, 0, fmt.Errorf("%s width %d exceeds maximum %d disks per vdev", layout, width, MaxVdevWidth)
		}

		return width, width - parity, nil
	}

	return 0, 0, fmt.Errorf("unknown vdev layout %q", layout)
}
