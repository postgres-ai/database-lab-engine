package zfs

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const testCloneDataset = "dblab_pool/branch/main/clone1/r0"

type fakeSnapshot struct {
	name  string
	props map[string]string
}

// fakeZFS simulates the subset of zfs commands the checkpoint manager runs.
type fakeZFS struct {
	snapshots []fakeSnapshot
	cmds      []string
	failOn    string
}

func (f *fakeZFS) Run(cmd string, _ ...bool) (string, error) {
	f.cmds = append(f.cmds, cmd)

	if f.failOn != "" && strings.HasPrefix(cmd, f.failOn) {
		return "boom", errors.New("command failed")
	}

	fields := strings.Fields(cmd)
	target := fields[len(fields)-1]

	switch {
	case strings.HasPrefix(cmd, "zfs list -H -p -t snapshot -d 1"):
		return f.list(target), nil
	case strings.HasPrefix(cmd, "zfs snapshot "):
		f.create(fields)
	case strings.HasPrefix(cmd, "zfs rollback -r "):
		f.rollback(target)
	case strings.HasPrefix(cmd, "zfs destroy "):
		f.destroy(target)
	default:
		return "", fmt.Errorf("unexpected command %q", cmd)
	}

	return "", nil
}

func (f *fakeZFS) list(dataset string) string {
	rows := make([]string, 0, len(f.snapshots))

	for _, s := range f.snapshots {
		if !strings.HasPrefix(s.name, dataset+"@") {
			continue
		}

		row := []string{s.name, "1764000000"}
		for _, prop := range []string{checkpointProp, checkpointNameProp, checkpointAutoProp, checkpointMsgProp, checkpointTimeProp, checkpointPGMajorProp} {
			row = append(row, propOrDash(s.props, prop))
		}

		rows = append(rows, strings.Join(row, "\t"))
	}

	return strings.Join(rows, "\n")
}

func propOrDash(props map[string]string, prop string) string {
	if v, ok := props[prop]; ok {
		return v
	}

	return "-"
}

func (f *fakeZFS) create(fields []string) {
	props := make(map[string]string)

	for i := 2; i < len(fields)-1; i += 2 {
		k, v, _ := strings.Cut(fields[i+1], "=")
		props[k] = v
	}

	f.snapshots = append(f.snapshots, fakeSnapshot{name: fields[len(fields)-1], props: props})
}

func (f *fakeZFS) rollback(snapshot string) {
	for i, s := range f.snapshots {
		if s.name == snapshot {
			f.snapshots = f.snapshots[:i+1]
			return
		}
	}
}

func (f *fakeZFS) destroy(snapshot string) {
	for i, s := range f.snapshots {
		if s.name == snapshot {
			f.snapshots = append(f.snapshots[:i], f.snapshots[i+1:]...)
			return
		}
	}
}

func (f *fakeZFS) names() []string {
	names := make([]string, 0, len(f.snapshots))
	for _, s := range f.snapshots {
		names = append(names, s.name)
	}

	return names
}

func newCheckpointManager(f *fakeZFS) *Manager {
	return NewFSManager(f, Config{Pool: &resources.Pool{Name: "dblab_pool"}})
}

func TestCheckpointNameValidation(t *testing.T) {
	tests := []struct {
		name  string
		input string
		valid bool
	}{
		{name: "simple", input: "before-migration", valid: true},
		{name: "dots and underscores", input: "v1.2_step", valid: true},
		{name: "single char", input: "a", valid: true},
		{name: "max length", input: strings.Repeat("a", 64), valid: true},
		{name: "too long", input: strings.Repeat("a", 65)},
		{name: "empty", input: ""},
		{name: "leading dash", input: "-rf"},
		{name: "leading dot", input: ".hidden"},
		{name: "semicolon injection", input: "cp;rm -rf /"},
		{name: "command substitution", input: "$(reboot)"},
		{name: "backticks", input: "`id`"},
		{name: "pipe", input: "a|b"},
		{name: "ampersand", input: "a&&b"},
		{name: "space", input: "a b"},
		{name: "newline", input: "a\nb"},
		{name: "slash", input: "a/b"},
		{name: "at sign", input: "a@b"},
		{name: "quote", input: "a'b"},
		{name: "unicode", input: "чекпойнт"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateCheckpointName(tt.input)
			if tt.valid {
				assert.NoError(t, err)
				return
			}

			assert.ErrorIs(t, err, ErrInvalidCheckpointName)
		})
	}
}

func TestCheckpointCreate(t *testing.T) {
	f := &fakeZFS{}
	m := newCheckpointManager(f)

	before := time.Now().UTC()
	cp, err := m.CreateCheckpoint(testCloneDataset, CheckpointOptions{Name: "step1", Message: "before `drop`; $(x)", Auto: true, PGMajor: "16"})
	require.NoError(t, err)

	assert.Equal(t, "step1", cp.Name)
	assert.Equal(t, testCloneDataset+"@cp_step1", cp.SnapshotID)
	assert.Equal(t, testCloneDataset, cp.Dataset)
	assert.True(t, cp.Auto)
	assert.Equal(t, "16", cp.PGMajor)
	assert.False(t, cp.CreatedAt.Before(before))

	createCmd := f.cmds[len(f.cmds)-1]
	assert.True(t, strings.HasPrefix(createCmd, "zfs snapshot -o dle:checkpoint=true -o dle:checkpoint_name=step1 -o dle:checkpoint_auto=true "))
	assert.True(t, strings.HasSuffix(createCmd, " "+testCloneDataset+"@cp_step1"))
	assert.NotContains(t, createCmd, "`")
	assert.NotContains(t, createCmd, "$(")
	assert.Contains(t, createCmd, "dle:created_at=")
	assert.Contains(t, createCmd, "-o dle:pg_major=16")

	list, err := m.ListCheckpoints(testCloneDataset)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "before `drop`; $(x)", list[0].Message)
	assert.True(t, list[0].Auto)
	assert.Equal(t, "16", list[0].PGMajor)
	assert.Equal(t, cp.CreatedAt.UnixNano(), list[0].CreatedAt.UnixNano())
}

func TestCheckpointCreateRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name    string
		dataset string
		opts    CheckpointOptions
		wantErr error
	}{
		{name: "injected name", dataset: testCloneDataset, opts: CheckpointOptions{Name: "x; zfs destroy -r pool"}, wantErr: ErrInvalidCheckpointName},
		{name: "too long message", dataset: testCloneDataset, opts: CheckpointOptions{Name: "ok", Message: strings.Repeat("m", 1025)},
			wantErr: ErrInvalidCheckpointMessage},
		{name: "injected pg major", dataset: testCloneDataset, opts: CheckpointOptions{Name: "ok", PGMajor: "16;id"}, wantErr: ErrInvalidPGMajor},
		{name: "dataset with snapshot part", dataset: testCloneDataset + "@x", opts: CheckpointOptions{Name: "ok"}},
		{name: "dataset with shell metacharacters", dataset: "pool/a;b", opts: CheckpointOptions{Name: "ok"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeZFS{}

			_, err := newCheckpointManager(f).CreateCheckpoint(tt.dataset, tt.opts)
			require.Error(t, err)

			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			}

			assert.Empty(t, f.cmds)
		})
	}
}

func TestCheckpointCreateDuplicate(t *testing.T) {
	f := &fakeZFS{}
	m := newCheckpointManager(f)

	_, err := m.CreateCheckpoint(testCloneDataset, CheckpointOptions{Name: "dup"})
	require.NoError(t, err)

	_, err = m.CreateCheckpoint(testCloneDataset, CheckpointOptions{Name: "dup"})
	assert.ErrorIs(t, err, ErrCheckpointExists)
	assert.Len(t, f.snapshots, 1)
}

func TestCheckpointListOrderAndFiltering(t *testing.T) {
	f := &fakeZFS{snapshots: []fakeSnapshot{
		{name: testCloneDataset + "@snapshot_20261125000000"},
		{name: testCloneDataset + "@cp_first", props: map[string]string{checkpointProp: "true", checkpointTimeProp: "2026-11-25T10:00:00.1Z"}},
		{name: testCloneDataset + "@cp_fake", props: map[string]string{}},
		{name: testCloneDataset + "@cp_second", props: map[string]string{checkpointProp: "true", checkpointTimeProp: "2026-11-25T10:00:00.2Z"}},
		{name: "dblab_pool/branch/main/clone2/r0@cp_other", props: map[string]string{checkpointProp: "true"}},
	}}

	list, err := newCheckpointManager(f).ListCheckpoints(testCloneDataset)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, "first", list[0].Name)
	assert.Equal(t, "second", list[1].Name)
	assert.True(t, list[0].CreatedAt.Before(list[1].CreatedAt.Time))
	assert.Empty(t, list[0].Message)
}

func TestCheckpointListFallsBackToCreationTime(t *testing.T) {
	f := &fakeZFS{snapshots: []fakeSnapshot{
		{name: testCloneDataset + "@cp_old", props: map[string]string{checkpointProp: "true"}},
	}}

	list, err := newCheckpointManager(f).ListCheckpoints(testCloneDataset)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, time.Unix(1764000000, 0).UTC(), list[0].CreatedAt.Time)
}

func TestRewindCheckpoint(t *testing.T) {
	f := &fakeZFS{}
	m := newCheckpointManager(f)

	for _, name := range []string{"a", "b", "c"} {
		_, err := m.CreateCheckpoint(testCloneDataset, CheckpointOptions{Name: name})
		require.NoError(t, err)
	}

	cp, err := m.RewindCheckpoint(testCloneDataset, "b")
	require.NoError(t, err)
	assert.Equal(t, "b", cp.Name)
	assert.Equal(t, "zfs rollback -r "+testCloneDataset+"@cp_b", f.cmds[len(f.cmds)-1])
	assert.Equal(t, []string{testCloneDataset + "@cp_a", testCloneDataset + "@cp_b"}, f.names())
}

func TestRewindCheckpointRefusals(t *testing.T) {
	cpProps := map[string]string{checkpointProp: "true"}

	tests := []struct {
		name      string
		snapshots []fakeSnapshot
		target    string
		wantErr   error
	}{
		{name: "missing checkpoint", target: "nope", wantErr: ErrCheckpointNotFound},
		{name: "invalid name", target: "../x", wantErr: ErrInvalidCheckpointName},
		{name: "snapshot without checkpoint property", target: "fake",
			snapshots: []fakeSnapshot{{name: testCloneDataset + "@cp_fake", props: map[string]string{}}}, wantErr: ErrCheckpointNotFound},
		{name: "checkpoint of another clone", target: "other",
			snapshots: []fakeSnapshot{{name: "dblab_pool/branch/main/clone2/r0@cp_other", props: cpProps}}, wantErr: ErrCheckpointNotFound},
		{name: "newer commit snapshot", target: "a",
			snapshots: []fakeSnapshot{{name: testCloneDataset + "@cp_a", props: cpProps}, {name: testCloneDataset + "@snapshot_20261125"}},
			wantErr:   ErrRewindBlocked},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeZFS{snapshots: tt.snapshots}

			_, err := newCheckpointManager(f).RewindCheckpoint(testCloneDataset, tt.target)
			assert.ErrorIs(t, err, tt.wantErr)

			for _, cmd := range f.cmds {
				assert.False(t, strings.HasPrefix(cmd, "zfs rollback"), "no rollback expected, got %q", cmd)
			}
		})
	}
}

func TestRewindCheckpointRollbackFailure(t *testing.T) {
	f := &fakeZFS{snapshots: []fakeSnapshot{{name: testCloneDataset + "@cp_a", props: map[string]string{checkpointProp: "true"}}}, failOn: "zfs rollback"}

	_, err := newCheckpointManager(f).RewindCheckpoint(testCloneDataset, "a")
	assert.ErrorContains(t, err, "failed to roll back to checkpoint")
}

func TestCheckpointDelete(t *testing.T) {
	f := &fakeZFS{}
	m := newCheckpointManager(f)

	_, err := m.CreateCheckpoint(testCloneDataset, CheckpointOptions{Name: "gone"})
	require.NoError(t, err)

	require.NoError(t, m.DeleteCheckpoint(testCloneDataset, "gone"))
	assert.Equal(t, "zfs destroy "+testCloneDataset+"@cp_gone", f.cmds[len(f.cmds)-1])
	assert.Empty(t, f.snapshots)

	assert.ErrorIs(t, m.DeleteCheckpoint(testCloneDataset, "gone"), ErrCheckpointNotFound)
	assert.ErrorIs(t, m.DeleteCheckpoint(testCloneDataset, "a b"), ErrInvalidCheckpointName)
}

func TestCheckpointSnapshotsHiddenFromPoolSnapshots(t *testing.T) {
	assert.True(t, IsCheckpointSnapshot(testCloneDataset+"@cp_a"))
	assert.False(t, IsCheckpointSnapshot("dblab_pool@snapshot_20261125"))
	assert.False(t, IsCheckpointSnapshot("dblab_pool/cp_dataset@snapshot_1"))
}

func TestRewindPGMajorValidation(t *testing.T) {
	assert.NoError(t, CheckRewindPGMajor("16", "16"))
	assert.NoError(t, CheckRewindPGMajor("9.6", "9.6"))
	assert.NoError(t, CheckRewindPGMajor("", "17"))
	assert.NoError(t, CheckRewindPGMajor("16", ""))

	err := CheckRewindPGMajor("16", "17")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRewindPGMajorMismatch)
	assert.Contains(t, err.Error(), "PostgreSQL 16")
	assert.Contains(t, err.Error(), "PostgreSQL 17")
}

func TestSnapshotListSkipsCheckpoints(t *testing.T) {
	header := "NAME USED MOUNTPOINT COMPRESSRATIO AVAILABLE TYPE ORIGIN CREATION REFER LOGICALREFER LOGICALUSED USEDSNAP USEDCHILD DSA BRANCH MSG"
	rows := []string{
		header,
		"dblab_pool@snapshot_20261125000000 1024 - 1.00x - snapshot - 1764000000 2048 2048 - - - 20261125000000 main -",
		"dblab_pool@snapshot_20261125000000_pre 1024 - 1.00x - snapshot - 1764000000 2048 2048 - - - 20261125000000 main -",
		"dblab_pool/branch/main/c1/r0@cp_before 512 - 1.00x - snapshot - 1764000001 2048 2048 - - - - - -",
		"dblab_pool/branch/main/c1/r0@cp_after 512 - 1.00x - snapshot - 1764000002 2048 2048 - - - 20261125000002 main -",
		"dblab_pool/branch/main/c1/r0@20261125010000 1024 - 1.00x - snapshot - 1764000003 2048 2048 - - - 20261125010000 main -",
	}

	m := NewFSManager(runnerMock{cmdOutput: strings.Join(rows, "\n")}, Config{
		Pool:              resources.NewPool("dblab_pool"),
		PreSnapshotSuffix: "_pre",
	})

	snapshots, err := m.getSnapshots()
	require.NoError(t, err)

	ids := make([]string, 0, len(snapshots))
	for _, s := range snapshots {
		ids = append(ids, s.ID)
	}

	assert.Equal(t, []string{
		"dblab_pool@snapshot_20261125000000",
		"dblab_pool/branch/main/c1/r0@20261125010000",
	}, ids)
}

func TestSnapshotCleanupSkipsCheckpoints(t *testing.T) {
	t.Run("CleanupSnapshots includes grep -v @cp_ in logical and physical modes", func(t *testing.T) {
		for _, mode := range []models.RetrievalMode{models.Logical, models.Physical} {
			runner := newRecordingRunner()
			m := NewFSManager(runner, Config{
				Pool:              resources.NewPool("dblab_pool"),
				PreSnapshotSuffix: "_pre",
			})

			_, err := m.CleanupSnapshots(2, mode)
			require.NoError(t, err)

			var cleanupCmd string
			for _, cmd := range runner.cmds {
				if strings.Contains(cmd, "xargs -n1 --no-run-if-empty zfs destroy -R") {
					cleanupCmd = cmd
					break
				}
			}

			require.NotEmpty(t, cleanupCmd, "expected cleanup destroy command for mode %s", mode)
			assert.Contains(t, cleanupCmd, "| grep -v '@cp_'",
				"retention cleanup must filter out checkpoint snapshots before head/xargs destroy")
		}
	})

	t.Run("grep -v @cp_ filters checkpoints even when clone name does not contain clone", func(t *testing.T) {
		input := strings.Join([]string{
			"dblab_pool@snapshot_20261125000000",
			"dblab_pool/branch/main/c1/r0@cp_before",
			"dblab_pool/branch/main/c1/r0@cp_after",
			"dblab_pool/branch/main/myclone/r0@cp_x",
			"dblab_pool@snapshot_20261125010000",
		}, "\n") + "\n"

		cmd := exec.Command("sh", "-c", "grep -v clone | grep -v '@"+CheckpointPrefix+"'")
		cmd.Stdin = strings.NewReader(input)

		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))

		kept := strings.Split(strings.TrimSpace(string(out)), "\n")
		assert.Equal(t, []string{
			"dblab_pool@snapshot_20261125000000",
			"dblab_pool@snapshot_20261125010000",
		}, kept)
	})
}

func TestRepoSkipsCheckpoints(t *testing.T) {
	// Columns: name, dle:parent, dle:child, dle:branch, dle:root, dsa, dle:message, clones, dle:protected_till, dle:delete_at
	out := strings.Join([]string{
		"dblab_pool@snapshot_20261125000000\t-\t-\tmain\t-\t20261125000000\t-\t-\t-\t-",
		"dblab_pool/branch/main/c1/r0@cp_before\t-\t-\t-\t-\t-\t-\t-\t-\t-",
		"dblab_pool/branch/main/c1/r0@cp_tagged\t-\t-\tmain\t-\t20261125000001\t-\t-\t-\t-",
		"dblab_pool/branch/dev/c2/r0@20261125010000\tdblab_pool@snapshot_20261125000000\t-\tdev\t-\t20261125010000\t-\t-\t-\t-",
	}, "\n")

	m := NewFSManager(runnerMock{cmdOutput: out}, Config{Pool: resources.NewPool("dblab_pool")})

	for _, tc := range []struct {
		name string
		fn   func() (*models.Repo, error)
	}{
		{name: "GetRepo", fn: m.GetRepo},
		{name: "GetAllRepo", fn: m.GetAllRepo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, err := tc.fn()
			require.NoError(t, err)

			assert.Len(t, repo.Snapshots, 2)
			assert.Contains(t, repo.Snapshots, "dblab_pool@snapshot_20261125000000")
			assert.Contains(t, repo.Snapshots, "dblab_pool/branch/dev/c2/r0@20261125010000")
			assert.NotContains(t, repo.Snapshots, "dblab_pool/branch/main/c1/r0@cp_before")
			assert.NotContains(t, repo.Snapshots, "dblab_pool/branch/main/c1/r0@cp_tagged")
			assert.Equal(t, "dblab_pool@snapshot_20261125000000", repo.Branches["main"])
			assert.Equal(t, "dblab_pool/branch/dev/c2/r0@20261125010000", repo.Branches["dev"])
		})
	}
}
