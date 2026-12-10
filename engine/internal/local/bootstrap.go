/*
2026 © Postgres.ai
*/

package local

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	yamlv2 "gopkg.in/yaml.v2"

	"gitlab.com/postgres-ai/database-lab/v3/internal/cloning"
	"gitlab.com/postgres-ai/database-lab/v3/internal/diagnostic"
	"gitlab.com/postgres-ai/database-lab/v3/internal/embeddedui"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/pool"
	retConfig "gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/config"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
)

// Platform identifies the local host environment.
type Platform string

const (
	// PlatformMacOSColima targets macOS running Docker + OpenZFS inside Colima/Lima.
	PlatformMacOSColima Platform = "macos-colima"
	// PlatformUbuntu targets Ubuntu 22.04/24.04 with native OpenZFS and Docker.
	PlatformUbuntu Platform = "ubuntu"
)

// Arch identifies the target container CPU architecture.
type Arch string

const (
	// ArchARM64 targets Apple Silicon and ARM64 Linux hosts.
	ArchARM64 Arch = "arm64"
	// ArchAMD64 targets x86_64/AMD64 hosts.
	ArchAMD64 Arch = "amd64"
)

// SourceKind identifies how local DBLab obtains its initial dataset.
type SourceKind string

const (
	// SourceEmpty initializes a fresh empty PostgreSQL cluster.
	SourceEmpty SourceKind = "empty"
	// SourcePGDump restores a local pg_dump archive or SQL dump into the local cluster.
	SourcePGDump SourceKind = "pg_dump"
	// SourceDSN configures logical retrieval directly from a PostgreSQL connection string.
	SourceDSN SourceKind = "dsn"
)

// DumpFormat identifies the format of a local pg_dump input.
type DumpFormat string

const (
	// DumpFormatCustom represents pg_dump -Fc custom archive files.
	DumpFormatCustom DumpFormat = "custom"
	// DumpFormatDirectory represents pg_dump -Fd directory archives.
	DumpFormatDirectory DumpFormat = "directory"
	// DumpFormatPlain represents plain SQL or gzipped SQL files.
	DumpFormatPlain DumpFormat = "plain"
)

const (
	defaultPGVersion        = 18
	minSupportedPGVersion   = 17
	maxSupportedPGVersion   = 19
	defaultServerPort       = 2345
	defaultUIPort           = 2346
	defaultClonePortFrom    = 6000
	defaultClonePortTo      = 6099
	defaultMaxIdleMinutes   = 60
	defaultLogsRetention    = 7
	defaultRetentionCheck   = 5
	defaultLogicalJobs      = 2
	defaultPoolSize         = "64G"
	defaultShmSize          = "512mb"
	defaultSharedBuffers    = "256MB"
	defaultTokenBytes       = 16
	defaultLocalDBName      = "postgres"
	defaultPostgresUser     = "postgres"
	supabaseAdminUser       = "supabase_admin"
	supabasePostgresImage   = "public.ecr.aws/supabase/postgres:17.6.1.064"
	defaultExtendedPGPref   = "postgresai/extended-postgres"
	defaultUIImage          = "postgresai/ce-ui:latest"
	defaultDBLabImage       = "postgresai/dblab-server:latest"
	defaultLoopbackHost     = "127.0.0.1"
	defaultListenAllHost    = "0.0.0.0"
	defaultAccessHost       = "localhost"
	defaultInitialSnapshot  = "initial_data"
	pgDumpMagicHeader       = "PGDMP"
	pgDumpHeaderReadLen     = 5
	defaultConfigDirPerms   = 0o700
	defaultConfigFilePerms  = 0o600
	defaultPGPort           = 5432
	dsnPasswordQueryKey     = "password"
	dsnSSLPasswordQueryKey  = "sslpassword"
	pgPasswordEnvVar        = "PGPASSWORD"
	keywordDSNExpectedParts = 2
)

// BootstrapOptions configures zero-YAML local server.yml generation.
type BootstrapOptions struct {
	Platform          Platform
	Arch              Arch
	From              string
	PGVersion         int
	Supabase          bool
	MaxIdleMinutes    uint
	PoolSize          string
	PoolName          string
	DatasetName       string
	MountDir          string
	VerificationToken string
	ServerPort        uint
	UIPort            int
	ClonePortFrom     uint
	ClonePortTo       uint
	DisableUI         bool
	DBImageOverride   string
	UIImageOverride   string
}

// SourceSpec holds the parsed --from onboarding source.
type SourceSpec struct {
	Kind       SourceKind
	DumpPath   string
	DumpFormat DumpFormat
	Compressed bool
	DSN        string
	Host       string
	Port       int
	User       string
	DBName     string
	Password   string
}

// LocalConfig matches the DBLab server.yml schema for zero-Cloud local setups.
type LocalConfig struct {
	Server      srvCfg.Config     `yaml:"server"`
	Retention   srvCfg.Retention  `yaml:"retention"`
	EmbeddedUI  embeddedui.Config `yaml:"embeddedUI"`
	Global      global.Config     `yaml:"global"`
	PoolManager pool.Config       `yaml:"poolManager"`
	Provision   provision.Config  `yaml:"provision"`
	Retrieval   retConfig.Config  `yaml:"retrieval"`
	Cloning     cloning.Config    `yaml:"cloning"`
	Diagnostic  diagnostic.Config `yaml:"diagnostic"`
	Platform    platform.Config   `yaml:"platform"`
}

// ResolvedImages holds multi-arch container image selections for local mode.
type ResolvedImages struct {
	DockerPlatform string
	DBLabServer    string
	Database       string
	EmbeddedUI     string
}

// BootstrapPlan is the complete output of BuildBootstrapPlan.
type BootstrapPlan struct {
	Config          *LocalConfig
	ConfigYAML      []byte
	Source          SourceSpec
	Images          ResolvedImages
	InitialSnapshot string
	EnvVars         map[string]string
	InitCommands    [][]string
	Warnings        []string
}

// BuildBootstrapPlan validates local onboarding options, builds a zero-Cloud server.yml,
// and computes any local initialization commands (for empty or pg_dump modes).
func BuildBootstrapPlan(opts BootstrapOptions) (*BootstrapPlan, error) {
	opts, err := normalizeBootstrapOptions(opts)
	if err != nil {
		return nil, err
	}

	source, err := ParseSource(opts.From)
	if err != nil {
		return nil, err
	}

	images := ResolveImages(opts)
	dbUser := defaultPostgresUser

	if opts.Supabase {
		dbUser = supabaseAdminUser
	}

	poolMountDir := filepath.ToSlash(filepath.Join(opts.MountDir, opts.PoolName))
	dataSubDir := ""
	retrievalCfg := buildPhysicalRetrievalConfig()
	initialSnapshot := fmt.Sprintf("%s/%s@%s", opts.PoolName, opts.DatasetName, defaultInitialSnapshot)

	if source.Kind == SourceDSN {
		dataSubDir = "data"
		initialSnapshot = ""
		retrievalCfg = buildLogicalDSNRetrievalConfig(images.Database, poolMountDir, source, dbUser)
	}

	cfg := &LocalConfig{
		Server: srvCfg.Config{
			VerificationToken: opts.VerificationToken,
			Host:              defaultListenAllHost,
			Port:              opts.ServerPort,
		},
		Retention: srvCfg.Retention{
			CheckIntervalMinutes: defaultRetentionCheck,
		},
		EmbeddedUI: embeddedui.Config{
			Enabled:     !opts.DisableUI,
			DockerImage: images.EmbeddedUI,
			Host:        defaultLoopbackHost,
			Port:        opts.UIPort,
		},
		Global: global.Config{
			Engine: "postgres",
			Debug:  true,
			Database: global.Database{
				Username: dbUser,
				DBName:   defaultLocalDBName,
			},
		},
		PoolManager: pool.Config{
			MountDir:          poolMountDir,
			DataSubDir:        dataSubDir,
			CloneSubDir:       "clones",
			SocketSubDir:      "sockets",
			ObserverSubDir:    "observer",
			PreSnapshotSuffix: "_pre",
			SelectedPool:      opts.DatasetName,
		},
		Provision: provision.Config{
			DockerImage: images.Database,
			PortPool: provision.PortPool{
				From: opts.ClonePortFrom,
				To:   opts.ClonePortTo,
			},
			UseSudo:              false,
			KeepUserPasswords:    true,
			CloneAccessAddresses: defaultLoopbackHost,
			ContainerConfig: map[string]string{
				"shm-size": defaultShmSize,
			},
		},
		Retrieval: retrievalCfg,
		Cloning: cloning.Config{
			AccessHost:     defaultAccessHost,
			MaxIdleMinutes: opts.MaxIdleMinutes,
		},
		Diagnostic: diagnostic.Config{
			LogsRetentionDays: defaultLogsRetention,
		},
		Platform: platform.Config{
			EnableTelemetry: false,
		},
	}

	rawYAML, err := yamlv2.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal local server.yml: %w", err)
	}

	initCmds := buildInitCommands(source, dbUser, defaultLocalDBName)
	envVars := make(map[string]string)

	var warnings []string

	if source.Kind == SourceDSN && source.Password != "" {
		envVars[pgPasswordEnvVar] = source.Password

		warnings = append(warnings,
			"password was stripped from connectionString; pass it via the PGPASSWORD environment variable")
	}

	return &BootstrapPlan{
		Config:          cfg,
		ConfigYAML:      rawYAML,
		Source:          source,
		Images:          images,
		InitialSnapshot: initialSnapshot,
		EnvVars:         envVars,
		InitCommands:    initCmds,
		Warnings:        warnings,
	}, nil
}

// WriteConfig writes the rendered server.yml to disk using restricted 0600 permissions.
func WriteConfig(path string, plan *BootstrapPlan) error {
	if plan == nil || len(plan.ConfigYAML) == 0 {
		return errors.New("bootstrap plan has no config content")
	}

	if err := os.MkdirAll(filepath.Dir(path), defaultConfigDirPerms); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}

	if err := os.WriteFile(path, plan.ConfigYAML, defaultConfigFilePerms); err != nil {
		return fmt.Errorf("failed to write config file %s: %w", path, err)
	}

	if err := os.Chmod(path, defaultConfigFilePerms); err != nil {
		return fmt.Errorf("failed to set permissions on config file %s: %w", path, err)
	}

	return nil
}

// ResolveImages selects multi-arch images and Docker platform for the given options.
func ResolveImages(opts BootstrapOptions) ResolvedImages {
	arch := opts.Arch
	if arch == "" {
		arch = detectArch()
	}

	dockerPlatform := "linux/" + string(arch)
	pgVer := opts.PGVersion

	if pgVer == 0 {
		pgVer = defaultPGVersion
	}

	dbImage := fmt.Sprintf("%s:%d", defaultExtendedPGPref, pgVer)
	if opts.Supabase {
		dbImage = supabasePostgresImage
	}

	if opts.DBImageOverride != "" {
		dbImage = opts.DBImageOverride
	}

	uiImage := defaultUIImage
	if opts.UIImageOverride != "" {
		uiImage = opts.UIImageOverride
	}

	return ResolvedImages{
		DockerPlatform: dockerPlatform,
		DBLabServer:    defaultDBLabImage,
		Database:       dbImage,
		EmbeddedUI:     uiImage,
	}
}

// ParseSource parses --from values: "empty", "pg_dump:<path>", or "dsn:<connstr>".
func ParseSource(raw string) (SourceSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == string(SourceEmpty) {
		return SourceSpec{Kind: SourceEmpty}, nil
	}

	if strings.HasPrefix(trimmed, "pg_dump:") {
		dumpPath := strings.TrimSpace(strings.TrimPrefix(trimmed, "pg_dump:"))
		if dumpPath == "" {
			return SourceSpec{}, errors.New("pg_dump path cannot be empty")
		}

		format, compressed, err := ValidateDumpPath(dumpPath)
		if err != nil {
			return SourceSpec{}, err
		}

		return SourceSpec{
			Kind:       SourcePGDump,
			DumpPath:   dumpPath,
			DumpFormat: format,
			Compressed: compressed,
		}, nil
	}

	if strings.HasPrefix(trimmed, "dsn:") {
		dsn := strings.TrimSpace(strings.TrimPrefix(trimmed, "dsn:"))
		if dsn == "" {
			return SourceSpec{}, errors.New("dsn connection string cannot be empty")
		}

		return parseDSNSource(dsn)
	}

	return SourceSpec{}, fmt.Errorf("unsupported --from source %q: expected empty, pg_dump:<path>, or dsn:<connstr>", raw)
}

// ValidateDumpPath checks that a pg_dump file or directory exists, is non-empty,
// and detects whether it is a directory, custom archive, or plain SQL dump.
func ValidateDumpPath(path string) (DumpFormat, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", false, fmt.Errorf("invalid pg_dump path %q: %w", path, err)
	}

	if info.IsDir() {
		tocPath := filepath.Join(path, "toc.dat")
		if _, err := os.Stat(tocPath); err != nil {
			return "", false, fmt.Errorf("pg_dump directory %q is missing toc.dat: %w", path, err)
		}

		return DumpFormatDirectory, false, nil
	}

	if info.Size() == 0 {
		return "", false, fmt.Errorf("pg_dump file %q is empty", path)
	}

	lower := strings.ToLower(path)
	if strings.HasSuffix(lower, ".sql.gz") {
		return DumpFormatPlain, true, nil
	}

	if strings.HasSuffix(lower, ".sql") {
		return DumpFormatPlain, false, nil
	}

	if hasPGDumpMagic(path) || strings.HasSuffix(lower, ".dump") || strings.HasSuffix(lower, ".backup") {
		return DumpFormatCustom, false, nil
	}

	return DumpFormatPlain, false, nil
}

func hasPGDumpMagic(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}

	defer func() { _ = f.Close() }()

	buf := make([]byte, pgDumpHeaderReadLen)
	n, err := f.Read(buf)

	return err == nil && n == pgDumpHeaderReadLen && bytes.Equal(buf, []byte(pgDumpMagicHeader))
}

func parseDSNSource(raw string) (SourceSpec, error) {
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		return parseURIDSN(raw)
	}

	return parseKeywordDSN(raw)
}

func parseURIDSN(raw string) (SourceSpec, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return SourceSpec{}, fmt.Errorf("invalid postgres dsn: %w", err)
	}

	if parsed.Hostname() == "" {
		return SourceSpec{}, errors.New("postgres dsn is missing host")
	}

	port := defaultPGPort

	if portStr := parsed.Port(); portStr != "" {
		parsedPort, convErr := strconv.Atoi(portStr)
		if convErr != nil || parsedPort <= 0 {
			return SourceSpec{}, fmt.Errorf("invalid port %q in postgres dsn", portStr)
		}

		port = parsedPort
	}

	user := defaultPostgresUser
	password := ""

	if parsed.User != nil {
		rawUser := parsed.User.Username()
		if rawUser != "" {
			user = rawUser
		}

		if p, ok := parsed.User.Password(); ok {
			password = p

			// Strip embedded password so connectionString never carries secrets inline.
			if rawUser != "" {
				parsed.User = url.User(rawUser)
			} else {
				parsed.User = nil
			}
		}
	}

	query, queryErr := url.ParseQuery(parsed.RawQuery)
	if queryErr != nil {
		return SourceSpec{}, fmt.Errorf("invalid postgres dsn query parameters: %w", queryErr)
	}

	queryChanged := false

	for key, vals := range query {
		trimmedKey := strings.TrimSpace(key)
		if strings.EqualFold(trimmedKey, dsnSSLPasswordQueryKey) {
			return SourceSpec{}, errors.New("postgres dsn must not contain sslpassword; supply the TLS key passphrase outside the dsn")
		}

		if strings.EqualFold(trimmedKey, dsnPasswordQueryKey) {
			if password == "" && len(vals) > 0 {
				password = vals[0]
			}

			query.Del(key)

			queryChanged = true
		}
	}

	if queryChanged {
		parsed.RawQuery = query.Encode()
	}

	dbname := strings.TrimPrefix(parsed.Path, "/")
	if dbname == "" {
		dbname = defaultLocalDBName
	}

	return SourceSpec{
		Kind:     SourceDSN,
		DSN:      parsed.String(),
		Host:     parsed.Hostname(),
		Port:     port,
		User:     user,
		DBName:   dbname,
		Password: password,
	}, nil
}

func parseKeywordDSN(raw string) (SourceSpec, error) {
	tokens, err := splitKeywordDSN(raw)
	if err != nil {
		return SourceSpec{}, err
	}

	kv := make(map[string]string, len(tokens))
	sanitizedParts := make([]string, 0, len(tokens))

	for _, tok := range tokens {
		parts := strings.SplitN(tok, "=", keywordDSNExpectedParts)
		if len(parts) != keywordDSNExpectedParts || parts[0] == "" {
			return SourceSpec{}, fmt.Errorf("invalid keyword token %q in dsn", tok)
		}

		key := strings.ToLower(parts[0])
		if key == dsnSSLPasswordQueryKey {
			return SourceSpec{}, errors.New("keyword dsn must not contain sslpassword; supply the TLS key passphrase outside the dsn")
		}

		val := unquoteDSNValue(parts[1])
		kv[key] = val

		if key != dsnPasswordQueryKey {
			sanitizedParts = append(sanitizedParts, key+"="+parts[1])
		}
	}

	if kv["host"] == "" {
		return SourceSpec{}, errors.New("keyword dsn must include host")
	}

	port := defaultPGPort

	if kv["port"] != "" {
		parsedPort, convErr := strconv.Atoi(kv["port"])
		if convErr != nil || parsedPort <= 0 {
			return SourceSpec{}, fmt.Errorf("invalid port %q in keyword dsn", kv["port"])
		}

		port = parsedPort
	}

	user := kv["user"]
	if user == "" {
		user = defaultPostgresUser
	}

	dbname := kv["dbname"]
	if dbname == "" {
		dbname = defaultLocalDBName
	}

	return SourceSpec{
		Kind:     SourceDSN,
		DSN:      strings.Join(sanitizedParts, " "),
		Host:     kv["host"],
		Port:     port,
		User:     user,
		DBName:   dbname,
		Password: kv[dsnPasswordQueryKey],
	}, nil
}

func splitKeywordDSN(raw string) ([]string, error) {
	var tokens []string

	var current strings.Builder

	inQuote := byte(0)
	escaped := false

	for i := range len(raw) {
		ch := raw[i]

		if escaped {
			current.WriteByte(ch)

			escaped = false

			continue
		}

		if inQuote != 0 {
			current.WriteByte(ch)

			switch ch {
			case '\\':
				escaped = true
			case inQuote:
				inQuote = 0
			}

			continue
		}

		if ch == '\'' || ch == '"' {
			inQuote = ch
			current.WriteByte(ch)

			continue
		}

		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			if current.Len() > 0 {
				tokens = append(tokens, current.String())
				current.Reset()
			}

			continue
		}

		current.WriteByte(ch)
	}

	if inQuote != 0 {
		return nil, errors.New("unterminated quoted value in keyword dsn")
	}

	if current.Len() > 0 {
		tokens = append(tokens, current.String())
	}

	return tokens, nil
}

func unquoteDSNValue(raw string) string {
	if len(raw) < keywordDSNExpectedParts {
		return raw
	}

	quote := raw[0]
	if (quote != '\'' && quote != '"') || raw[len(raw)-1] != quote {
		return raw
	}

	inner := raw[1 : len(raw)-1]

	var sb strings.Builder

	sb.Grow(len(inner))

	for i := 0; i < len(inner); i++ {
		if inner[i] == '\\' && i+1 < len(inner) {
			i++
			sb.WriteByte(inner[i])

			continue
		}

		sb.WriteByte(inner[i])
	}

	return sb.String()
}

func normalizeBootstrapOptions(opts BootstrapOptions) (BootstrapOptions, error) {
	if opts.Platform == "" {
		opts.Platform = detectPlatform()
	}

	if opts.Platform != PlatformMacOSColima && opts.Platform != PlatformUbuntu {
		return opts, fmt.Errorf("unsupported platform %q", opts.Platform)
	}

	if opts.Arch == "" {
		opts.Arch = detectArch()
	}

	if opts.Arch != ArchARM64 && opts.Arch != ArchAMD64 {
		return opts, fmt.Errorf("unsupported arch %q", opts.Arch)
	}

	if opts.PGVersion == 0 {
		opts.PGVersion = defaultPGVersion
	}

	if opts.PGVersion < minSupportedPGVersion || opts.PGVersion > maxSupportedPGVersion {
		return opts, fmt.Errorf("unsupported postgres version %d: supported versions are 17, 18, 19", opts.PGVersion)
	}

	if opts.PoolSize == "" {
		opts.PoolSize = defaultPoolSize
	}

	if opts.PoolName == "" {
		opts.PoolName = defaultPoolName
	}

	if opts.DatasetName == "" {
		opts.DatasetName = defaultDatasetName
	}

	if opts.MountDir == "" {
		opts.MountDir = defaultMountDir
	}

	if opts.ServerPort == 0 {
		opts.ServerPort = defaultServerPort
	}

	if opts.UIPort == 0 {
		opts.UIPort = defaultUIPort
	}

	if opts.ClonePortFrom == 0 {
		opts.ClonePortFrom = defaultClonePortFrom
	}

	if opts.ClonePortTo == 0 {
		opts.ClonePortTo = defaultClonePortTo
	}

	if opts.ClonePortTo < opts.ClonePortFrom {
		return opts, fmt.Errorf("invalid clone port range %d-%d", opts.ClonePortFrom, opts.ClonePortTo)
	}

	if opts.MaxIdleMinutes == 0 {
		opts.MaxIdleMinutes = defaultMaxIdleMinutes
	}

	if opts.VerificationToken == "" {
		token, err := generateLocalToken()
		if err != nil {
			return opts, err
		}

		opts.VerificationToken = token
	}

	return opts, nil
}

func buildPhysicalRetrievalConfig() retConfig.Config {
	return retConfig.Config{
		Refresh: &retConfig.Refresh{
			Timetable:        "",
			SkipStartRefresh: true,
		},
		Jobs: []string{"physicalSnapshot"},
		JobsSpec: map[string]retConfig.JobSpec{
			"physicalSnapshot": {
				Options: map[string]interface{}{
					"skipStartSnapshot": false,
					"promotion": map[string]interface{}{
						"enabled": false,
					},
				},
			},
		},
	}
}

func buildLogicalDSNRetrievalConfig(dbImage, poolMountDir string, src SourceSpec, fallbackUser string) retConfig.Config {
	dumpLocation := filepath.ToSlash(filepath.Join(poolMountDir, "dump"))
	connUser := src.User

	if connUser == "" {
		connUser = fallbackUser
	}

	// Never write raw passwords into server.yml; passwords travel via PGPASSWORD env var.
	connMap := map[string]interface{}{
		"dbname":   src.DBName,
		"host":     src.Host,
		"port":     src.Port,
		"username": connUser,
	}

	return retConfig.Config{
		Refresh: &retConfig.Refresh{
			Timetable:        "",
			SkipStartRefresh: false,
		},
		Jobs: []string{"logicalDump", "logicalRestore", "logicalSnapshot"},
		JobsSpec: map[string]retConfig.JobSpec{
			"logicalDump": {
				Options: map[string]interface{}{
					"dockerImage":  dbImage,
					"dumpLocation": dumpLocation,
					"parallelJobs": defaultLogicalJobs,
					"source": map[string]interface{}{
						"type":             "remote",
						"connectionString": src.DSN,
						"connection":       connMap,
					},
				},
			},
			"logicalRestore": {
				Options: map[string]interface{}{
					"dockerImage":  dbImage,
					"dumpLocation": dumpLocation,
					"parallelJobs": defaultLogicalJobs,
					"customOptions": []string{
						"--no-tablespaces",
						"--no-privileges",
						"--no-owner",
						"--exit-on-error",
					},
					"configs": map[string]interface{}{
						"shared_buffers": defaultSharedBuffers,
					},
				},
			},
			"logicalSnapshot": {
				Options: map[string]interface{}{
					"configs": map[string]interface{}{
						"shared_buffers": defaultSharedBuffers,
					},
				},
			},
		},
	}
}

func buildInitCommands(src SourceSpec, dbUser, dbName string) [][]string {
	switch src.Kind {
	case SourceEmpty:
		return [][]string{
			{"pg_isready", "-U", dbUser, "-d", dbName},
		}
	case SourcePGDump:
		switch src.DumpFormat {
		case DumpFormatDirectory:
			return [][]string{
				{
					"pg_restore", "-U", dbUser, "-d", dbName,
					"--no-owner", "--no-privileges", "--exit-on-error",
					"-j", strconv.Itoa(defaultLogicalJobs), src.DumpPath,
				},
			}
		case DumpFormatCustom:
			return [][]string{
				{
					"pg_restore", "-U", dbUser, "-d", dbName,
					"--no-owner", "--no-privileges", "--exit-on-error",
					src.DumpPath,
				},
			}
		default:
			if src.Compressed {
				return [][]string{
					{"sh", "-c", fmt.Sprintf("gzip -dc %q | psql -v ON_ERROR_STOP=1 -U %s -d %s", src.DumpPath, dbUser, dbName)},
				}
			}

			return [][]string{
				{"psql", "-v", "ON_ERROR_STOP=1", "-U", dbUser, "-d", dbName, "-f", src.DumpPath},
			}
		}
	default:
		return nil
	}
}

func detectPlatform() Platform {
	if runtime.GOOS == "darwin" {
		return PlatformMacOSColima
	}

	return PlatformUbuntu
}

func detectArch() Arch {
	if runtime.GOARCH == "arm64" {
		return ArchARM64
	}

	return ArchAMD64
}

func generateLocalToken() (string, error) {
	buf := make([]byte, defaultTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("failed to generate local verification token: %w", err)
	}

	return hex.EncodeToString(buf), nil
}
