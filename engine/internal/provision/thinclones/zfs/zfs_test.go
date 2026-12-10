package zfs

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/thinclones"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type runnerMock struct {
	cmdOutput string
	err       error
}

func (r runnerMock) Run(string, ...bool) (string, error) {
	return r.cmdOutput, r.err
}

func (r runnerMock) RunStream(_ context.Context, _ string, _ []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
	return streamResult(opts, r.cmdOutput, r.err)
}

// streamResult answers a command that was run without a shell with the given stdout or failure.
func streamResult(opts runners.StreamOptions, out string, err error) (*runners.StreamResult, error) {
	if err != nil {
		return &runners.StreamResult{}, err
	}

	_, _ = io.WriteString(opts.Stdout, out)

	return &runners.StreamResult{}, nil
}

// commandLine renders an argument vector the way the mocks key their outputs.
func commandLine(name string, args []string) string {
	return name + " " + strings.Join(args, " ")
}

type multiRunnerMock struct {
	outputs map[string]string
	errs    map[string]error
}

func (r multiRunnerMock) Run(cmd string, _ ...bool) (string, error) {
	if e, ok := r.errs[cmd]; ok {
		return "", e
	}

	if o, ok := r.outputs[cmd]; ok {
		return o, nil
	}

	return "", nil
}

func (r multiRunnerMock) RunStream(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
	out, err := r.Run(commandLine(name, args))

	return streamResult(opts, out, err)
}

// recordingRunnerMock keeps the properties written by zfs set and answers zfs get from them.
// Any other command is answered from outputs, keyed by its command line.
type recordingRunnerMock struct {
	props   map[string]string
	cmds    []string
	outputs map[string]string
}

func newRecordingRunner() *recordingRunnerMock {
	return &recordingRunnerMock{props: make(map[string]string), outputs: make(map[string]string)}
}

func (r *recordingRunnerMock) Run(cmd string, _ ...bool) (string, error) {
	r.cmds = append(r.cmds, cmd)

	return r.outputs[cmd], nil
}

func (r *recordingRunnerMock) RunStream(_ context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
	cmd := commandLine(name, args)
	r.cmds = append(r.cmds, cmd)

	if out, ok := r.outputs[cmd]; ok {
		return streamResult(opts, out, nil)
	}

	target := args[len(args)-1]

	switch args[0] {
	case "set":
		prop, value, _ := strings.Cut(args[1], "=")
		r.props[target+":"+prop] = value
	case "get":
		return streamResult(opts, r.get(target, args[len(args)-2], slices.Contains(args, "local")), nil)
	}

	return streamResult(opts, "", nil)
}

// get prints the name, property, value and source columns of zfs get for one target.
func (r *recordingRunnerMock) get(target, properties string, localOnly bool) string {
	var b strings.Builder

	for _, prop := range strings.Split(properties, ",") {
		value, ok := r.props[target+":"+prop]

		switch {
		case ok:
			b.WriteString(target + "\t" + prop + "\t" + value + "\tlocal\n")
		case !localOnly:
			b.WriteString(target + "\t" + prop + "\t-\t-\n")
		}
	}

	return b.String()
}

// parseOrigins turns "dataset<TAB>origin" lines into the dataset list that zfs reports for a pool.
func parseOrigins(t *testing.T, out string) []datasetOrigin {
	t.Helper()

	var origins []datasetOrigin

	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}

		dataset, origin, found := strings.Cut(line, "\t")
		require.True(t, found, line)

		origins = append(origins, datasetOrigin{dataset: dataset, origin: origin})
	}

	return origins
}

func TestListClones(t *testing.T) {
	const (
		poolName          = "datastore"
		preSnapshotSuffix = "_pre"
	)

	testCases := []struct {
		caseName   string
		cmdOutput  string
		cloneNames []string
	}{
		{
			caseName:   "empty output",
			cloneNames: []string{},
		},
		{
			caseName: "single clone",
			cmdOutput: `datastore/branch/main/clone_pre_20200831030000
datastore/branch/main/cls19p20l4rc73bc2v9g/r0
`,
			cloneNames: []string{
				"cls19p20l4rc73bc2v9g",
			},
		},
		{
			caseName: "multiple clones",
			cmdOutput: `datastore/branch/main/clone_pre_20200831030000
datastore/branch/main/cls19p20l4rc73bc2v9g/r0
datastore/branch/main/cls184a0l4rc73bc2v90/r0
`,
			cloneNames: []string{
				"cls19p20l4rc73bc2v9g",
				"cls184a0l4rc73bc2v90",
			},
		},
		{
			caseName: "clone duplicate",
			cmdOutput: `datastore/branch/main/clone_pre_20200831030000
datastore/branch/main/cls19p20l4rc73bc2v9g/r0
datastore/branch/main/cls19p20l4rc73bc2v9g/r1
`,
			cloneNames: []string{
				"cls19p20l4rc73bc2v9g",
			},
		},
		{
			caseName: "different pool",
			cmdOutput: `datastore/branch/main/clone_pre_20200831030000
dblab_pool/branch/main/cls19p20l4rc73bc2v9g/r0
datastore/branch/main/cls184a0l4rc73bc2v90/r0
`,
			cloneNames: []string{
				"cls184a0l4rc73bc2v90",
			},
		},
		{
			caseName: "no matched clone",
			cmdOutput: `datastore/branch/main/clone_pre_20200831030000
dblab_pool/branch/main/cls19p20l4rc73bc2v9g/r0
`,
			cloneNames: []string{},
		},
	}

	for _, testCase := range testCases {
		m := NewFSManager(runnerMock{cmdOutput: testCase.cmdOutput},
			Config{Pool: resources.NewPool(poolName), PreSnapshotSuffix: preSnapshotSuffix})

		listClones, err := m.ListClonesNames()

		require.NoError(t, err, testCase.caseName)
		assert.Equal(t, testCase.cloneNames, listClones, testCase.caseName)
	}
}

func TestListCloneDatasets(t *testing.T) {
	m := NewFSManager(runnerMock{
		cmdOutput: `datastore
datastore/branch
datastore/branch/main
datastore/branch/main/clone_pre_20200831030000
datastore/branch/main/clone_pre_20200831030000/r0
datastore/branch/main/cls19p20l4rc73bc2v9g
datastore/branch/main/cls19p20l4rc73bc2v9g/r0
datastore/branch/main/cls19p20l4rc73bc2v9g/r1
datastore/branch/dev/cls184a0l4rc73bc2v90/r3
datastore/branch/dev/broken/rev
datastore/branch/dev/broken/x1
dblab_pool/branch/main/cls19p20l4rc73bc2v9g/r0
`,
	}, Config{Pool: resources.NewPool("datastore"), PreSnapshotSuffix: "_pre"})

	datasets, err := m.ListCloneDatasets()
	require.NoError(t, err)

	assert.Equal(t, []thinclones.CloneDataset{
		{Branch: "main", Name: "cls19p20l4rc73bc2v9g", Revision: 0},
		{Branch: "main", Name: "cls19p20l4rc73bc2v9g", Revision: 1},
		{Branch: "dev", Name: "cls184a0l4rc73bc2v90", Revision: 3},
	}, datasets)
}

func TestFailedListClones(t *testing.T) {
	m := NewFSManager(runnerMock{err: errors.New("runner error")}, Config{})

	cloneNames, err := m.ListClonesNames()

	assert.Nil(t, cloneNames)
	assert.EqualError(t, err, "failed to list clones: zfs list failed: runner error")
}

func TestBusySnapshotList(t *testing.T) {
	m := Manager{config: Config{Pool: &resources.Pool{Name: "test_dblab_pool"}, PreSnapshotSuffix: "_pre"}}

	testCases := []struct {
		name     string
		output   string
		expected []string
	}{
		{name: "empty output", output: "", expected: []string{}},
		{
			name: "datasets without origins",
			output: `test_dblab_pool	-
test_dblab_pool/branch	-
test_dblab_pool/branch/main	-
`,
			expected: []string{},
		},
		{
			name: "unused pre-snapshot chain",
			output: `test_dblab_pool	-
test_dblab_pool/branch	-
test_dblab_pool/branch/main	-
test_dblab_pool/branch/main/clone_pre_20250101000000	-
test_dblab_pool/branch/main/clone_pre_20250101000000/r0	test_dblab_pool@snapshot_20250101000000_pre
`,
			expected: []string{},
		},
		{
			name: "unused legacy pre-snapshot chain",
			output: `test_dblab_pool	-
test_dblab_pool/clone_pre_20210729130000	test_dblab_pool@snapshot_20210729130000_pre
`,
			expected: []string{},
		},
		{
			name: "legacy pre-snapshot chain with a clone",
			output: `test_dblab_pool	-
test_dblab_pool/clone_pre_20210729130000	test_dblab_pool@snapshot_20210729130000_pre
test_dblab_pool/clone_pre_20210730130000	test_dblab_pool@snapshot_20210730130000_pre
test_dblab_pool/dblab_clone_6000	test_dblab_pool/clone_pre_20210729130000@snapshot_20210729130000
`,
			expected: []string{
				"test_dblab_pool/clone_pre_20210729130000@snapshot_20210729130000",
				"test_dblab_pool@snapshot_20210729130000_pre",
			},
		},
		{
			name: "pre-snapshot chains with a clone and a branch",
			output: `test_dblab_pool	-
test_dblab_pool/branch	-
test_dblab_pool/branch/main	-
test_dblab_pool/branch/main/clone_pre_20250101000000	-
test_dblab_pool/branch/main/clone_pre_20250101000000/r0	test_dblab_pool@snapshot_20250101000000_pre
test_dblab_pool/branch/main/clone_pre_20250102000000	-
test_dblab_pool/branch/main/clone_pre_20250102000000/r0	test_dblab_pool@snapshot_20250102000000_pre
test_dblab_pool/branch/main/clone_pre_20250103000000	-
test_dblab_pool/branch/main/clone_pre_20250103000000/r0	test_dblab_pool@snapshot_20250103000000_pre
test_dblab_pool/branch/main/c1	-
test_dblab_pool/branch/main/c1/r0	test_dblab_pool/branch/main/clone_pre_20250101000000/r0@snapshot_20250101000000
test_dblab_pool/branch/b1	test_dblab_pool/branch/main/clone_pre_20250102000000/r0@snapshot_20250102000000
test_dblab_pool/branch/b1/c2	-
test_dblab_pool/branch/b1/c2/r0	test_dblab_pool/branch/b1@20250102010000
`,
			expected: []string{
				"test_dblab_pool/branch/main/clone_pre_20250101000000/r0@snapshot_20250101000000",
				"test_dblab_pool@snapshot_20250101000000_pre",
				"test_dblab_pool/branch/main/clone_pre_20250102000000/r0@snapshot_20250102000000",
				"test_dblab_pool@snapshot_20250102000000_pre",
				"test_dblab_pool/branch/b1@20250102010000",
			},
		},
		{
			name: "pre-snapshot chain with a clone, a branch and its clones",
			output: `test_dblab_pool	-
test_dblab_pool/branch	-
test_dblab_pool/branch/main	-
test_dblab_pool/branch/main/clone_pre_20250403061908	-
test_dblab_pool/branch/main/clone_pre_20250403061908/r0	test_dblab_pool@snapshot_20250403061908_pre
test_dblab_pool/branch/main/clone_pre_20250403085500	-
test_dblab_pool/branch/main/clone_pre_20250403085500/r0	test_dblab_pool@snapshot_20250403085500_pre
test_dblab_pool/branch/main/clone_pre_20250403090000	-
test_dblab_pool/branch/main/clone_pre_20250403090000/r0	test_dblab_pool@snapshot_20250403090000_pre
test_dblab_pool/branch/main/clone_pre_20250403090500	-
test_dblab_pool/branch/main/clone_pre_20250403090500/r0	test_dblab_pool@snapshot_20250403090500_pre
test_dblab_pool/branch/main/cvn2j50n9i6s73as3k9g	-
test_dblab_pool/branch/main/cvn2j50n9i6s73as3k9g/r0	test_dblab_pool/branch/main/clone_pre_20250403061908/r0@snapshot_20250403061908
test_dblab_pool/branch/main/cvn2kdon9i6s73as3ka0	-
test_dblab_pool/branch/main/cvn2kdon9i6s73as3ka0/r0	test_dblab_pool/branch/new001@20250403062641
test_dblab_pool/branch/new001	test_dblab_pool/branch/main/cvn2j50n9i6s73as3k9g/r0@20250403062503
test_dblab_pool/branch/new001/cvn4n38n9i6s73as3kag	-
test_dblab_pool/branch/new001/cvn4n38n9i6s73as3kag/r0	test_dblab_pool/branch/new001@20250403062641
`,
			expected: []string{
				"test_dblab_pool/branch/main/clone_pre_20250403061908/r0@snapshot_20250403061908",
				"test_dblab_pool@snapshot_20250403061908_pre",
				"test_dblab_pool/branch/new001@20250403062641",
				"test_dblab_pool/branch/main/cvn2j50n9i6s73as3k9g/r0@20250403062503",
			},
		},
		{
			name: "clone from an older main snapshot",
			output: `test_dblab_pool	-
test_dblab_pool/branch	-
test_dblab_pool/branch/main	-
test_dblab_pool/branch/main/c1	-
test_dblab_pool/branch/main/c1/r0	test_dblab_pool@snapshot_20250101000000
`,
			expected: []string{"test_dblab_pool@snapshot_20250101000000"},
		},
		{
			name: "two-level branch chain",
			output: `test_dblab_pool	-
test_dblab_pool/branch	-
test_dblab_pool/branch/main	-
test_dblab_pool/branch/b1	test_dblab_pool@snapshot_20250101000000
test_dblab_pool/branch/b1/c1	-
test_dblab_pool/branch/b1/c1/r0	test_dblab_pool/branch/b1@20250101010000
test_dblab_pool/branch/b1/c2	-
test_dblab_pool/branch/b1/c2/r0	test_dblab_pool/branch/b1/c1/r0@20250101020000
`,
			expected: []string{
				"test_dblab_pool/branch/b1@20250101010000",
				"test_dblab_pool/branch/b1/c1/r0@20250101020000",
				"test_dblab_pool@snapshot_20250101000000",
			},
		},
		{
			name: "user clone whose ID starts with clone_pre_",
			output: `test_dblab_pool	-
test_dblab_pool/branch	-
test_dblab_pool/branch/main	-
test_dblab_pool/branch/main/clone_pre_20250101000000	-
test_dblab_pool/branch/main/clone_pre_20250101000000/r0	test_dblab_pool@snapshot_20250101000000_pre
test_dblab_pool/branch/main/clone_pre_x	-
test_dblab_pool/branch/main/clone_pre_x/r0	test_dblab_pool@snapshot_20250102000000
`,
			expected: []string{"test_dblab_pool@snapshot_20250102000000"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.ElementsMatch(t, tc.expected, m.getBusySnapshotList(parseOrigins(t, tc.output)))
		})
	}
}

func TestSelectExpiredSnapshots(t *testing.T) {
	const (
		oldest = "pool@snapshot_20250101000000_pre"
		older  = "pool@snapshot_20250102000000_pre"
		newer  = "pool@snapshot_20250103000000_pre"
		newest = "pool@snapshot_20250104000000_pre"
	)

	physical := []string{oldest, older, newer, newest}

	tests := []struct {
		name string
		req  retentionRequest
		want []string
	}{
		{name: "keeps the newest snapshots within the limit", req: retentionRequest{snapshots: physical, limit: 2, physical: true}, want: []string{oldest, older}},
		{name: "limit above the number of snapshots keeps all", req: retentionRequest{snapshots: physical, limit: 5, physical: true}},
		{name: "limit equal to the number of snapshots keeps all", req: retentionRequest{snapshots: physical, limit: 4, physical: true}},
		{name: "zero limit expires every candidate", req: retentionRequest{snapshots: physical, physical: true}, want: physical},
		{name: "negative limit expires nothing", req: retentionRequest{snapshots: physical, limit: -1, physical: true}},
		{name: "no snapshots", req: retentionRequest{limit: 1}},
		{name: "busy snapshot survives and does not shift the window", req: retentionRequest{
			snapshots: physical, limit: 1, physical: true, busy: []string{older},
		}, want: []string{oldest, newer}},
		{name: "busy name protects every snapshot that contains it", req: retentionRequest{
			snapshots: []string{"pool@snapshot_1", "pool@snapshot_1_pre", "pool@snapshot_2", "pool@snapshot_3"}, limit: 1, busy: []string{"pool@snapshot_1"},
		}, want: []string{"pool@snapshot_2"}},
		{name: "empty busy name protects nothing", req: retentionRequest{snapshots: physical, limit: 3, physical: true, busy: []string{""}}, want: []string{oldest}},
		{name: "physical mode ignores snapshots without the suffix", req: retentionRequest{
			snapshots: []string{"pool@snapshot_1", oldest, "pool@snapshot_2", older, newer}, limit: 1, physical: true,
		}, want: []string{oldest, older}},
		{name: "logical mode counts every pool snapshot", req: retentionRequest{
			snapshots: []string{"pool@snapshot_1", oldest, "pool@snapshot_2"}, limit: 1,
		}, want: []string{"pool@snapshot_1", oldest}},
		{name: "clone snapshots and checkpoints are not candidates and do not use the limit", req: retentionRequest{
			snapshots: []string{
				"pool@snapshot_1", "pool/branch/main/clone_pre_1/r0@snapshot_1", "pool/branch/main/c1/r0@cp_before",
				"pool@snapshot_2", "pool/branch/main/myclone/r0@20250101", "pool/branch/main/c1/r0@cp_after",
			},
			limit: 1,
		}, want: []string{"pool@snapshot_1"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, selectExpiredSnapshots(tc.req))
		})
	}
}

func TestCleanupSnapshots(t *testing.T) {
	const (
		originsCmd    = "zfs list -H -p -r -o name,origin pool"
		branchesCmd   = "zfs list -H -p -r -t snapshot -o dle:branch,name pool"
		protectionCmd = "zfs get -H -p -o name,property,value,source -r -t snapshot -s local dle:protected_till,dle:delete_at pool"
		snapshotsCmd  = "zfs list -H -p -r -t snapshot -s dblab:datastateat -s creation -o name pool"
	)

	newRunner := func() *recordingRunnerMock {
		runner := newRecordingRunner()
		runner.outputs[originsCmd] = "pool\t-\npool/branch\t-\npool/branch/main\t-\npool/branch/main/orphan\t-\n"
		runner.outputs[branchesCmd] = "-\tpool@snapshot_1\n-\tpool@snapshot_2\nmain\tpool@snapshot_5\n"
		runner.outputs[protectionCmd] = "pool@snapshot_2\tdle:protected_till\tforever\tlocal\n"
		runner.outputs[snapshotsCmd] = "pool@snapshot_1\npool@snapshot_2\npool/branch/main/c1/r0@cp_a\npool@snapshot_3\n" +
			"pool@snapshot_4\npool@snapshot_5\n"

		return runner
	}

	destroyCmds := func(runner *recordingRunnerMock) []string {
		var cmds []string

		for _, cmd := range runner.cmds {
			if strings.HasPrefix(cmd, "zfs destroy ") {
				cmds = append(cmds, cmd)
			}
		}

		return cmds
	}

	t.Run("destroys expired snapshots without a shell and sweeps empty clone datasets", func(t *testing.T) {
		runner := newRunner()
		m := NewFSManager(runner, Config{Pool: resources.NewPool("pool"), PreSnapshotSuffix: "_pre"})

		destroyed, err := m.CleanupSnapshots(2, models.Logical)
		require.NoError(t, err)

		assert.Equal(t, []string{"pool@snapshot_1", "pool@snapshot_3"}, destroyed)
		assert.Equal(t, []string{
			"zfs destroy -R pool@snapshot_1", "zfs destroy -R pool@snapshot_3", "zfs destroy -R pool/branch/main/orphan",
		}, destroyCmds(runner))

		for _, cmd := range runner.cmds {
			assert.NotContains(t, cmd, "|", "cleanup must not build a shell pipeline")
		}
	})

	t.Run("keeps every snapshot on the origin chain of a two-level branch", func(t *testing.T) {
		runner := newRecordingRunner()
		runner.outputs[originsCmd] = "pool\t-\npool/branch\t-\npool/branch/main\t-\npool/branch/b1\tpool@snapshot_1\n" +
			"pool/branch/b1/c1\t-\npool/branch/b1/c1/r0\tpool/branch/b1@20250101010000\n" +
			"pool/branch/b1/c2\t-\npool/branch/b1/c2/r0\tpool/branch/b1/c1/r0@20250101020000\n"
		runner.outputs[branchesCmd] = "-\tpool@snapshot_1\n-\tpool@snapshot_2\nmain\tpool@snapshot_3\n" +
			"b1\tpool/branch/b1/c2/r0@20250101030000\n"
		runner.outputs[snapshotsCmd] = "pool@snapshot_1\npool/branch/b1@20250101010000\npool/branch/b1/c1/r0@20250101020000\n" +
			"pool/branch/b1/c2/r0@20250101030000\npool@snapshot_2\npool@snapshot_3\n"
		runner.props["pool/branch/b1/c2/r0:origin"] = "pool/branch/b1/c1/r0@20250101020000"

		m := NewFSManager(runner, Config{Pool: resources.NewPool("pool"), PreSnapshotSuffix: "_pre"})

		destroyed, err := m.CleanupSnapshots(1, models.Logical)
		require.NoError(t, err)

		assert.Equal(t, []string{"pool@snapshot_2"}, destroyed)
		assert.NotContains(t, destroyed, "pool/branch/b1@20250101010000")
	})

	t.Run("a failed listing destroys nothing", func(t *testing.T) {
		for _, failing := range []string{originsCmd, branchesCmd, protectionCmd, snapshotsCmd} {
			runner := newRunner()
			delete(runner.outputs, failing)

			m := NewFSManager(failingRunner{recordingRunnerMock: runner, failOn: failing}, Config{Pool: resources.NewPool("pool")})

			_, err := m.CleanupSnapshots(0, models.Logical)
			require.Error(t, err, failing)
			assert.Empty(t, destroyCmds(runner), failing)
		}
	})

	t.Run("a failed destroy does not stop the rest and is reported", func(t *testing.T) {
		runner := newRunner()
		m := NewFSManager(failingRunner{recordingRunnerMock: runner, failOn: "zfs destroy -R pool@snapshot_1"},
			Config{Pool: resources.NewPool("pool")})

		destroyed, err := m.CleanupSnapshots(2, models.Logical)
		require.Error(t, err)
		assert.Equal(t, []string{"pool@snapshot_3"}, destroyed)
	})
}

// failingRunner fails one command line with stderr and passes the rest to the recording runner.
type failingRunner struct {
	*recordingRunnerMock
	failOn string
	stderr string
}

func (r failingRunner) RunStream(ctx context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
	if commandLine(name, args) == r.failOn {
		return &runners.StreamResult{Stderr: r.stderr}, errors.New("exit status 1")
	}

	return r.recordingRunnerMock.RunStream(ctx, name, args, opts)
}

// settlingRunner answers the first command from the outputs it was given and every later one from settled,
// as a zfs whose state another process changes between two reads.
type settlingRunner struct {
	*recordingRunnerMock
	settled map[string]string
}

func (r settlingRunner) RunStream(ctx context.Context, name string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
	res, err := r.recordingRunnerMock.RunStream(ctx, name, args, opts)
	r.outputs = r.settled

	return res, err
}

func TestCloneAndSnapshotCommands(t *testing.T) {
	const (
		cloneRevision = "pool/branch/main/c1/r0"
		existsCmd     = "zfs list -H -p -o name " + cloneRevision
		missing       = "cannot open '" + cloneRevision + "': dataset does not exist"
	)

	config := Config{Pool: resources.NewPool("pool"), PreSnapshotSuffix: "_pre", OSUsername: "dblab"}

	t.Run("clone is created with its mount point, then ownership is fixed", func(t *testing.T) {
		runner := newRecordingRunner()
		m := NewFSManager(failingRunner{recordingRunnerMock: runner, failOn: existsCmd, stderr: missing}, config)

		require.NoError(t, m.CreateClone("main", "c1", "pool@snapshot_1", 0))

		cloneCmd := "zfs clone -p -o mountpoint=" + m.Pool().CloneLocation("main", "c1", 0) + " pool@snapshot_1 " + cloneRevision
		require.Len(t, runner.cmds, 2)
		assert.Equal(t, cloneCmd, runner.cmds[0])
		assert.True(t, strings.HasPrefix(runner.cmds[1], "bash -c 'if "), runner.cmds[1])
		assert.Contains(t, runner.cmds[1], "chown")
	})

	t.Run("existing clone at the default revision is refused", func(t *testing.T) {
		runner := newRecordingRunner()
		runner.outputs[existsCmd] = cloneRevision + "\n"
		m := NewFSManager(runner, config)

		require.Error(t, m.CreateClone("main", "c1", "pool@snapshot_1", 0))
		assert.Equal(t, []string{existsCmd}, runner.cmds)
	})

	t.Run("failed existence check is not read as a missing clone", func(t *testing.T) {
		runner := newRecordingRunner()
		m := NewFSManager(failingRunner{recordingRunnerMock: runner, failOn: existsCmd, stderr: "permission denied"}, config)

		require.Error(t, m.CreateClone("main", "c1", "pool@snapshot_1", 0))
		assert.Empty(t, runner.cmds)
	})

	t.Run("IsReceivedSnapshot reads dle:received property", func(t *testing.T) {
		const getCmd = "zfs get -H -p -o name,property,value,source dle:received pool/dataset_1@snap_1"

		runner := newRecordingRunner()
		runner.outputs[getCmd] = "pool/dataset_1@snap_1\tdle:received\ttrue\tlocal\n"
		m := NewFSManager(runner, config)

		got, err := m.IsReceivedSnapshot("pool/dataset_1@snap_1")
		require.NoError(t, err)
		assert.True(t, got)

		runnerUnset := newRecordingRunner()
		runnerUnset.outputs[getCmd] = "pool/dataset_1@snap_1\tdle:received\t-\t-\n"
		mUnset := NewFSManager(runnerUnset, config)

		got, err = mUnset.IsReceivedSnapshot("pool/dataset_1@snap_1")
		require.NoError(t, err)
		assert.False(t, got)

		mMissing := NewFSManager(
			failingRunner{recordingRunnerMock: newRecordingRunner(), failOn: getCmd, stderr: "cannot open 'pool/dataset_1@snap_1': dataset does not exist"},
			config,
		)
		got, err = mMissing.IsReceivedSnapshot("pool/dataset_1@snap_1")
		require.NoError(t, err)
		assert.False(t, got)

		mErr := NewFSManager(
			failingRunner{recordingRunnerMock: newRecordingRunner(), failOn: getCmd, stderr: "permission denied"},
			config,
		)
		_, err = mErr.IsReceivedSnapshot("pool/dataset_1@snap_1")
		require.Error(t, err)
	})

	t.Run("IsReceivedSnapshot counts a snapshot above a pending receive of its dataset", func(t *testing.T) {
		const (
			snapshot     = "pool/dataset_1@snap_1"
			getPrefix    = "zfs get -H -p -o name,property,value,source "
			receivedCmd  = getPrefix + "dle:received " + snapshot
			createTXGCmd = getPrefix + "createtxg " + snapshot
			pendingCmd   = getPrefix + "-s local dle:receive_pending pool/dataset_1"
			anySourceCmd = getPrefix + "dle:receive_pending pool/dataset_1"
			pendingRow   = "pool/dataset_1\tdle:receive_pending\t10\tlocal\n"
			inheritedRow = "pool/dataset_1\tdle:receive_pending\t0\tinherited from pool\n"
			markedRow    = snapshot + "\tdle:received\ttrue\tlocal\n"
		)

		createdAt := func(txg string) string { return snapshot + "\tcreatetxg\t" + txg + "\t-\n" }

		testCases := []struct {
			name    string
			outputs map[string]string
			want    bool
			wantErr bool
		}{
			{name: "unmarked snapshot above the pending value", outputs: map[string]string{pendingCmd: pendingRow, createTXGCmd: createdAt("11")}, want: true},
			{name: "unmarked snapshot at the pending value", outputs: map[string]string{pendingCmd: pendingRow, createTXGCmd: createdAt("10")}},
			{name: "unmarked snapshot below the pending value", outputs: map[string]string{pendingCmd: pendingRow, createTXGCmd: createdAt("9")}},
			{name: "marked snapshot below the pending value",
				outputs: map[string]string{pendingCmd: pendingRow, createTXGCmd: createdAt("9"), receivedCmd: markedRow}, want: true},
			{name: "pending value inherited from a parent", outputs: map[string]string{anySourceCmd: inheritedRow, createTXGCmd: createdAt("11")}},
			{name: "pending value that is not a number", wantErr: true,
				outputs: map[string]string{pendingCmd: "pool/dataset_1\tdle:receive_pending\tsoon\tlocal\n", createTXGCmd: createdAt("11")}},
			{name: "createtxg that is not a number", outputs: map[string]string{pendingCmd: pendingRow, createTXGCmd: createdAt("-")}, wantErr: true},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				runner := newRecordingRunner()
				runner.outputs = tc.outputs

				got, err := NewFSManager(runner, config).IsReceivedSnapshot(snapshot)
				if tc.wantErr {
					require.Error(t, err)
					return
				}

				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
			})
		}

		failing := failingRunner{recordingRunnerMock: newRecordingRunner(), failOn: pendingCmd, stderr: "permission denied"}
		_, err := NewFSManager(failing, config).IsReceivedSnapshot(snapshot)
		require.Error(t, err)

		t.Run("a marking that finishes between the two reads", func(t *testing.T) {
			runner := newRecordingRunner()
			runner.outputs = map[string]string{pendingCmd: pendingRow, createTXGCmd: createdAt("11")}
			settling := settlingRunner{recordingRunnerMock: runner, settled: map[string]string{receivedCmd: markedRow, createTXGCmd: createdAt("11")}}

			got, err := NewFSManager(settling, config).IsReceivedSnapshot(snapshot)
			require.NoError(t, err)
			assert.True(t, got)
			assert.Equal(t, pendingCmd, runner.cmds[0])
		})
	})

	t.Run("SnapshotBranch hands dle:received of the origin to the branch snapshot", func(t *testing.T) {
		const (
			origin   = "pool/dataset_1@snap_1"
			branch   = "pool/branch/feature@20260101000000"
			getCmd   = "zfs get -H -p -o name,property,value,source dle:received " + origin
			plainCmd = "zfs snapshot " + branch
		)

		testCases := []struct {
			name  string
			value string
			want  string
		}{
			{name: "received origin", value: "true\tlocal", want: "zfs snapshot -o dle:received=true " + branch},
			{name: "local origin", value: "-\t-", want: plainCmd},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				runner := newRecordingRunner()
				runner.outputs[getCmd] = origin + "\tdle:received\t" + tc.value + "\n"

				require.NoError(t, NewFSManager(runner, config).SnapshotBranch(branch, origin))
				assert.Equal(t, tc.want, runner.cmds[len(runner.cmds)-1])
			})
		}

		runner := newRecordingRunner()
		failing := failingRunner{recordingRunnerMock: runner, failOn: getCmd, stderr: "permission denied"}

		require.Error(t, NewFSManager(failing, config).SnapshotBranch(branch, origin))
		assert.NotContains(t, runner.cmds, plainCmd, "no snapshot is taken when the origin cannot be checked")
	})

	t.Run("missing clone is not destroyed", func(t *testing.T) {
		runner := newRecordingRunner()
		m := NewFSManager(failingRunner{recordingRunnerMock: runner, failOn: existsCmd, stderr: missing}, config)

		require.NoError(t, m.DestroyClone("main", "c1", 0))
		assert.Empty(t, runner.cmds)
	})

	t.Run("last revision destroys the whole clone dataset", func(t *testing.T) {
		runner := newRecordingRunner()
		runner.outputs[existsCmd] = cloneRevision + "\n"
		runner.outputs["zfs list -H -p -r -o origin pool/branch/main/c1"] = "-\npool@snapshot_1\n"
		m := NewFSManager(runner, config)

		require.NoError(t, m.DestroyClone("main", "c1", 0))
		assert.Equal(t, "zfs destroy -r pool/branch/main/c1", runner.cmds[len(runner.cmds)-1])
	})

	t.Run("failed origins listing does not destroy the clone dataset", func(t *testing.T) {
		const originsCmd = "zfs list -H -p -r -o origin pool/branch/main/c1"

		runner := newRecordingRunner()
		runner.outputs[existsCmd] = cloneRevision + "\n"
		m := NewFSManager(failingRunner{recordingRunnerMock: runner, failOn: originsCmd, stderr: "permission denied"}, config)

		require.Error(t, m.DestroyClone("main", "c1", 0))
		assert.Equal(t, []string{existsCmd}, runner.cmds)
	})

	t.Run("origins of a missing dataset are empty, any other failure is an error", func(t *testing.T) {
		const originsCmd = "zfs list -H -p -r -o origin pool/branch/main/c1"

		notFound := failingRunner{recordingRunnerMock: newRecordingRunner(), failOn: originsCmd, stderr: "cannot open 'pool/branch/main/c1': dataset does not exist"}

		origins, err := NewFSManager(notFound, config).GetDatasetOrigins("pool/branch/main/c1")
		require.NoError(t, err)
		assert.Empty(t, origins)

		denied := failingRunner{recordingRunnerMock: newRecordingRunner(), failOn: originsCmd, stderr: "permission denied"}

		_, err = NewFSManager(denied, config).GetDatasetOrigins("pool/branch/main/c1")
		assert.Error(t, err)
	})

	t.Run("snapshot is created together with its data state properties", func(t *testing.T) {
		runner := newRecordingRunner()
		m := NewFSManager(runner, config)

		name, err := m.CreateSnapshot("", "20250101000000_pre")
		require.NoError(t, err)
		assert.Equal(t, "pool@snapshot_20250101000000_pre", name)
		assert.Contains(t, runner.cmds, "zfs snapshot -o dblab:datastateat=20250101000000 pool@snapshot_20250101000000_pre")

		for _, cmd := range runner.cmds {
			assert.False(t, strings.HasPrefix(cmd, "zfs set "), cmd)
		}
	})

	t.Run("snapshot destroy takes dependents only when forced", func(t *testing.T) {
		runner := newRecordingRunner()
		m := NewFSManager(runner, config)

		require.NoError(t, m.DestroySnapshot("pool@snapshot_1", thinclones.DestroyOptions{}))
		require.NoError(t, m.DestroySnapshot("pool@snapshot_2", thinclones.DestroyOptions{Force: true}))
		assert.Contains(t, runner.cmds, "zfs destroy pool@snapshot_1")
		assert.Contains(t, runner.cmds, "zfs destroy -R pool@snapshot_2")
	})

	t.Run("active datasets are the pool snapshots that contain the dataset name", func(t *testing.T) {
		runner := newRecordingRunner()
		runner.outputs["zfs list -H -p -r -t snapshot -o name pool"] = "pool@snapshot_1\n" + cloneRevision + "@20250101\n"
		m := NewFSManager(runner, config)

		active, err := m.GetActiveDatasets(cloneRevision)
		require.NoError(t, err)
		assert.Equal(t, []string{cloneRevision + "@20250101"}, active)
	})

	t.Run("failed snapshot listing is not read as no active datasets", func(t *testing.T) {
		runner := newRecordingRunner()
		failing := failingRunner{recordingRunnerMock: runner, failOn: "zfs list -H -p -r -t snapshot -o name pool", stderr: "permission denied"}

		_, err := NewFSManager(failing, config).GetActiveDatasets(cloneRevision)
		assert.Error(t, err)
	})
}

func TestReviewParentProperty(t *testing.T) {
	const (
		parent   = "pool@snapshot_1"
		snapshot = "pool@snapshot_2"
		clearCmd = "zfs set dle:parent=- " + snapshot
	)

	parentCmd := "zfs list -H -p -t snapshot -o " + strings.Join(repoColumns, ",") + " " + parent

	tests := []struct {
		name      string
		stderr    string
		wantClear bool
	}{
		{name: "missing parent clears the property", stderr: "cannot open '" + parent + "': dataset does not exist", wantClear: true},
		{name: "any other failure keeps the property", stderr: "cannot open '" + parent + "': permission denied"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := newRecordingRunner()
			runner.props[snapshot+":dle:parent"] = parent
			m := NewFSManager(failingRunner{recordingRunnerMock: runner, failOn: parentCmd, stderr: tc.stderr}, Config{Pool: resources.NewPool("pool")})

			m.reviewParentProperty(snapshot)

			assert.Equal(t, tc.wantClear, slices.Contains(runner.cmds, clearCmd), runner.cmds)
		})
	}

	t.Run("existing parent keeps the property", func(t *testing.T) {
		runner := newRecordingRunner()
		runner.props[snapshot+":dle:parent"] = parent
		runner.outputs[parentCmd] = parent + strings.Repeat("\t-", len(repoColumns)-1) + "\n"

		NewFSManager(runner, Config{Pool: resources.NewPool("pool")}).reviewParentProperty(snapshot)

		assert.NotContains(t, runner.cmds, clearCmd)
	})
}

func TestPoolMappings(t *testing.T) {
	const mountDir = "/var/lib/postgresql/pools"

	out := "pgclusters\t/var/lib/postgresql/pools\n" +
		"pgclusters/dblab\t/var/lib/postgresql/pools/dblab\n" +
		"pgclusters/pgcluster1\t/var/lib/postgresql/pools/pgcluster1\n" +
		"pgclusters/pgcluster5\t/var/lib/postgresql/pools/pgcluster5/data\n" +
		"datastore\t/var/lib/postgresql/pools/datastore\n" +
		"datastore/clone_pre_20210729130000\t/var/lib/postgresql/pools/datastore/clones/clone_pre_20210729130000\n" +
		"datastore/dblab_clone_6000\t/var/lib/postgresql/pools/datastore/clones/dblab_clone_6000\n" +
		"shadow_pre\t/var/lib/postgresql/pools/shadow\n" +
		"spaced\t/var/lib/postgresql/pools/my pool\n" +
		"poolnext\t/var/lib/postgresql/pools/pool5\n"

	t.Run("maps first-level mount directories to pool names", func(t *testing.T) {
		poolMappings, err := PoolMappings(runnerMock{cmdOutput: out}, mountDir, "_pre")
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"dblab": "pgclusters/dblab", "pgcluster1": "pgclusters/pgcluster1", "datastore": "datastore", "my pool": "spaced", "pool5": "poolnext",
		}, poolMappings)
	})

	t.Run("a failed listing is an error", func(t *testing.T) {
		_, err := PoolMappings(runnerMock{err: errors.New("runner error")}, mountDir, "_pre")
		assert.Error(t, err)
	})
}

func TestBuildingCommands(t *testing.T) {
	t.Run("chown clone command", func(t *testing.T) {
		command := chownCloneCommand("/mnt/pool/branch/main/c1/r0/data", "/mnt/pool/branch/main/c1/r0", "dblab")
		require.Equal(t, "if [ \"$(stat -c '%u' '/mnt/pool/branch/main/c1/r0/data' 2>/dev/null)\" = "+
			"\"$(id -u 'dblab' 2>/dev/null || echo nouid)\" ]; then chown 'dblab' '/mnt/pool/branch/main/c1/r0'; "+
			"else chown -R 'dblab' '/mnt/pool/branch/main/c1/r0'; fi", command)
	})

	t.Run("ensure ownership command", func(t *testing.T) {
		command := ensureOwnershipCommand("/mnt/pool/data", "dblab")
		require.Equal(t, "if ! [ \"$(stat -c '%u' '/mnt/pool/data' 2>/dev/null)\" = "+
			"\"$(id -u 'dblab' 2>/dev/null || echo nouid)\" ]; then chown -R 'dblab' '/mnt/pool/data'; fi", command)
	})

	t.Run("ownership commands stay valid shell behind a sudo prefix", func(t *testing.T) {
		const sudoPrefix = "sudo --non-interactive "

		scripts := []string{
			chownCloneCommand("/mnt/pool/branch/main/c1/r0/data", "/mnt/pool/branch/main/c1/r0", "dblab"),
			ensureOwnershipCommand("/mnt/pool/it's data", "dblab"),
		}

		for _, script := range scripts {
			require.Error(t, exec.Command("bash", "-n", "-c", sudoPrefix+script).Run(), "a bare if statement cannot follow sudo")
			require.NoError(t, exec.Command("bash", "-n", "-c", sudoPrefix+shellCommand(script)).Run(), script)
		}
	})
}

func TestEnsureDataOwnership(t *testing.T) {
	t.Run("skips chown when OS user is root to preserve postgres PGDATA ownership", func(t *testing.T) {
		runner := newRecordingRunner()
		m := NewFSManager(runner, Config{Pool: resources.NewPool("pool"), OSUsername: "root"})

		require.NoError(t, m.EnsureDataOwnership(t.TempDir()))
		assert.Empty(t, runner.cmds)
	})

	t.Run("skips chown when OS user is empty", func(t *testing.T) {
		runner := newRecordingRunner()
		m := NewFSManager(runner, Config{Pool: resources.NewPool("pool"), OSUsername: ""})

		require.NoError(t, m.EnsureDataOwnership(t.TempDir()))
		assert.Empty(t, runner.cmds)
	})

	t.Run("skips chown on live PGDATA with postmaster.pid", func(t *testing.T) {
		dataDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dataDir, "postmaster.pid"), []byte("12345\n"), 0o600))

		runner := newRecordingRunner()
		m := NewFSManager(runner, Config{Pool: resources.NewPool("pool"), OSUsername: "dblab"})

		require.NoError(t, m.EnsureDataOwnership(dataDir))
		assert.Empty(t, runner.cmds)
	})

	t.Run("runs chown for non-root OS user on non-live dataDir", func(t *testing.T) {
		dataDir := t.TempDir()
		runner := newRecordingRunner()
		m := NewFSManager(runner, Config{Pool: resources.NewPool("pool"), OSUsername: "dblab"})

		require.NoError(t, m.EnsureDataOwnership(dataDir))
		require.Len(t, runner.cmds, 1)
		assert.Equal(t, shellCommand(ensureOwnershipCommand(dataDir, "dblab")), runner.cmds[0])
	})
}

func TestSnapshotList(t *testing.T) {
	t.Run("Snapshot list", func(t *testing.T) {
		fsManager := NewFSManager(runnerMock{}, Config{Pool: &resources.Pool{Name: "testPool"}})

		require.Equal(t, 0, len(fsManager.SnapshotList()))

		snapshot := resources.Snapshot{ID: "test1"}
		fsManager.addSnapshotToList(snapshot)

		require.Equal(t, 1, len(fsManager.SnapshotList()))
		require.Equal(t, []resources.Snapshot{{ID: "test1"}}, fsManager.SnapshotList())

		snapshot2 := resources.Snapshot{ID: "test2"}
		fsManager.addSnapshotToList(snapshot2)

		snapshot3 := resources.Snapshot{ID: "test3"}
		fsManager.addSnapshotToList(snapshot3)

		require.Equal(t, 3, len(fsManager.SnapshotList()))
		require.Equal(t, []resources.Snapshot{{ID: "test3"}, {ID: "test2"}, {ID: "test1"}}, fsManager.SnapshotList())

		fsManager.removeSnapshotFromList("test2")

		require.Equal(t, 2, len(fsManager.SnapshotList()))
		require.Equal(t, []resources.Snapshot{{ID: "test3"}, {ID: "test1"}}, fsManager.SnapshotList())
	})
}

func TestCleanupEmptyDatasets(t *testing.T) {
	tests := []struct {
		name              string
		input             string
		expectedDestroyed []string
	}{
		{
			name: "datasets with children should not be removed",
			input: `test_pool	-
test_pool/branch	-
test_pool/branch/main	-
test_pool/branch/main/clone001	-
test_pool/branch/main/clone001/r0	test_pool@snapshot001`,
			expectedDestroyed: []string{},
		},
		{
			name: "empty branch datasets without children should not be removed",
			input: `test_pool	-
test_pool/branch	-
test_pool/branch/main	-
test_pool/branch/branch1	-
test_pool/branch/branch2	-`,
			expectedDestroyed: []string{},
		},
		{
			name: "mixed case - some with children, some without",
			input: `test_pool	-
test_pool/branch	-
test_pool/branch/main	-
test_pool/branch/main/clone001	-
test_pool/branch/main/clone001/r0	test_pool@snapshot001
test_pool/branch/main/clone002	-
test_pool/branch/main/clone002/r0	test_pool@snapshot002
test_pool/branch/branch	-
test_pool/temporary	-`,
			expectedDestroyed: []string{},
		},

		{
			name:              "empty input",
			input:             ``,
			expectedDestroyed: []string{},
		},
		{
			name:              "only whitespace",
			input:             `   `,
			expectedDestroyed: []string{},
		},
		{
			name: "original example",
			input: `test_dblab_pool	-
test_dblab_pool/branch	-
test_dblab_pool/branch/main	-
test_dblab_pool/branch/main/clone_pre_20250923095219	-
test_dblab_pool/branch/main/clone_pre_20250923095219/r0	test_dblab_pool@snapshot_20250923095219_pre
test_dblab_pool/branch/main/clone_pre_20250923095500	-
test_dblab_pool/branch/main/clone_pre_20250923095500/r0	test_dblab_pool@snapshot_20250923095500_pre
test_dblab_pool/branch/main/clone_pre_20250923100000	-
test_dblab_pool/branch/main/clone_pre_20250923100000/r0	test_dblab_pool@snapshot_20250923100000_pre`,
			expectedDestroyed: []string{},
		},
		{
			name: "should skip branch datasets and only process clones",
			input: `test_pool	-
test_pool/branch	-
test_pool/branch/main	-
test_pool/branch/main/clone001	-
test_pool/branch/main/clone002	-
test_pool/branch/feature	-
test_pool/branch/feature/orphaned_clone	-
test_pool/other	-
test_pool/other/dataset	-`,
			expectedDestroyed: []string{
				"test_pool/branch/main/clone001",
				"test_pool/branch/main/clone002",
				"test_pool/branch/feature/orphaned_clone",
				// Note: test_pool/other/dataset is NOT removed (not under /branch/)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsManager := NewFSManager(runnerMock{}, Config{Pool: &resources.Pool{Name: "testPool"}})

			destroyedDatasets := fsManager.getEmptyDatasets(parseOrigins(t, tt.input))

			sort.Strings(destroyedDatasets)
			sort.Strings(tt.expectedDestroyed)

			if len(destroyedDatasets) != len(tt.expectedDestroyed) {
				t.Errorf("destroyed count mismatch: got %d, want %d\nDestroyed: %v\nExpected: %v",
					len(destroyedDatasets), len(tt.expectedDestroyed),
					destroyedDatasets, tt.expectedDestroyed)
				return
			}

			for i := range destroyedDatasets {
				if destroyedDatasets[i] != tt.expectedDestroyed[i] {
					t.Errorf("destroyed dataset mismatch at index %d: got %s, want %s",
						i, destroyedDatasets[i], tt.expectedDestroyed[i])
				}
			}
		})
	}
}

func TestListAllBranches(t *testing.T) {
	testCases := []struct {
		name     string
		output   string
		expected []models.BranchEntity
	}{
		{
			name:     "empty output",
			output:   "",
			expected: []models.BranchEntity{},
		},
		{
			name:     "tab-delimited output with space-containing branch name",
			output:   "my branch\tpool/branch/main@snap1",
			expected: []models.BranchEntity{{Name: "my branch", Dataset: "pool", SnapshotID: "pool/branch/main@snap1"}},
		},
		{
			name:     "multiple branches from comma-separated field",
			output:   "br1,br2\tpool@snap1",
			expected: []models.BranchEntity{{Name: "br1", Dataset: "pool", SnapshotID: "pool@snap1"}, {Name: "br2", Dataset: "pool", SnapshotID: "pool@snap1"}},
		},
		{
			name:     "snapshot without a branch is skipped, a branch name with hyphens is kept",
			output:   "-\tpool@snap1\n-dev-\tpool@snap2",
			expected: []models.BranchEntity{{Name: "-dev-", Dataset: "pool", SnapshotID: "pool@snap2"}},
		},
		{
			name:   "multiple lines with tabs",
			output: "main\tpool@snap1\nfeature\tpool@snap2",
			expected: []models.BranchEntity{
				{Name: "main", Dataset: "pool", SnapshotID: "pool@snap1"},
				{Name: "feature", Dataset: "pool", SnapshotID: "pool@snap2"},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewFSManager(runnerMock{cmdOutput: tc.output}, Config{Pool: resources.NewPool("pool")})

			branches, err := m.ListAllBranches(nil)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, branches)
		})
	}
}

func TestListBranches(t *testing.T) {
	testCases := []struct {
		name     string
		output   string
		expected map[string]string
	}{
		{
			name:     "empty output",
			output:   "",
			expected: map[string]string{},
		},
		{
			name:     "normal two-column tab-delimited output",
			output:   "main\tpool@snap1\nfeature\tpool@snap2",
			expected: map[string]string{"main": "pool@snap1", "feature": "pool@snap2"},
		},
		{
			name:     "snapshot name containing spaces is preserved",
			output:   "main\tpool@snap with spaces",
			expected: map[string]string{"main": "pool@snap with spaces"},
		},
		{
			name:     "snapshot without a branch is skipped, a branch name with hyphens is kept",
			output:   "-\tpool@snap0\n-dev-\tpool@snap1",
			expected: map[string]string{"-dev-": "pool@snap1"},
		},
		{
			name:     "comma-separated branches map to same snapshot",
			output:   "br1,br2\tpool@snap1",
			expected: map[string]string{"br1": "pool@snap1", "br2": "pool@snap1"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewFSManager(runnerMock{cmdOutput: tc.output}, Config{Pool: resources.NewPool("pool")})

			branches, err := m.listBranches()
			require.NoError(t, err)
			assert.Equal(t, tc.expected, branches)
		})
	}
}

func TestGetRepo(t *testing.T) {
	msg := base64.StdEncoding.EncodeToString([]byte("initial commit"))

	testCases := []struct {
		name          string
		output        string
		wantSnapshots int
		wantBranches  map[string]string
	}{
		{
			name:          "empty output",
			output:        "",
			wantSnapshots: 0,
			wantBranches:  map[string]string{},
		},
		{
			name:          "all fields populated",
			output:        "pool@snap1\tparent1\tchild1\tmain\troot1\t20250101\t" + msg + "\t-\t-\t-",
			wantSnapshots: 1,
			wantBranches:  map[string]string{"main": "pool@snap1"},
		},
		{
			name:          "base64 commit message decodes correctly",
			output:        "pool@snap1\t-\t-\tmain\t-\t20250101\t" + msg + "\t-\t-\t-",
			wantSnapshots: 1,
			wantBranches:  map[string]string{"main": "pool@snap1"},
		},
		{
			name: "multiple snapshots with branches",
			output: "pool@snap1\t-\tpool@snap2\tmain\troot1\t20250101\t" + msg + "\t-\t-\t-\n" +
				"pool@snap2\tpool@snap1\t-\tfeature\troot1\t20250102\t" + msg + "\t-\t-\t-",
			wantSnapshots: 2,
			wantBranches:  map[string]string{"main": "pool@snap1", "feature": "pool@snap2"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewFSManager(runnerMock{cmdOutput: tc.output}, Config{Pool: resources.NewPool("pool")})

			repo, err := m.getRepo(cmdCfg{pool: "pool"})
			require.NoError(t, err)
			assert.Len(t, repo.Snapshots, tc.wantSnapshots)
			assert.Equal(t, tc.wantBranches, repo.Branches)

			if tc.wantSnapshots > 0 {
				for _, snap := range repo.Snapshots {
					if snap.Message != "" && snap.Message != "-" {
						assert.Equal(t, "initial commit", snap.Message)
					}
				}
			}
		})
	}
}

func TestGetRepoProtection(t *testing.T) {
	msg := base64.StdEncoding.EncodeToString([]byte("commit"))

	testCases := []struct {
		name              string
		output            string
		wantProtected     bool
		wantProtectedTill bool
		wantDeleteAt      bool
	}{
		{name: "no protection", output: "pool@snap1\t-\t-\tmain\t-\t20250101\t" + msg + "\t-\t-\t-", wantProtected: false},
		{name: "timed protection", output: "pool@snap1\t-\t-\tmain\t-\t20250101\t" + msg + "\t-\t2026-06-17T14:30:00Z\t-", wantProtected: true, wantProtectedTill: true},
		{name: "indefinite protection (forever)", output: "pool@snap1\t-\t-\tmain\t-\t20250101\t" + msg + "\t-\tforever\t-", wantProtected: true, wantProtectedTill: false},
		{name: "scheduled deletion", output: "pool@snap1\t-\t-\tmain\t-\t20250101\t" + msg + "\t-\t-\t2026-06-18T00:00:00Z", wantDeleteAt: true},
		{name: "malformed protected_till is treated as unprotected", output: "pool@snap1\t-\t-\tmain\t-\t20250101\t" + msg + "\t-\t2026-13-99\t-", wantProtected: false, wantProtectedTill: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewFSManager(runnerMock{cmdOutput: tc.output}, Config{Pool: resources.NewPool("pool")})

			repo, err := m.getRepo(cmdCfg{pool: "pool"})
			require.NoError(t, err)
			require.Len(t, repo.Snapshots, 1)

			snap := repo.Snapshots["pool@snap1"]
			assert.Equal(t, tc.wantProtected, snap.Protected)
			assert.Equal(t, tc.wantProtectedTill, snap.ProtectedTill != nil)
			assert.Equal(t, tc.wantDeleteAt, snap.DeleteAt != nil)
		})
	}
}

func TestGetSnapshotProperties(t *testing.T) {
	msg := base64.StdEncoding.EncodeToString([]byte("test message"))

	testCases := []struct {
		name     string
		output   string
		expected thinclones.SnapshotProperties
	}{
		{
			name:   "well-formed output",
			output: "pool@snap1\tparent1\tchild1\tmain\troot1\t20250101\t" + msg + "\tclone1\t-\t-",
			expected: thinclones.SnapshotProperties{
				Name: "pool@snap1", Parent: "parent1", Child: "child1", Branch: "main",
				Root: "root1", DataStateAt: "20250101", Message: "test message", Clones: "clone1",
			},
		},
		{
			name:   "field containing spaces is preserved",
			output: "pool@snap1\tparent with spaces\tchild1\tmain\troot1\t20250101\t" + msg + "\tclone1\t-\t-",
			expected: thinclones.SnapshotProperties{
				Name: "pool@snap1", Parent: "parent with spaces", Child: "child1", Branch: "main",
				Root: "root1", DataStateAt: "20250101", Message: "test message", Clones: "clone1",
			},
		},
		{
			name:   "protection properties are parsed",
			output: "pool@snap1\t-\t-\tmain\t-\t20250101\t" + msg + "\t-\t2026-06-17T14:30:00Z\t2026-06-18T00:00:00Z",
			expected: thinclones.SnapshotProperties{
				Name: "pool@snap1", Branch: "main", DataStateAt: "20250101", Message: "test message",
				ProtectedTill: "2026-06-17T14:30:00Z", DeleteAt: "2026-06-18T00:00:00Z",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewFSManager(runnerMock{cmdOutput: tc.output}, Config{Pool: resources.NewPool("pool")})

			props, err := m.GetSnapshotProperties("pool@snap1")
			require.NoError(t, err)
			assert.Equal(t, tc.expected, props)
		})
	}
}

func TestGetSnapshotPropertiesMalformed(t *testing.T) {
	msg := base64.StdEncoding.EncodeToString([]byte("test message"))

	m := NewFSManager(runnerMock{cmdOutput: "pool@snap1\tparent1\tchild1\tmain\troot1\t20250101\t" + msg},
		Config{Pool: resources.NewPool("pool")})

	_, err := m.GetSnapshotProperties("pool@snap1")
	assert.Error(t, err)
}

func TestMalformedZFSOutputFailsTheRead(t *testing.T) {
	m := NewFSManager(runnerMock{cmdOutput: "single_field_no_tab\nmain\tpool@snap1"}, Config{Pool: resources.NewPool("pool")})

	_, err := m.ListAllBranches(nil)
	assert.ErrorContains(t, err, "unexpected zfs output")

	_, err = m.listBranches()
	assert.ErrorContains(t, err, "unexpected zfs output")

	_, err = m.getRepo(cmdCfg{pool: "pool"})
	assert.ErrorContains(t, err, "unexpected zfs output")

	_, err = m.readRootProperties()
	assert.ErrorContains(t, err, "unexpected zfs output")
}

func TestVerifyBranchMetadata_MultiBranchSnapshot(t *testing.T) {
	runner := newRecordingRunner()
	m := NewFSManager(runner, Config{Pool: resources.NewPool("pool")})

	// snap2 is a fork point: head of "feature" but NOT head of "main" (snap3 is).
	m.snapshots = []resources.Snapshot{
		{ID: "pool@snap3", Branch: "main"},
		{ID: "pool@snap2", Branch: "main,feature"},
		{ID: "pool@snap1", Branch: "main"},
	}

	err := m.VerifyBranchMetadata()
	require.NoError(t, err)

	// snap3 must be the head of "main".
	mainTag := runner.props["pool@snap3:dle:branch"]
	assert.Contains(t, mainTag, "main")

	// snap2 must be the head of "feature" but must NOT carry "main".
	featureTag := runner.props["pool@snap2:dle:branch"]
	assert.Contains(t, featureTag, "feature")
	assert.NotContains(t, featureTag, "main")
}

func TestSplitBranches(t *testing.T) {
	tests := []struct {
		input    string
		expected []string
	}{
		{input: "", expected: []string{"main"}},
		{input: "-", expected: []string{"main"}},
		{input: "main", expected: []string{"main"}},
		{input: "feature", expected: []string{"feature"}},
		{input: "main,feature", expected: []string{"main", "feature"}},
		{input: "main, feature", expected: []string{"main", "feature"}},
		{input: "a,b,c", expected: []string{"a", "b", "c"}},
		{input: ",", expected: []string{"main"}},
		{input: "-,-", expected: []string{"main"}},
		{input: "main,,feature", expected: []string{"main", "feature"}},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			assert.Equal(t, tc.expected, splitBranches(tc.input))
		})
	}
}

func TestGetBranchHeadSnapshots(t *testing.T) {
	const originCmd = "zfs get -H -p -o name,property,value,source origin "

	t.Run("pool-level branch heads are protected directly", func(t *testing.T) {
		listCmd := "zfs list -H -p -r -t snapshot -o dle:branch,name testpool"

		m := NewFSManager(multiRunnerMock{
			outputs: map[string]string{
				listCmd:                "main\ttestpool@snapshot_20250101_pre\n",
				originCmd + "testpool": "testpool\torigin\t-\t-\n",
			},
		}, Config{Pool: resources.NewPool("testpool")})

		protected, err := m.getBranchHeadSnapshots()
		require.NoError(t, err)
		assert.Contains(t, protected, "testpool@snapshot_20250101_pre")
	})

	t.Run("clone-level branch heads protect both snapshot and origin", func(t *testing.T) {
		listCmd := "zfs list -H -p -r -t snapshot -o dle:branch,name testpool"
		cloneDataset := "testpool/branch/main/clone_pre_20250101/r0"

		m := NewFSManager(multiRunnerMock{
			outputs: map[string]string{
				listCmd:                  "feature\t" + cloneDataset + "@snap_20250101\n",
				originCmd + cloneDataset: cloneDataset + "\torigin\ttestpool@snapshot_20250101_pre\t-\n",
			},
		}, Config{Pool: resources.NewPool("testpool")})

		protected, err := m.getBranchHeadSnapshots()
		require.NoError(t, err)
		assert.Contains(t, protected, cloneDataset+"@snap_20250101")
		assert.Contains(t, protected, "testpool@snapshot_20250101_pre")
	})

	t.Run("list branches error returns error", func(t *testing.T) {
		listCmd := "zfs list -H -p -r -t snapshot -o dle:branch,name testpool"

		m := NewFSManager(multiRunnerMock{
			errs: map[string]error{listCmd: errors.New("zfs error")},
		}, Config{Pool: resources.NewPool("testpool")})

		protected, err := m.getBranchHeadSnapshots()
		assert.Error(t, err)
		assert.Nil(t, protected)
	})
}

func TestReadRootProperties(t *testing.T) {
	t.Run("parses single and multiple roots", func(t *testing.T) {
		listCmd := "zfs list -H -p -r -t snapshot -o name,dle:root pool"
		m := NewFSManager(multiRunnerMock{
			outputs: map[string]string{
				listCmd: "pool@snap1\t-\npool@snap2\tfeature\npool@snap3\t-\npool@snap4\tbr1,br2\n",
			},
		}, Config{Pool: resources.NewPool("pool")})

		roots, err := m.readRootProperties()
		require.NoError(t, err)
		assert.Empty(t, roots["pool@snap1"])
		assert.Equal(t, []string{"feature"}, roots["pool@snap2"])
		assert.Empty(t, roots["pool@snap3"])
		assert.Equal(t, []string{"br1", "br2"}, roots["pool@snap4"])
	})

	t.Run("returns empty map when no roots set", func(t *testing.T) {
		listCmd := "zfs list -H -p -r -t snapshot -o name,dle:root pool"
		m := NewFSManager(multiRunnerMock{
			outputs: map[string]string{listCmd: "pool@snap1\t-\npool@snap2\t-\n"},
		}, Config{Pool: resources.NewPool("pool")})

		roots, err := m.readRootProperties()
		require.NoError(t, err)
		assert.Empty(t, roots)
	})

	t.Run("returns error on runner failure", func(t *testing.T) {
		listCmd := "zfs list -H -p -r -t snapshot -o name,dle:root pool"
		m := NewFSManager(multiRunnerMock{
			errs: map[string]error{listCmd: errors.New("zfs error")},
		}, Config{Pool: resources.NewPool("pool")})

		roots, err := m.readRootProperties()
		assert.Error(t, err)
		assert.Nil(t, roots)
	})
}

func TestVerifyBranchMetadata_CrossBranchLinks(t *testing.T) {
	runner := newRecordingRunner()
	m := NewFSManager(runner, Config{Pool: resources.NewPool("pool")})

	// main has 3 snapshots, "feature" was forked from snap2.
	// snap2 has dle:root=feature, feature has one snapshot snap_f1.
	m.snapshots = []resources.Snapshot{
		{ID: "pool@snap3", Branch: "main"},
		{ID: "pool@snap_f1", Branch: "feature"},
		{ID: "pool@snap2", Branch: "main"},
		{ID: "pool@snap1", Branch: "main"},
	}

	listCmd := "zfs list -H -p -r -t snapshot -o name,dle:root pool"
	runner.outputs[listCmd] = "pool@snap1\t-\npool@snap_f1\t-\npool@snap2\tfeature\npool@snap3\t-\n"

	err := m.VerifyBranchMetadata()
	require.NoError(t, err)

	// within-branch: main chain snap1 -> snap2 -> snap3
	assert.Equal(t, "pool@snap1", runner.props["pool@snap2:dle:parent"])
	assert.Equal(t, "pool@snap2", runner.props["pool@snap3:dle:parent"])
	assert.Contains(t, runner.props["pool@snap1:dle:child"], "pool@snap2")
	assert.Contains(t, runner.props["pool@snap2:dle:child"], "pool@snap3")

	// cross-branch: snap2 is parent of snap_f1 (oldest on feature branch)
	assert.Equal(t, "pool@snap2", runner.props["pool@snap_f1:dle:parent"])
	assert.Contains(t, runner.props["pool@snap2:dle:child"], "pool@snap_f1")
}

func TestVerifyBranchMetadata_ForkPointWithBothSidesPopulated(t *testing.T) {
	runner := newRecordingRunner()
	m := NewFSManager(runner, Config{Pool: resources.NewPool("pool")})

	// snap2 is a fork point tagged "main,feature".
	// main: snap1 → snap2 → snap3 (head)
	// feature: snap2 → snap_f1 → snap_f2 (head)
	// Both branches have snapshots on either side of the fork point.
	m.snapshots = []resources.Snapshot{
		{ID: "pool@snap3", Branch: "main"},
		{ID: "pool@snap_f2", Branch: "feature"},
		{ID: "pool@snap_f1", Branch: "feature"},
		{ID: "pool@snap2", Branch: "main,feature"},
		{ID: "pool@snap1", Branch: "main"},
	}

	err := m.VerifyBranchMetadata()
	require.NoError(t, err)

	// main chain: snap1 → snap2 → snap3.
	assert.Equal(t, "-", runner.props["pool@snap1:dle:parent"])
	assert.Equal(t, "pool@snap1", runner.props["pool@snap2:dle:parent"])
	assert.Equal(t, "pool@snap2", runner.props["pool@snap3:dle:parent"])
	assert.Contains(t, runner.props["pool@snap1:dle:child"], "pool@snap2")
	assert.Contains(t, runner.props["pool@snap2:dle:child"], "pool@snap3")

	// feature chain: snap2 → snap_f1 → snap_f2.
	assert.Equal(t, "pool@snap2", runner.props["pool@snap_f1:dle:parent"])
	assert.Equal(t, "pool@snap_f1", runner.props["pool@snap_f2:dle:parent"])
	assert.Contains(t, runner.props["pool@snap2:dle:child"], "pool@snap_f1")
	assert.Contains(t, runner.props["pool@snap_f1:dle:child"], "pool@snap_f2")

	// branch heads: snap3=main, snap_f2=feature.
	assert.Contains(t, runner.props["pool@snap3:dle:branch"], "main")
	assert.Contains(t, runner.props["pool@snap_f2:dle:branch"], "feature")

	// fork point snap2 must NOT remain head of either branch.
	branchTag := runner.props["pool@snap2:dle:branch"]
	assert.NotContains(t, branchTag, "main")
	assert.NotContains(t, branchTag, "feature")
}

func TestVerifyBranchMetadata_DuplicateBranchTagsNoDuplicateChildren(t *testing.T) {
	runner := newRecordingRunner()
	m := NewFSManager(runner, Config{Pool: resources.NewPool("pool")})

	// Degraded state: consecutive snapshots carry stale multi-branch tags.
	m.snapshots = []resources.Snapshot{
		{ID: "pool@snap4", Branch: "main"},
		{ID: "pool@snap3", Branch: "main,feature"},
		{ID: "pool@snap2", Branch: "main,feature"},
		{ID: "pool@snap1", Branch: "main"},
	}

	err := m.VerifyBranchMetadata()
	require.NoError(t, err)

	// snap2 is parent of both snap3 (main+feature) — child list must not contain duplicates.
	childVal := runner.props["pool@snap2:dle:child"]
	assert.Equal(t, "pool@snap3", childVal, "snap2 child must list snap3 exactly once")
}

func TestVerifyBranchMetadata_SkipsUnchangedProperties(t *testing.T) {
	runner := newRecordingRunner()
	m := NewFSManager(runner, Config{Pool: resources.NewPool("pool")})

	m.snapshots = []resources.Snapshot{
		{ID: "pool@snap2", Branch: "main"},
		{ID: "pool@snap1", Branch: "main"},
	}

	// First run: sets all properties.
	err := m.VerifyBranchMetadata()
	require.NoError(t, err)

	assert.Equal(t, "pool@snap1", runner.props["pool@snap2:dle:parent"])
	assert.Equal(t, "pool@snap2", runner.props["pool@snap1:dle:child"])

	// Pre-populate bulk read output with already-correct values so the second run can diff.
	pcCmd := "zfs list -H -p -r -t snapshot -o name,dle:parent,dle:child pool"
	runner.outputs[pcCmd] = "pool@snap2\tpool@snap1\t-\npool@snap1\t-\tpool@snap2\n"
	runner.cmds = nil

	err = m.VerifyBranchMetadata()
	require.NoError(t, err)

	// No parent/child set commands should have been issued on the second run
	// because the existing values match the computed ones.
	assert.Zero(t, countSetCmds(runner.cmds), "expected no parent/child set commands on re-run with unchanged data, got: %v", runner.cmds)
}

func countSetCmds(cmds []string) int {
	count := 0

	for _, c := range cmds {
		if strings.HasPrefix(c, "zfs set dle:parent") || strings.HasPrefix(c, "zfs set dle:child") {
			count++
		}
	}

	return count
}

func TestUpdateConfigRacesWithConfigReaders(t *testing.T) {
	t.Parallel()

	m := NewFSManager(runnerMock{}, Config{Pool: resources.NewPool("dblab_pool"), PreSnapshotSuffix: "_pre", OSUsername: "postgres"})

	const iterations = 200

	var wg sync.WaitGroup

	wg.Add(2)

	go func() {
		defer wg.Done()

		for i := 0; i < iterations; i++ {
			m.UpdateConfig(Config{
				Pool:              resources.NewPool(fmt.Sprintf("dblab_pool_%d", i)),
				PreSnapshotSuffix: "_pre",
				OSUsername:        "postgres",
			})
		}
	}()

	go func() {
		defer wg.Done()

		for i := 0; i < iterations; i++ {
			_ = m.Pool().Name
			_ = m.Config().PreSnapshotSuffix
			_ = m.Config().OSUsername
		}
	}()

	wg.Wait()
}

func TestSnapshotListReturnsACopy(t *testing.T) {
	m := NewFSManager(runnerMock{}, Config{Pool: resources.NewPool("dblab_pool")})
	m.snapshots = []resources.Snapshot{{ID: "dblab_pool@snapshot_1"}, {ID: "dblab_pool@snapshot_2"}}

	list := m.SnapshotList()
	list[0] = resources.Snapshot{ID: "injected"}

	assert.Equal(t, "dblab_pool@snapshot_1", m.SnapshotList()[0].ID, "mutating the returned list must not affect the manager")
}

func TestSnapshotListSurvivesConcurrentRemoval(t *testing.T) {
	t.Parallel()

	m := NewFSManager(runnerMock{}, Config{Pool: resources.NewPool("dblab_pool")})

	const snapshots = 100

	for i := 0; i < snapshots; i++ {
		m.addSnapshotToList(resources.Snapshot{ID: fmt.Sprintf("dblab_pool@snapshot_%d", i)})
	}

	var wg sync.WaitGroup

	wg.Add(2)

	go func() {
		defer wg.Done()

		for i := 0; i < snapshots; i++ {
			m.removeSnapshotFromList(fmt.Sprintf("dblab_pool@snapshot_%d", i))
		}
	}()

	go func() {
		defer wg.Done()

		for i := 0; i < snapshots; i++ {
			for _, snapshot := range m.SnapshotList() {
				_ = snapshot.ID
			}
		}
	}()

	wg.Wait()

	assert.Empty(t, m.SnapshotList())
}
