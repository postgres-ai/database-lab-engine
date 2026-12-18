package logical

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDatabaseSettingRoles(t *testing.T) {
	for _, tc := range []struct {
		name, metadata string
		want           []string
	}{
		{"no settings", "CREATE DATABASE app;\nALTER DATABASE app OWNER TO owner;", nil},
		{"only per-database settings", `ALTER DATABASE app SET work_mem TO '5MB';
ALTER ROLE other SET work_mem TO '6MB';
ALTER ROLE other IN DATABASE app RESET ALL;
ALTER ROLE reader IN DATABASE app SET work_mem TO '7MB';
ALTER ROLE reader IN DATABASE app SET jit TO 'off';`, []string{"reader"}},
		{"quoted identifiers", `ALTER ROLE "a""b" IN DATABASE "my ""app""" SET jit TO 'off';
ALTER ROLE "üser@example.iam" IN DATABASE app SET search_path TO 'public';
ALTER ROLE "line
break" IN DATABASE "my app" SET work_mem TO '5MB';`, []string{`a"b`, "line\nbreak", "üser@example.iam"}},
		{"quoted text and comments", `-- Name: O'Brien; Type: DATABASE PROPERTIES
\connect "O'Brien"
ALTER DATABASE app SET "app.note" TO 'O''Brien
ALTER ROLE fake IN DATABASE app SET jit TO ''off'';
';
ALTER ROLE "x
ALTER ROLE fake IN DATABASE app SET jit TO 'off';
y" IN DATABASE app SET jit TO 'off';
ALTER ROLE real_user IN DATABASE app SET jit TO 'off';`,
			[]string{"real_user", "x\nALTER ROLE fake IN DATABASE app SET jit TO 'off';\ny"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, databaseSettingRoles(tc.metadata))
		})
	}
}
