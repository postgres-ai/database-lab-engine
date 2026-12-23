package logical

import (
	"context"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/moby/moby/client"

	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/defaults"
)

// --create emits database properties even with an empty selection list. read just that
// metadata before restoring, since a database dump does not include cluster roles.
func (r *RestoreJob) prepareDatabaseRoles(ctx context.Context, contID, dbName string, def DumpDefinition) error {
	location := r.getDumpLocation(def.Format, dbName)

	metadata, err := tools.ExecCommandWithOutput(ctx, r.dockerClient, contID, client.ExecCreateOptions{
		Cmd: []string{pgRestoreBinary, "--create", "--use-list=/dev/null", "--no-owner", "--file=-", location},
	})
	if err != nil {
		return withHint(fmt.Errorf("failed to read database properties for %q: %w", dbName, err),
			r.dumpVersionHint(ctx, contID, dbName, def))
	}

	encoding := "UTF8"
	if match := dumpEncoding.FindStringSubmatch(metadata); match != nil {
		encoding = match[1]
	}

	// bound the size of the command argument even when many roles have settings.
	const batchSize = 256
	for batch := range slices.Chunk(databaseSettingRoles(metadata), batchSize) {
		_, err := tools.ExecCommandWithOutput(ctx, r.dockerClient, contID, client.ExecCreateOptions{
			Cmd: []string{"psql", "-X", "-U", r.globalCfg.Database.User(), "-d", defaults.DBName,
				"--set=ON_ERROR_STOP=1", "--command", createRolesSQL(batch, encoding)},
			Env: []string{"PGAPPNAME=" + dleRetrieval},
		})
		if err != nil {
			return fmt.Errorf("failed to create missing roles for database %q (check createrole permission): %w", dbName, err)
		}
	}

	return nil
}

const dumpIdentifier = `(?:"(?:[^"]|"")*"|[a-z_][a-z0-9_$]*)`

var dumpEncoding = regexp.MustCompile(`(?m)^SET client_encoding = '([A-Z0-9_]+)';`)

// consume comments, psql commands and quoted text as units so a multiline setting
// or identifier cannot introduce a role. only pg_dump's per-database form counts.
var roleSetting = regexp.MustCompile(`(?m)^--.*|^\\.*|'(?:[^']|'')*'|"(?:[^"]|"")*"|` +
	`^ALTER ROLE (` + dumpIdentifier + `) IN DATABASE ` + dumpIdentifier + ` SET `)

func databaseSettingRoles(metadata string) []string {
	var roles []string

	for _, match := range roleSetting.FindAllStringSubmatch(metadata, -1) {
		if match[1] == "" {
			continue
		}

		name := match[1]
		if name[0] == '"' {
			name = strings.ReplaceAll(name[1:len(name)-1], `""`, `"`)
		}

		roles = append(roles, name)
	}

	slices.Sort(roles)

	return slices.Compact(roles)
}

// docker exec arguments are utf-8. carry the original bytes as hex and let
// postgres decode the archive encoding and quote the identifier.
func createRolesSQL(roles []string, encoding string) string {
	literals := make([]string, len(roles))
	for i, role := range roles {
		literals[i] = "'" + hex.EncodeToString([]byte(role)) + "'"
	}

	return fmt.Sprintf(`DO $$
DECLARE
    missing text;
BEGIN
    FOR missing IN
        SELECT convert_from(decode(name, 'hex'), '%s') FROM unnest(ARRAY[%s]) AS names(name)
        EXCEPT SELECT rolname::text FROM pg_catalog.pg_roles
    LOOP
        EXECUTE format('CREATE ROLE %%I NOLOGIN', missing);
    END LOOP;
END $$`, encoding, strings.Join(literals, ","))
}
