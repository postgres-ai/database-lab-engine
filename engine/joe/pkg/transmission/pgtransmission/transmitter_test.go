package pgtransmission

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/joe/pkg/models"
)

func TestRunPsqlCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, password, mode string
	}{
		{"success", "fixture-password", "success"},
		{"spaces", "fixture password with spaces", "success"},
		{"stderr", "fixture-password", "stderr"},
		{"exit", "fixture-password", "exit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestRunPsqlProcess$")
			cmd.Env = append(os.Environ(), "PSQL_TEST_PROCESS=1", "PSQL_TEST_PASSWORD="+tc.password, "PSQL_TEST_MODE="+tc.mode)
			output, err := cmd.CombinedOutput()
			require.False(t, strings.Contains(string(output), tc.password), "password appeared in process logs")
			require.NoError(t, err, "psql process checks failed")
		})
	}
}

func TestRunPsqlProcess(t *testing.T) {
	if os.Getenv("PSQL_TEST_PROCESS") != "1" {
		return
	}

	dir := t.TempDir()
	const script = `#!/bin/sh
[ "$PGPASSWORD" = "$PSQL_TEST_PASSWORD" ] || exit 2
[ "$PGSSLMODE" = "require" ] || exit 3
[ "$#" = 7 ] || exit 4
[ "$1" = "--host=localhost" ] || exit 5
[ "$2" = "--port=5432" ] || exit 6
[ "$3" = "--user=test user" ] || exit 7
[ "$4" = "--dbname=test database" ] || exit 8
[ "$5" = "-X" ] || exit 9
[ "$6" = "-f" ] || exit 10
[ "$(cat "$7")" = '\dt' ] || exit 11
case "$PSQL_TEST_MODE" in
stderr) printf 'psql: error: test failure\n' >&2 ;;
exit) exit 1 ;;
*) printf 'test output\n' ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "psql"), []byte(script), 0o700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PGPASSWORD", "inherited-password")
	t.Setenv("PGSSLMODE", "disable")
	tr := NewPgTransmitter(models.Clone{
		Host: "localhost", Port: "5432", Username: "test user", Name: "test database",
		Password: os.Getenv("PSQL_TEST_PASSWORD"), SSLMode: "require",
	}, false)
	out, err := tr.runPsql(`\dt`)
	if os.Getenv("PSQL_TEST_MODE") == "success" {
		require.NoError(t, err)
		require.Equal(t, "test output\n", string(out))
		return
	}

	var runnerError runners.RunnerError
	require.ErrorAs(t, err, &runnerError)
	require.False(t, strings.Contains(err.Error(), tr.clone.Password), "password appeared in error")
	if os.Getenv("PSQL_TEST_MODE") == "stderr" {
		require.Zero(t, runnerError.ExitStatus)
		require.Contains(t, runnerError.Stderr, "test failure")
		return
	}

	require.Equal(t, 1, runnerError.ExitStatus)
}

func TestPrepareCommandParamValidation(t *testing.T) {
	for _, tc := range []struct {
		command string
		valid   bool
	}{
		{`\d table`, true}, {`\dt+ schema.*`, true},
		{`\d+`, true}, {`\dt`, true}, {`\di`, true}, {`\di+`, true},
		{`\l`, true}, {`\l+`, true}, {`\dv`, true}, {`\dv+`, true}, {`\dm`, true}, {`\dm+`, true},
		{"\\d `id`", false}, {`\d x \! id`, false}, {`\o |id`, false},
		{`\i file`, false}, {`\dx`, false}, {"select 1", false}, {"", false},
		{"\\d table\n", false}, {"\\d table\r", false}, {`\d table;`, false},
	} {
		t.Run(tc.command, func(t *testing.T) {
			got, err := prepareCommandParam(tc.command)
			if tc.valid {
				require.NoError(t, err)
				require.Equal(t, tc.command, got)
				return
			}
			require.Error(t, err)
		})
	}
}
