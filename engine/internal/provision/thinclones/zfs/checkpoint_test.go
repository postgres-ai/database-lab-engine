package zfs

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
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
		for _, prop := range []string{checkpointProp, checkpointNameProp, checkpointAutoProp, checkpointMsgProp, checkpointTimeProp} {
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
	cp, err := m.CreateCheckpoint(testCloneDataset, CheckpointOptions{Name: "step1", Message: "before `drop`; $(x)", Auto: true})
	require.NoError(t, err)

	assert.Equal(t, "step1", cp.Name)
	assert.Equal(t, testCloneDataset+"@cp_step1", cp.SnapshotID)
	assert.Equal(t, testCloneDataset, cp.Dataset)
	assert.True(t, cp.Auto)
	assert.False(t, cp.CreatedAt.Before(before))

	createCmd := f.cmds[len(f.cmds)-1]
	assert.True(t, strings.HasPrefix(createCmd, "zfs snapshot -o dle:checkpoint=true -o dle:checkpoint_name=step1 -o dle:checkpoint_auto=true "))
	assert.True(t, strings.HasSuffix(createCmd, " "+testCloneDataset+"@cp_step1"))
	assert.NotContains(t, createCmd, "`")
	assert.NotContains(t, createCmd, "$(")
	assert.Contains(t, createCmd, "dle:created_at=")

	list, err := m.ListCheckpoints(testCloneDataset)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "before `drop`; $(x)", list[0].Message)
	assert.True(t, list[0].Auto)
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
