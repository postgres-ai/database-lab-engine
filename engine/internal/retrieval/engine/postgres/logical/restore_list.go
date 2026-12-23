package logical

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/moby/moby/client"

	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/defaults"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
)

type restoreFilters struct {
	first, skip []*regexp.Regexp
}

type restorePass struct {
	first     bool
	listFile  string
	reconnect string
}

func compileRestoreFilters(opts RestoreOptions) (restoreFilters, error) {
	first, err := compilePatterns("restoreFirst", opts.RestoreFirst)
	if err != nil {
		return restoreFilters{}, err
	}

	skip, err := compilePatterns("skipEntries", opts.SkipEntries)
	if err != nil {
		return restoreFilters{}, err
	}

	return restoreFilters{first: first, skip: skip}, nil
}

func compilePatterns(option string, patterns []string) ([]*regexp.Regexp, error) {
	var compiled []*regexp.Regexp

	for _, pattern := range patterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("invalid %s pattern %q: %w", option, pattern, err)
		}

		compiled = append(compiled, re)
	}

	return compiled, nil
}

func (r *RestoreJob) buildListCommand(name string, definition DumpDefinition) []string {
	// --create includes database comments, privileges and settings in the list.
	return []string{pgRestoreBinary, "--create", "--list", r.getDumpLocation(definition.Format, name)}
}

func (r *RestoreJob) restoreArchive(ctx context.Context, contID, name string, definition DumpDefinition) error {
	useList := r.SkipPolicies || len(r.filters.first) > 0 || len(r.filters.skip) > 0
	if useList && definition.Format == plainFormat {
		log.Warn("plain-text dump has no archive list, restoring the whole dump for " + name)
	}

	if !useList || definition.Format == plainFormat {
		return r.runRestoreCommand(ctx, contID, name, definition, restorePass{})
	}

	list, err := tools.ExecCommandWithOutput(ctx, r.dockerClient, contID, client.ExecCreateOptions{
		Cmd: r.buildListCommand(name, definition),
		Env: []string{"LC_ALL=C", "PGAPPNAME=" + dleRetrieval},
	})
	if err != nil {
		return fmt.Errorf("failed to list archive for %q: %w", name, err)
	}

	create := shouldCreateDatabase(name, definition)
	lists := r.splitRestoreList(list, create)

	if len(r.filters.first) > 0 && lists.first == "" {
		log.Warn("restoreFirst selected no entries for " + name + ", check the archive list and skip filters")
	}

	reconnect := create && lists.first != "" && lists.rest != ""

	// a pooler can put an alias in the archive header. only the catalog identifies
	// the database created by pg_restore when names and owners contain spaces.
	var before map[string]string
	if reconnect {
		before, err = r.databaseNames(ctx, contID)
		if err != nil {
			return err
		}
	}

	if lists.first != "" {
		log.Msg("restoring first for "+name+":\n", lists.first)

		if err := r.restoreList(ctx, contID, name, definition, lists.first, restorePass{first: true}); err != nil {
			return fmt.Errorf("first restore pass failed: %w", err)
		}
	}

	if lists.rest == "" {
		return nil
	}

	pass := restorePass{}

	if reconnect {
		after, err := r.databaseNames(ctx, contID)
		if err != nil {
			return err
		}

		pass.reconnect, err = createdDatabase(before, after)
		if err != nil {
			return err
		}
	}

	return r.restoreList(ctx, contID, name, definition, lists.rest, pass)
}

// databaseNames keys names by oid so --clean can recreate a database under the same name.
func (r *RestoreJob) databaseNames(ctx context.Context, contID string) (map[string]string, error) {
	const query = "select json_object_agg(oid, datname) from pg_catalog.pg_database"

	out, err := tools.ExecCommandWithOutput(ctx, r.dockerClient, contID, client.ExecCreateOptions{
		Cmd: []string{"psql", "-XAt", "-U", r.globalCfg.Database.User(), "-d", defaults.DBName, "-c", query},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list databases for restore: %w", err)
	}

	var names map[string]string
	if err := json.Unmarshal([]byte(out), &names); err != nil {
		return nil, fmt.Errorf("failed to decode database names for restore: %w", err)
	}

	return names, nil
}

func createdDatabase(before, after map[string]string) (string, error) {
	var created string

	for oid, name := range after {
		if _, exists := before[oid]; exists {
			continue
		}

		if created != "" {
			return "", fmt.Errorf("multiple databases created during first restore pass, cannot select a target")
		}

		created = name
	}

	if created == "" {
		return "", fmt.Errorf("no database created during first restore pass, cannot select a target")
	}

	return created, nil
}

// restoreList copies the list separately because a single-file mount shares only the dump.
func (r *RestoreJob) restoreList(ctx context.Context, contID, name string, definition DumpDefinition,
	list string, pass restorePass) error {
	file, err := os.CreateTemp("", "dblab-restore-*")
	if err != nil {
		return fmt.Errorf("failed to create restore list: %w", err)
	}

	defer func() { _ = os.Remove(file.Name()) }()
	defer func() { _ = file.Close() }()

	if _, err := file.WriteString(list); err != nil {
		return fmt.Errorf("failed to write restore list: %w", err)
	}

	pass.listFile = path.Join("/tmp", path.Base(file.Name()))
	if err := r.prepareArchive(ctx, contID, file, pass.listFile); err != nil {
		return fmt.Errorf("failed to copy restore list: %w", err)
	}

	defer func() {
		if err := tools.ExecCommand(ctx, r.dockerClient, contID, client.ExecCreateOptions{
			Cmd: []string{"rm", "-f", pass.listFile},
		}); err != nil {
			log.Dbg("failed to remove restore list: ", err)
		}
	}()

	return r.runRestoreCommand(ctx, contID, name, definition, pass)
}

type restoreLists struct {
	first, rest string
}

var databaseEntry = regexp.MustCompile(`^\d+; \d+ \d+ DATABASE (PROPERTIES )?- `)
var databaseMetadata = regexp.MustCompile(`^\d+; \d+ \d+ (COMMENT|ACL|SECURITY LABEL) - DATABASE `)

func (r *RestoreJob) splitRestoreList(list string, create bool) restoreLists {
	var metadata, first, rest strings.Builder

	for line := range strings.SplitSeq(list, "\n") {
		if line == "" || strings.HasPrefix(line, ";") {
			continue
		}

		matches := func(re *regexp.Regexp) bool { return re.MatchString(line) }

		switch {
		case databaseEntry.MatchString(line):
			// --create restores the database and its properties even if omitted from the list.
			metadata.WriteString(line + "\n")
		case slices.ContainsFunc(r.filters.skip, matches):
			continue
		case databaseMetadata.MatchString(line):
			metadata.WriteString(line + "\n")
		case r.SkipPolicies && strings.Contains(line, "POLICY"):
			continue
		case slices.ContainsFunc(r.filters.first, matches):
			first.WriteString(line)
			first.WriteByte('\n')
		default:
			// pg_restore reads only the id. keep full lines only for the first-pass log.
			id, _, _ := strings.Cut(line, ";")
			rest.WriteString(id)
			rest.WriteString(";\n")
		}
	}

	if !create {
		metadata.Reset()
	}

	if first.Len() == 0 {
		return restoreLists{rest: metadata.String() + rest.String()}
	}

	return restoreLists{first: metadata.String() + first.String(), rest: rest.String()}
}

// listRestoreOptions reserves the list and the target database for the engine.
// a reconnected database is new, so --clean would only drop objects that do not exist yet.
func listRestoreOptions(options []string, reconnected bool) []string {
	var kept []string

	reserved := "C"
	if reconnected {
		reserved = "Cc"
	}

	for i := 0; i < len(options); i++ {
		option := options[i]
		key, _, attached := strings.Cut(option, "=")

		// pg_restore accepts unambiguous prefixes of long options.
		switch key {
		case "--cr", "--cre", "--crea", "--creat", "--create":
			continue
		case "--db", "--dbn", "--dbna", "--dbnam", "--dbname", "--use-l", "--use-li", "--use-lis", "--use-list":
			if !attached {
				i++
			}

			continue
		case "--cl", "--cle", "--clea", "--clean",
			"--if", "--if-", "--if-e", "--if-ex", "--if-exi", "--if-exis", "--if-exist", "--if-exists":
			if reconnected {
				continue
			}
		}

		if len(option) > 1 && option[0] == '-' && option[1] != '-' {
			var consumeNext bool

			option, consumeNext = filterShortOptions(option, reserved)
			if consumeNext {
				i++
			}
		}

		if option != "" {
			kept = append(kept, option)
		}
	}

	return kept
}

// filterShortOptions scans switches without arguments. -vC sets create, but -tCity names a table.
func filterShortOptions(option, reserved string) (string, bool) {
	arg := strings.TrimLeft(option[1:], "aceClOsvVwxW1R")
	flags := strings.TrimSuffix(option[1:], arg)
	flags = strings.Map(func(flag rune) rune {
		if strings.ContainsRune(reserved, flag) {
			return -1
		}

		return flag
	}, flags)

	consumeNext := arg == "d" || arg == "L"

	if strings.HasPrefix(arg, "d") || strings.HasPrefix(arg, "L") {
		arg = ""
	}

	if flags == "" && arg == "" {
		return "", consumeNext
	}

	return "-" + flags + arg, consumeNext
}
