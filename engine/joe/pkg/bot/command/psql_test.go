package command

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/joe/pkg/services/platform"
)

type recordingPsqlRunner struct {
	command string
	err     error
}

func (r *recordingPsqlRunner) Run(command string) (string, error) {
	r.command = command
	return "", r.err
}

func TestTransmitValidatesMetaCommands(t *testing.T) {
	for _, tc := range []struct {
		name, command, query string
		valid                bool
	}{
		{"table", `\d`, "table", true},
		{"schema pattern", `\dt+`, "schema.*", true},
		{"list", `\l+`, "", true},
		{"backtick", `\d`, "`id`", false},
		{"pipe", `\d`, "|id", false},
		{"second command", `\d`, `x \! id`, false},
		{"adjacent command", `\d`, `x\!id`, false},
		{"output pipe", `\o`, "|id", false},
		{"shell", `\!`, "id", false},
		{"copy program", `\copy`, "t to program 'id'", false},
		{"query pipe", `\g`, "|id", false},
		{"environment", `\setenv`, "X", false},
		{"include", `\i`, "file", false},
		{"relative include", `\ir`, "file", false},
		{"write", `\w`, "file", false},
		{"unsupported describe", `\dx`, "", false},
		{"sql", "select", "1", false},
		{"newline", `\d`, "table\nselect 1", false},
		{"carriage return", `\d`, "table\rselect 1", false},
		{"semicolon", `\d`, "table;", false},
		{"command backtick", "\\d`id`", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stopped := errors.New("runner stopped")
			runner := &recordingPsqlRunner{err: stopped}
			err := Transmit(&platform.Command{Command: tc.command, Query: tc.query}, nil, nil, runner)
			if tc.valid {
				require.ErrorIs(t, err, stopped)
				require.Equal(t, tc.command+" "+tc.query, runner.command)
				return
			}
			require.Error(t, err)
			require.Empty(t, runner.command, "invalid command reached runner")
		})
	}
}
