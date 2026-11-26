/*
2026 © Postgres.ai
*/

package cloud

import (
	"encoding/json"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func profile(provider models.CloudProvider, arch models.CPUArch, nvme models.NVMeMode, network models.PrivateNetwork) models.CloudProfileConfig {
	return models.CloudProfileConfig{Provider: provider, Arch: arch, NVMeMode: nvme, PrivateNetwork: network, NoCustomerSSH: true}
}

func TestNVMe_ReseedPlan(t *testing.T) {
	tests := []struct {
		name    string
		tool    string
		fetch   string
		wantErr string
	}{
		{name: "wal-g is the default", tool: "", fetch: "wal-g backup-fetch /var/lib/dblab/dblab_pool/data LATEST"},
		{name: "pgbackrest delta restore", tool: BackupPgBackRest, fetch: "pgbackrest --stanza=dblab"},
		{name: "unknown tool", tool: "barman", wantErr: "unknown backup tool"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := profile(models.CloudAWS, models.ArchAMD64, models.NVMeReseed, models.PrivateLink)
			p.BackupTool, p.DataSizeTiB = tt.tool, 2

			plan, err := GenerateReseedPlan(p, []string{"/dev/nvme1n1", "/dev/nvme2n1"})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, "zpool", plan.Steps[0].Command)
			assert.Equal(t, []string{"dblab_pool", "/dev/nvme1n1", "/dev/nvme2n1"}, plan.Steps[0].Args[len(plan.Steps[0].Args)-3:])
			assert.Contains(t, stepsText(plan.Steps), tt.fetch)
			assert.Equal(t, 70, plan.EstimatedMinutes)
		})
	}

	_, err := GenerateReseedPlan(profile(models.CloudAWS, models.ArchAMD64, models.NVMeReseed, models.PrivateLink), nil)
	require.ErrorContains(t, err, "at least one local NVMe device")

	huge := profile(models.CloudAWS, models.ArchAMD64, models.NVMeReseed, models.PrivateLink)
	huge.DataSizeTiB = MaxTargetTiB + 1
	_, err = GenerateReseedPlan(huge, []string{"/dev/nvme1n1"})
	require.ErrorContains(t, err, "dataSizeTiB")
}

func stepsText(steps []PlanStep) string {
	var b strings.Builder

	for _, s := range steps {
		b.WriteString(s.Command + " " + strings.Join(s.Args, " ") + "\n")
	}

	return b.String()
}

func TestNVMe_L2ARCSLOGOverDurableDisks(t *testing.T) {
	p := profile(models.CloudAWS, models.ArchAMD64, models.NVMeL2ARCSLOG, models.PrivateLink)
	p.DataSizeTiB = 10

	plan, err := PlanDeployment(p)
	require.NoError(t, err)
	require.NotNil(t, plan.Pool)
	assert.Nil(t, plan.Reseed)
	assert.Equal(t, "i4i.2xlarge", plan.Instance.Name)

	args := strings.Join(plan.Pool.Create.Args, " ")
	assert.Contains(t, args, "dblab_pool /dev/disk/by-id/dblab-data-1 cache /dev/disk/by-id/dblab-local-nvme-0 log /dev/disk/by-id/dblab-local-nvme-1")
	assert.Equal(t, "/dev/disk/by-id/dblab-local-nvme-0", plan.Pool.CacheDevice)

	single, err := GenerateL2ARCSLOGPlan(PoolPlan{DataDevices: []string{"/dev/sdb"}, Create: PlanStep{Args: []string{"create", "p", "/dev/sdb"}}},
		[]string{"/dev/nvme1n1"})
	require.NoError(t, err)
	assert.Empty(t, single.LogDevice)
	assert.Equal(t, []string{"create", "p", "/dev/sdb", "cache", "/dev/nvme1n1"}, single.Create.Args)

	_, err = GenerateL2ARCSLOGPlan(PoolPlan{}, []string{"/dev/nvme1n1"})
	require.ErrorContains(t, err, "durable data device")
}

func TestNVMe_MultiDiskOver64TiB(t *testing.T) {
	tests := []struct {
		name      string
		provider  models.CloudProvider
		vdevs     models.MultiDiskVdevs
		disks     int
		vdevCount int
		usable    float64
		wantErr   string
	}{
		{name: "aws 200 TiB stripe of 64 TiB volumes", provider: models.CloudAWS, vdevs: models.MultiDiskVdevs{TargetTiB: 200},
			disks: 4, vdevCount: 4, usable: 256},
		{name: "gcp 100 TiB raidz2 of 16 TiB disks", provider: models.CloudGCP,
			vdevs: models.MultiDiskVdevs{Layout: models.VdevRAIDZ2, TargetTiB: 100, DiskSizeTiB: 16}, disks: 12, vdevCount: 2, usable: 128},
		{name: "aws 70 TiB mirror", provider: models.CloudAWS, vdevs: models.MultiDiskVdevs{Layout: models.VdevMirror, TargetTiB: 70},
			disks: 4, vdevCount: 2, usable: 128},
		{name: "hetzner 65 TiB raidz1 width 4", provider: models.CloudHetzner,
			vdevs: models.MultiDiskVdevs{Layout: models.VdevRAIDZ1, TargetTiB: 65, VdevWidth: 4}, disks: 12, vdevCount: 3, usable: 90},
		{name: "disk beyond provider limit", provider: models.CloudHetzner, vdevs: models.MultiDiskVdevs{TargetTiB: 65, DiskSizeTiB: 20},
			wantErr: "exceeds the hetzner volume limit"},
		{name: "raidz2 too narrow", provider: models.CloudAWS, vdevs: models.MultiDiskVdevs{Layout: models.VdevRAIDZ2, TargetTiB: 65, VdevWidth: 3},
			wantErr: "needs more than 3 disks"},
		{name: "no target", provider: models.CloudAWS, vdevs: models.MultiDiskVdevs{}, wantErr: "must be positive"},
		{name: "target exceeds max", provider: models.CloudAWS, vdevs: models.MultiDiskVdevs{TargetTiB: MaxTargetTiB + 1}, wantErr: "exceeds maximum"},
		{name: "target is NaN", provider: models.CloudAWS, vdevs: models.MultiDiskVdevs{TargetTiB: math.NaN()}, wantErr: "must be positive"},
		{name: "disk too small", provider: models.CloudAWS, vdevs: models.MultiDiskVdevs{TargetTiB: 10, DiskSizeTiB: 0.01}, wantErr: "must be at least"},
		{name: "disk negative", provider: models.CloudAWS, vdevs: models.MultiDiskVdevs{TargetTiB: 10, DiskSizeTiB: -1}, wantErr: "must be non-negative"},
		{name: "vdev width exceeds max", provider: models.CloudAWS, vdevs: models.MultiDiskVdevs{Layout: models.VdevRAIDZ1, TargetTiB: 100, VdevWidth: MaxVdevWidth + 1},
			wantErr: "exceeds maximum"},
		{name: "too many total disks", provider: models.CloudAWS, vdevs: models.MultiDiskVdevs{TargetTiB: MaxTargetTiB, DiskSizeTiB: MinDiskSizeTiB},
			wantErr: "exceeds maximum"},
		{name: "unknown provider", provider: "unknown", vdevs: models.MultiDiskVdevs{TargetTiB: 10}, wantErr: "unknown provider"},
		{name: "unknown layout", provider: models.CloudAWS, vdevs: models.MultiDiskVdevs{Layout: "raidz9", TargetTiB: 1}, wantErr: "unknown vdev layout"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := profile(tt.provider, models.ArchAMD64, models.NVMeNone, models.PrivateTunnel)
			p.MultiDiskVdevs = tt.vdevs

			plan, err := GenerateMultiDiskPlan(p, "/dev/disk/by-id/d")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.disks, plan.DiskCount)
			assert.Equal(t, tt.vdevCount, plan.VdevCount)
			assert.InDelta(t, tt.usable, plan.UsableTiB, 0.001)
			assert.GreaterOrEqual(t, plan.UsableTiB, tt.vdevs.TargetTiB)
			assert.Greater(t, plan.UsableTiB, 64.0)

			if tt.vdevs.Layout != "" && tt.vdevs.Layout != models.VdevStripe {
				assert.Equal(t, tt.vdevCount, strings.Count(strings.Join(plan.Create.Args, " "), " "+string(tt.vdevs.Layout)+" "))
			}
		})
	}
}

func TestNVMe_StripeWarnsAboutRedundancy(t *testing.T) {
	p := profile(models.CloudAWS, models.ArchAMD64, models.NVMeNone, models.PrivateLink)
	p.MultiDiskVdevs = models.MultiDiskVdevs{TargetTiB: 100}

	plan, err := GenerateMultiDiskPlan(p, "/dev/d")
	require.NoError(t, err)
	assert.Contains(t, strings.Join(plan.Warnings, " "), "no redundancy")
	assert.Equal(t, []string{"/dev/d1", "/dev/d2"}, plan.DataDevices)
}

func TestMultiCloud_InstanceSelection(t *testing.T) {
	tests := []struct {
		name    string
		p       models.CloudProfileConfig
		want    string
		wantErr string
	}{
		{name: "aws amd64", p: profile(models.CloudAWS, models.ArchAMD64, models.NVMeNone, models.PrivateLink), want: "m7i.2xlarge"},
		{name: "aws arm64", p: profile(models.CloudAWS, models.ArchARM64, models.NVMeNone, models.PrivateLink), want: "m7g.2xlarge"},
		{name: "aws amd64 nvme", p: profile(models.CloudAWS, models.ArchAMD64, models.NVMeReseed, models.PrivateLink), want: "i4i.2xlarge"},
		{name: "aws arm64 nvme", p: profile(models.CloudAWS, models.ArchARM64, models.NVMeReseed, models.PrivateLink), want: "i4g.2xlarge"},
		{name: "gcp amd64", p: profile(models.CloudGCP, models.ArchAMD64, models.NVMeNone, models.PrivatePSC), want: "n2-standard-8"},
		{name: "gcp arm64", p: profile(models.CloudGCP, models.ArchARM64, models.NVMeNone, models.PrivatePSC), want: "t2a-standard-8"},
		{name: "gcp amd64 local ssd", p: profile(models.CloudGCP, models.ArchAMD64, models.NVMeReseed, models.PrivatePSC), want: "n2-standard-8+lssd"},
		{name: "hetzner amd64", p: profile(models.CloudHetzner, models.ArchAMD64, models.NVMeNone, models.PrivateTunnel), want: "cpx41"},
		{name: "hetzner arm64", p: profile(models.CloudHetzner, models.ArchARM64, models.NVMeNone, models.PrivateTunnel), want: "cax31"},
		{name: "gcp arm64 has no local ssd", p: profile(models.CloudGCP, models.ArchARM64, models.NVMeReseed, models.PrivatePSC), wantErr: "no gcp arm64"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			it, err := SelectInstance(tt.p)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, it.Name)
			assert.Equal(t, tt.p.Arch, it.Arch)
		})
	}

	big := profile(models.CloudAWS, models.ArchARM64, models.NVMeNone, models.PrivateLink)
	big.MinMemoryGiB = 64

	it, err := SelectInstance(big)
	require.NoError(t, err)
	assert.Equal(t, "r7g.2xlarge", it.Name)
}

func TestMultiCloud_PrivateNetworkAndZeroSSH(t *testing.T) {
	tests := []struct {
		name     string
		p        models.CloudProfileConfig
		resource string
		wantErr  string
	}{
		{name: "aws privatelink", p: profile(models.CloudAWS, models.ArchARM64, models.NVMeNone, models.PrivateLink),
			resource: "aws_vpc_endpoint_service"},
		{name: "gcp psc", p: profile(models.CloudGCP, models.ArchARM64, models.NVMeNone, models.PrivatePSC),
			resource: "google_compute_service_attachment"},
		{name: "hetzner tunnel", p: profile(models.CloudHetzner, models.ArchARM64, models.NVMeNone, models.PrivateTunnel), resource: "wireguard_peer"},
		{name: "aws tunnel", p: profile(models.CloudAWS, models.ArchAMD64, models.NVMeNone, models.PrivateTunnel), resource: "wireguard_peer"},
		{name: "privatelink on gcp", p: profile(models.CloudGCP, models.ArchAMD64, models.NVMeNone, models.PrivateLink), wantErr: "use psc or tunnel"},
		{name: "psc on hetzner", p: profile(models.CloudHetzner, models.ArchAMD64, models.NVMeNone, models.PrivatePSC), wantErr: "use tunnel"},
		{name: "public network refused", p: profile(models.CloudAWS, models.ArchAMD64, models.NVMeNone, models.PrivateNetNone),
			wantErr: "unknown private network"},
		{name: "customer ssh refused", p: models.CloudProfileConfig{Provider: models.CloudAWS, Arch: models.ArchAMD64, PrivateNetwork: models.PrivateLink},
			wantErr: "noCustomerSsh"},
		{name: "unknown arch", p: profile(models.CloudAWS, "riscv64", models.NVMeNone, models.PrivateLink), wantErr: "unknown arch"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := PlanDeployment(tt.p)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, "linux/"+string(tt.p.Arch), plan.DockerPlatform)
			assert.Empty(t, plan.Network.PublicIngress)
			require.NoError(t, AssertNoCustomerSSH(plan.Access))
			assert.Empty(t, plan.Access.SSHAuthorizedKeys)
			assert.False(t, plan.Access.PasswordAuth)
			assert.Contains(t, plan.Access.CloudInit, "ssh_pwauth: false")

			kinds := make([]string, 0, len(plan.Network.Resources))
			for _, r := range plan.Network.Resources {
				kinds = append(kinds, r.Kind)
			}

			assert.Contains(t, kinds, tt.resource)
		})
	}
}

func TestMultiCloud_AssertNoCustomerSSHCatchesKeys(t *testing.T) {
	assert.ErrorIs(t, AssertNoCustomerSSH(AccessPolicy{SSHAuthorizedKeys: []string{"ssh-ed25519 AAAA"}}), ErrCustomerSSH)
	assert.ErrorIs(t, AssertNoCustomerSSH(AccessPolicy{PasswordAuth: true}), ErrCustomerSSH)
	assert.ErrorIs(t, AssertNoCustomerSSH(AccessPolicy{Metadata: map[string]string{"ssh-keys": "user:ssh-rsa AAAA"}}), ErrCustomerSSH)
	assert.ErrorIs(t, AssertNoCustomerSSH(AccessPolicy{Metadata: map[string]string{"key_name": "customer"}}), ErrCustomerSSH)

	policy, err := GenerateAccessPolicy(profile(models.CloudGCP, models.ArchARM64, models.NVMeNone, models.PrivatePSC))
	require.NoError(t, err)
	assert.Equal(t, "true", policy.Metadata["block-project-ssh-keys"])
}

func TestPlanHistory_NormalizeAndFingerprint(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  string
	}{
		{name: "literals and case", query: "SELECT * FROM Orders WHERE id = 42 AND status = 'paid'",
			want: "select * from orders where id = ? and status = ?"},
		{name: "comments and whitespace", query: "select  a -- trailing\n from t /* block */ where b=$1",
			want: "select a from t where b = ?"},
		{name: "in list collapses", query: "select 1 from t where id in (1, 2, 3, 4)", want: "select ? from t where id in (...)"},
		{name: "quoted identifier keeps case", query: `select "UserId" from "Users"`, want: `select "UserId" from "Users"`},
		{name: "escape and dollar strings", query: "select E'it\\'s', $$a 'b' c$$, $fn$x$fn$, 1.5e3, .5",
			want: "select ? , ? , ? , ? , ?"},
		{name: "identifiers with digits stay", query: "select t1.col_2 from t1", want: "select t1 . col_2 from t1"},
		{name: "empty parens stay", query: "select now()", want: "select now ( )"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, NormalizeSQL(tt.query))
		})
	}

	a := Fingerprint("select * from orders where id = 1")
	assert.Len(t, a, 16)
	assert.Equal(t, a, Fingerprint("SELECT *\n  FROM orders WHERE id = 987 -- hi"))
	assert.Equal(t, Fingerprint("select 1 from t where id in (1,2)"), Fingerprint("select 1 from t where id in (5, 6, 7, 8, 9)"))
	assert.NotEqual(t, a, Fingerprint("select * from orders where user_id = 1"))
}

func TestPlanHistory_MacroMetricsFromPGSS(t *testing.T) {
	t0 := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	hot := "select * from orders where id = $1"
	cold := "select * from users where id = $1"

	prev := PGSSSnapshot{CapturedAt: t0, Rows: []PGSSRow{
		{Query: hot, Calls: 1000, TotalExecTime: 500, SharedBlksHit: 4000, SharedBlksRead: 10},
		{Query: cold, Calls: 10, TotalExecTime: 5},
	}}
	curr := PGSSSnapshot{CapturedAt: t0.Add(time.Minute), WaitEvents: map[string]string{Fingerprint(hot): "IO:DataFileRead"}, Rows: []PGSSRow{
		{Query: hot, Calls: 7000, TotalExecTime: 3500, SharedBlksHit: 28000, SharedBlksRead: 70},
		{Query: cold, Calls: 70, TotalExecTime: 65},
		{Query: "select 1", Calls: 0},
	}}

	m, err := MacroMetricsFromPGSS(prev, curr)
	require.NoError(t, err)
	require.Len(t, m, 2)

	h := m[Fingerprint(hot)]
	assert.InDelta(t, 100, h.CallsPerSec, 1e-9)
	assert.InDelta(t, 3000, h.TotalTimeMs, 1e-9)
	assert.InDelta(t, 0.5, h.MeanTimeMs, 1e-9)
	assert.Equal(t, int64(24000), h.SharedBlksHit)
	assert.Equal(t, int64(60), h.SharedBlksRead)
	assert.Equal(t, "IO:DataFileRead", h.TopWaitEvent)
	assert.Equal(t, 1, h.PGSSRank)
	assert.False(t, h.StatsResetDetected)
	assert.Equal(t, 2, m[Fingerprint(cold)].PGSSRank)

	reset := PGSSSnapshot{CapturedAt: t0.Add(2 * time.Minute), Rows: []PGSSRow{{Query: hot, Calls: 60, TotalExecTime: 30}}}
	m, err = MacroMetricsFromPGSS(curr, reset)
	require.NoError(t, err)
	assert.InDelta(t, 1, m[Fingerprint(hot)].CallsPerSec, 1e-9)
	assert.True(t, m[Fingerprint(hot)].StatsResetDetected)

	// After pg_stat_statements_reset(), a busy query can exceed its prior call count while
	// cumulative time or buffer counters remain lower; negative deltas must clamp to 0.
	partialResetPrev := PGSSSnapshot{CapturedAt: t0, Rows: []PGSSRow{
		{Query: hot, Calls: 100, TotalExecTime: 5000, SharedBlksHit: 10000, SharedBlksRead: 500},
		{Query: cold, Calls: 50, TotalExecTime: 200},
	}}
	partialResetCurr := PGSSSnapshot{CapturedAt: t0.Add(time.Minute), Rows: []PGSSRow{
		{Query: hot, Calls: 160, TotalExecTime: 50, SharedBlksHit: 300, SharedBlksRead: 0},
		{Query: cold, Calls: 0, TotalExecTime: 0},
	}}

	m, err = MacroMetricsFromPGSS(partialResetPrev, partialResetCurr)
	require.NoError(t, err)

	hotReset := m[Fingerprint(hot)]
	assert.True(t, hotReset.StatsResetDetected)
	assert.InDelta(t, 1, hotReset.CallsPerSec, 1e-9)
	assert.Equal(t, float64(0), hotReset.TotalTimeMs)
	assert.Equal(t, float64(0), hotReset.MeanTimeMs)
	assert.Equal(t, int64(0), hotReset.SharedBlksHit)
	assert.Equal(t, int64(0), hotReset.SharedBlksRead)

	encoded, err := json.Marshal(hotReset)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"stats_reset_detected":true`)

	coldReset := m[Fingerprint(cold)]
	assert.True(t, coldReset.StatsResetDetected)
	assert.Equal(t, float64(0), coldReset.CallsPerSec)
	assert.Equal(t, float64(0), coldReset.MeanTimeMs)

	_, err = MacroMetricsFromPGSS(curr, prev)
	require.ErrorContains(t, err, "ordered in time")
}

func TestPlanHistory_StoreLinksMonitoringMetrics(t *testing.T) {
	clock := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	store := NewPlanHistoryStore(2, 2, func() time.Time {
		clock = clock.Add(time.Second)
		return clock
	})

	q := "select * from orders where id = 1"
	store.UpdateMetrics(map[string]models.MonitoringMacroMetrics{Fingerprint(q): {CallsPerSec: 100, PGSSRank: 1}})

	plan := json.RawMessage(`[{"Plan": {"Node Type": "Index Scan"}}]`)
	e, err := store.Record(RecordInput{Query: q, BeforePlan: plan, AfterPlan: plan, Label: "pg14->pg18"})
	require.NoError(t, err)
	require.NotNil(t, e.Metrics)
	assert.Equal(t, 1, e.Metrics.PGSSRank)
	assert.Equal(t, "select * from orders where id = ?", e.NormalizedSQL)

	explicit := &models.MonitoringMacroMetrics{CallsPerSec: 5}
	e, err = store.Record(RecordInput{Query: "SELECT * FROM orders WHERE id = 2", AfterPlan: plan, Metrics: explicit})
	require.NoError(t, err)
	assert.InDelta(t, 5, e.Metrics.CallsPerSec, 1e-9)

	_, err = store.Record(RecordInput{Query: "select * from orders where id = 3", AfterPlan: plan})
	require.NoError(t, err)

	list := store.List(HistoryFilter{Query: "select * from orders where id = 99"})
	require.Len(t, list, 2)
	assert.True(t, list[0].CapturedAt.After(list[1].CapturedAt))

	_, err = store.Record(RecordInput{Query: "select 1 from a", AfterPlan: plan})
	require.NoError(t, err)
	_, err = store.Record(RecordInput{Query: "select 1 from b", AfterPlan: plan})
	require.NoError(t, err)
	assert.Empty(t, store.List(HistoryFilter{Fingerprint: e.Fingerprint}))
	assert.Len(t, store.List(HistoryFilter{Limit: 1}), 1)

	_, err = store.Record(RecordInput{Query: "select 1"})
	require.ErrorContains(t, err, "at least one of")
	_, err = store.Record(RecordInput{Query: " ", AfterPlan: plan})
	require.ErrorContains(t, err, "query is required")
	_, err = store.Record(RecordInput{Query: "select 1", AfterPlan: json.RawMessage(`{`)})
	require.ErrorContains(t, err, "valid json")
}

func TestPlanHistory_StoreCapsTotalBytes(t *testing.T) {
	clock := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	store := NewPlanHistoryStore(10, 100, func() time.Time {
		clock = clock.Add(time.Second)
		return clock
	}).WithMaxBytes(300)

	bigPlan := json.RawMessage(`{"plan":"` + strings.Repeat("x", 100) + `"}`)

	for i := 0; i < 6; i++ {
		_, err := store.Record(RecordInput{
			Query:     "select * from t_" + string(rune('a'+i)) + " where id = 1",
			AfterPlan: bigPlan,
		})
		require.NoError(t, err)
		assert.LessOrEqual(t, store.TotalBytes(), 300)
	}

	assert.NotEmpty(t, store.List(HistoryFilter{}))
	assert.Less(t, len(store.List(HistoryFilter{})), 6)

	tooBig := json.RawMessage(`{"plan":"` + strings.Repeat("y", 400) + `"}`)
	_, err := store.Record(RecordInput{Query: "select 1", AfterPlan: tooBig})
	require.ErrorContains(t, err, "exceeds maximum store size")
	assert.LessOrEqual(t, store.TotalBytes(), 300)
}

func TestPlanHistory_StoreIsConcurrencySafe(t *testing.T) {
	store := NewPlanHistoryStore(0, 0, nil)
	plan := json.RawMessage(`{}`)

	var wg sync.WaitGroup

	for i := 0; i < 20; i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			_, _ = store.Record(RecordInput{Query: "select 1 from t", AfterPlan: plan})
			_ = store.List(HistoryFilter{})
		}()
	}

	wg.Wait()
	assert.Len(t, store.List(HistoryFilter{}), 20)
}
