/*
2026 © Postgres.ai
*/

package cloning

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/internal/zfscmd"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	// MinSubclonePGMajor is the first major with file_copy_method = clone.
	MinSubclonePGMajor = 18
	// DefaultMaxRelationFiles bounds the relation files all subclones of one clone may add.
	DefaultMaxRelationFiles = 1_000_000
	// MaxSubcloneCount bounds how many subclones one request may pre-create.
	MaxSubcloneCount = 256
	// SubcloneStatusReady marks a subclone that accepts connections.
	SubcloneStatusReady = "ready"

	maintenanceDBName    = "postgres"
	altMaintenanceDBName = "template1"
	templateDBSuffix     = "_template"
	maxPGIdentLen        = 63
	blockCloningEnabled  = "enabled"
	blockCloningActive   = "active"
	blockCloningFeature  = "feature@block_cloning"
	minRecordSize        = 512
	maxRecordSize        = 16 << 20
	largeRecordSize      = 128 << 10
	versionNumPerMajor   = 10000
)

// minimal and recommended OpenZFS releases for block cloning: 2.2.4 fixes the block cloning
// data corruption bugs of 2.2.0-2.2.3, 2.3 is the first release with them never shipped.
var (
	minZFSVersion         = ZFSVersion{Major: 2, Minor: 2, Patch: 4} //nolint:mnd
	recommendedZFSVersion = ZFSVersion{Major: 2, Minor: 3}           //nolint:mnd
	subcloneNameRe        = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	zfsKmodVersionRe      = regexp.MustCompile(`zfs-kmod-(\d+)\.(\d+)(?:\.(\d+))?`)
	zfsVersionRe          = regexp.MustCompile(`(\d+)\.(\d+)(?:\.(\d+))?`)
	validPoolNameRe       = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.:-]*$`)
	bcloneParamPath       = "/sys/module/zfs/parameters/zfs_bclone_enabled"
	protectedTemplateDBs  = map[string]bool{
		"postgres":  true,
		"template0": true,
		"template1": true,
	}
)

// SubcloneDB is the PostgreSQL connection subclone operations run on. It must be connected to a
// database other than the template, since the template must have no sessions while it is copied.
type SubcloneDB interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// BlockCloningProbe holds host OpenZFS block-cloning readiness facts.
type BlockCloningProbe struct {
	ZFSVersion    string
	BlockCloning  string
	BcloneEnabled string
}

// JoeBenchmarkWarning explains why buffer-pool benchmarks must not run on sibling subclones.
func JoeBenchmarkWarning() string {
	return "subclones share one postgres instance, its shared_buffers and its page cache: " +
		"cold/warm buffer pool benchmarks (joe bot, explain (analyze, buffers)) on a sibling subclone " +
		"are skewed by the others, so run them on a dedicated zfs clone"
}

// SubcloneName returns the name of the k-th pre-created subclone.
func SubcloneName(k int) string {
	return "db_" + strconv.Itoa(k)
}

// ValidateSubcloneName checks a database name against the strict identifier grammar.
func ValidateSubcloneName(name string) error {
	if !subcloneNameRe.MatchString(name) {
		return fmt.Errorf("invalid database name %q: must match %s", name, subcloneNameRe.String())
	}

	return nil
}

// ValidateTemplateDB checks that name is a valid database identifier and not a protected system
// database (postgres, template0, template1) that must never be locked with allow_connections=false.
func ValidateTemplateDB(name string) error {
	if err := ValidateSubcloneName(name); err != nil {
		return fmt.Errorf("template: %w", err)
	}

	if protectedTemplateDBs[name] {
		return fmt.Errorf("refusing to lock system database %q as a subclone template", name)
	}

	return nil
}

// DedicatedTemplateDBName derives a dedicated immutable template database name (e.g. "app_template")
// from sourceDB so the clone's main working database stays unlocked and accepts connections.
func DedicatedTemplateDBName(sourceDB string) (string, error) {
	if err := ValidateSubcloneName(sourceDB); err != nil {
		return "", fmt.Errorf("source database: %w", err)
	}

	maxBase := maxPGIdentLen - len(templateDBSuffix)
	base := sourceDB

	if len(base) > maxBase {
		base = base[:maxBase]
	}

	name := base + templateDBSuffix
	if err := ValidateTemplateDB(name); err != nil {
		return "", err
	}

	return name, nil
}

// RootPoolName extracts the root ZFS pool name from a pool or dataset path
// (for example, "dblab_pool/dataset_1" becomes "dblab_pool").
func RootPoolName(pool string) string {
	pool = strings.TrimSpace(pool)
	if pool == "" {
		return ""
	}

	return strings.SplitN(pool, "/", 2)[0]
}

// MaintenanceDB returns the database to connect to while operating on targetDB.
func MaintenanceDB(targetDB string) string {
	if targetDB == maintenanceDBName {
		return altMaintenanceDBName
	}

	return maintenanceDBName
}

func quoteIdent(name string) string {
	return pgx.Identifier{name}.Sanitize()
}

func validatePair(targetDB, dbName string) error {
	if err := ValidateSubcloneName(targetDB); err != nil {
		return fmt.Errorf("template: %w", err)
	}

	if err := ValidateSubcloneName(dbName); err != nil {
		return err
	}

	if dbName == targetDB {
		return fmt.Errorf("subclone %q must differ from its template", dbName)
	}

	return nil
}

func terminateConnections(ctx context.Context, db SubcloneDB, dbName string) error {
	const query = "select pg_terminate_backend(pid) from pg_stat_activity " +
		"where datname = $1 and pid <> pg_backend_pid()"

	if _, err := db.Exec(ctx, query, dbName); err != nil {
		return fmt.Errorf("failed to terminate connections to %s: %w", dbName, err)
	}

	return nil
}

// LockTemplateDB disallows new connections to targetDB and terminates the existing ones, so it
// stays an immutable template inside the clone. System databases are refused.
func LockTemplateDB(ctx context.Context, db SubcloneDB, targetDB string) error {
	if err := ValidateTemplateDB(targetDB); err != nil {
		return err
	}

	stmt := fmt.Sprintf("alter database %s with allow_connections = false", quoteIdent(targetDB))
	if _, err := db.Exec(ctx, stmt); err != nil {
		return fmt.Errorf("failed to lock template %s: %w", targetDB, err)
	}

	return terminateConnections(ctx, db, targetDB)
}

// EnsureTemplateDB ensures dedicated templateDB exists (cloning it from sourceDB without locking
// sourceDB) and locks templateDB as an immutable template.
func EnsureTemplateDB(ctx context.Context, db SubcloneDB, sourceDB, templateDB string) error {
	if err := ValidateTemplateDB(templateDB); err != nil {
		return err
	}

	if err := validatePair(sourceDB, templateDB); err != nil {
		return err
	}

	exists, err := DatabaseExists(ctx, db, templateDB)
	if err != nil {
		return err
	}

	if !exists {
		if err := terminateConnections(ctx, db, sourceDB); err != nil {
			return err
		}

		if err := MintSubclone(ctx, db, sourceDB, templateDB); err != nil {
			return err
		}
	}

	return LockTemplateDB(ctx, db, templateDB)
}

// MintSubclone creates dbName as a block-cloned copy of targetDB. The two statements run separately
// because create database cannot run inside the implicit transaction of a multi-statement query.
func MintSubclone(ctx context.Context, db SubcloneDB, targetDB, dbName string) error {
	if err := validatePair(targetDB, dbName); err != nil {
		return err
	}

	if _, err := db.Exec(ctx, "set file_copy_method = clone"); err != nil {
		return fmt.Errorf(
			"failed to enable file_copy_method = clone (postgres %d+ required): %w",
			MinSubclonePGMajor, err,
		)
	}

	create := fmt.Sprintf(
		"create database %s template %s strategy = file_copy",
		quoteIdent(dbName), quoteIdent(targetDB),
	)

	if _, err := db.Exec(ctx, create); err != nil {
		return fmt.Errorf("failed to create subclone %s from %s: %w", dbName, targetDB, err)
	}

	return nil
}

// DropSubclone terminates the sessions of dbName and drops it.
func DropSubclone(ctx context.Context, db SubcloneDB, targetDB, dbName string) error {
	if err := validatePair(targetDB, dbName); err != nil {
		return err
	}

	if err := terminateConnections(ctx, db, dbName); err != nil {
		return err
	}

	stmt := fmt.Sprintf("drop database if exists %s with (force)", quoteIdent(dbName))
	if _, err := db.Exec(ctx, stmt); err != nil {
		return fmt.Errorf("failed to drop subclone %s: %w", dbName, err)
	}

	return nil
}

// ResetSubclone drops dbName and re-creates it from targetDB.
func ResetSubclone(ctx context.Context, db SubcloneDB, targetDB, dbName string) error {
	if err := DropSubclone(ctx, db, targetDB, dbName); err != nil {
		return err
	}

	return MintSubclone(ctx, db, targetDB, dbName)
}

// CountRelationFiles returns the number of files in the data directory of targetDB. Reading the
// directory needs superuser or pg_read_server_files, which the clone session user has.
func CountRelationFiles(ctx context.Context, db SubcloneDB, targetDB string) (int, error) {
	const query = "select count(*) from pg_ls_dir('base/' || " +
		"(select oid from pg_database where datname = $1))"

	var files int

	if err := db.QueryRow(ctx, query, targetDB).Scan(&files); err != nil {
		return 0, fmt.Errorf("failed to count relation files of %s: %w", targetDB, err)
	}

	return files, nil
}

// ServerMajor returns the PostgreSQL major version of the server.
func ServerMajor(ctx context.Context, db SubcloneDB) (int, error) {
	var versionNum int

	const query = "select current_setting('server_version_num')::int"
	if err := db.QueryRow(ctx, query).Scan(&versionNum); err != nil {
		return 0, fmt.Errorf("failed to read server version: %w", err)
	}

	return versionNum / versionNumPerMajor, nil
}

func checkRelationBudget(relationFiles, count, maxRelationFiles int) error {
	if count < 1 || count > MaxSubcloneCount {
		return fmt.Errorf("subclone count must be between 1 and %d, got %d", MaxSubcloneCount, count)
	}

	if maxRelationFiles <= 0 {
		maxRelationFiles = DefaultMaxRelationFiles
	}

	if total := relationFiles * count; total > maxRelationFiles {
		return fmt.Errorf(
			"%d subclones of a template with %d relation files add %d files, over the budget of %d; "+
				"lower the count or raise maxRelationFiles",
			count, relationFiles, total, maxRelationFiles,
		)
	}

	return nil
}

// DatabaseExists reports whether a database named dbName exists in pg_database.
func DatabaseExists(ctx context.Context, db SubcloneDB, dbName string) (bool, error) {
	var exists bool

	const query = "select exists (select 1 from pg_database where datname = $1)"
	if err := db.QueryRow(ctx, query, dbName).Scan(&exists); err != nil {
		return false, fmt.Errorf("failed to check database %s: %w", dbName, err)
	}

	return exists, nil
}

// PreCreateSubclones locks targetDB and mints db_1..db_count, keeping the ones that already exist.
func PreCreateSubclones(
	ctx context.Context, db SubcloneDB, targetDB string, count, maxRelFiles int,
) ([]string, error) {
	return PreCreateSubclonesWithHook(ctx, db, targetDB, count, maxRelFiles, nil)
}

// PreCreateSubclonesWithHook locks targetDB and mints db_1..db_count, invoking onCreated
// immediately after each subclone is ready so callers can register it without leaving orphans on
// partial failure.
func PreCreateSubclonesWithHook(
	ctx context.Context, db SubcloneDB, targetDB string, count, maxRelFiles int,
	onCreated func(name string),
) ([]string, error) {
	if err := ValidateTemplateDB(targetDB); err != nil {
		return nil, err
	}

	if err := checkRelationBudget(0, count, maxRelFiles); err != nil {
		return nil, err
	}

	files, err := CountRelationFiles(ctx, db, targetDB)
	if err != nil {
		return nil, err
	}

	if err := checkRelationBudget(files, count, maxRelFiles); err != nil {
		return nil, err
	}

	if err := LockTemplateDB(ctx, db, targetDB); err != nil {
		return nil, err
	}

	names := make([]string, 0, count)

	for k := 1; k <= count; k++ {
		name := SubcloneName(k)

		exists, err := DatabaseExists(ctx, db, name)
		if err != nil {
			return names, err
		}

		if !exists {
			if err := MintSubclone(ctx, db, targetDB, name); err != nil {
				return names, err
			}
		}

		names = append(names, name)

		if onCreated != nil {
			onCreated(name)
		}
	}

	return names, nil
}

// ZFSVersion is an OpenZFS release number.
type ZFSVersion struct {
	Major, Minor, Patch int
}

// ParseZFSVersion extracts the host kernel module version (zfs-kmod-<ver>) from `zfs version`
// output, falling back to userland version only when zfs-kmod- is absent.
func ParseZFSVersion(out string) (ZFSVersion, error) {
	m := zfsKmodVersionRe.FindStringSubmatch(out)
	if m == nil {
		m = zfsVersionRe.FindStringSubmatch(out)
	}

	if m == nil {
		return ZFSVersion{}, fmt.Errorf("cannot parse zfs version from %q", strings.TrimSpace(out))
	}

	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	patch, _ := strconv.Atoi(m[3])

	return ZFSVersion{Major: major, Minor: minor, Patch: patch}, nil
}

// Less reports whether v is older than o.
func (v ZFSVersion) Less(o ZFSVersion) bool {
	if v.Major != o.Major {
		return v.Major < o.Major
	}

	if v.Minor != o.Minor {
		return v.Minor < o.Minor
	}

	return v.Patch < o.Patch
}

// String formats the OpenZFS version as "major.minor.patch".
func (v ZFSVersion) String() string {
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
}

// SubclonePreflightInput carries the facts the subclone pre-flight check decides on.
type SubclonePreflightInput struct {
	PGMajor          int
	ZFSVersion       string
	BlockCloning     string
	BcloneEnabled    string
	RelationFiles    int
	Count            int
	MaxRelationFiles int
	RecordSize       int
}

// SubclonePreflight verifies that subclones can be block-cloned safely and returns warnings for
// settings that work but are not recommended.
func SubclonePreflight(in SubclonePreflightInput) ([]string, error) {
	warnings := make([]string, 0)

	if in.PGMajor < MinSubclonePGMajor {
		return nil, fmt.Errorf(
			"subclones need postgres %d+ for file_copy_method = clone, the clone runs %d",
			MinSubclonePGMajor, in.PGMajor,
		)
	}

	zfsVersion, err := ParseZFSVersion(in.ZFSVersion)
	if err != nil {
		return nil, err
	}

	if zfsVersion.Less(minZFSVersion) {
		return nil, fmt.Errorf(
			"subclones need openzfs %s+ for safe block cloning, found %s",
			minZFSVersion, zfsVersion,
		)
	}

	if zfsVersion.Less(recommendedZFSVersion) {
		warnings = append(warnings,
			fmt.Sprintf("openzfs %s works, 2.3+ is recommended for block cloning", zfsVersion))
	}

	state := strings.TrimSpace(in.BlockCloning)
	if state != blockCloningEnabled && state != blockCloningActive {
		return nil, fmt.Errorf(
			"pool feature@block_cloning is %q; run `zpool upgrade` or set feature@block_cloning=enabled",
			state,
		)
	}

	if isBcloneDisabled(in.BcloneEnabled) {
		warnings = append(warnings,
			"zfs kernel parameter zfs_bclone_enabled is disabled: "+
				"block cloning is off in the kernel module and file_copy will fall back to full copies")
	}

	if in.RecordSize != 0 &&
		(in.RecordSize < minRecordSize || in.RecordSize > maxRecordSize || in.RecordSize&(in.RecordSize-1) != 0) {
		return nil, fmt.Errorf(
			"recordsize %d must be a power of two between %d and %d",
			in.RecordSize, minRecordSize, maxRecordSize,
		)
	}

	if in.RecordSize > largeRecordSize {
		warnings = append(warnings, fmt.Sprintf(
			"recordsize %d is over 128k: each write to a cloned block copies a whole record",
			in.RecordSize,
		))
	}

	if err := checkRelationBudget(in.RelationFiles, in.Count, in.MaxRelationFiles); err != nil {
		return nil, err
	}

	return warnings, nil
}

func isBcloneDisabled(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "0", "false", "off":
		return true
	default:
		return false
	}
}

func readBcloneEnabled(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(data))
}

// ProbeBlockCloning reads the OpenZFS version, pool feature@block_cloning state (using the root
// pool name extracted from pool), and the kernel zfs_bclone_enabled parameter when available.
func ProbeBlockCloning(runner runners.StreamRunner, pool string) (BlockCloningProbe, error) {
	rootPool := RootPoolName(pool)
	if !validPoolNameRe.MatchString(rootPool) {
		return BlockCloningProbe{}, fmt.Errorf("invalid zfs pool name %q", pool)
	}

	client := zfscmd.New(runner)

	version, err := client.Version(context.Background())
	if err != nil {
		return BlockCloningProbe{}, fmt.Errorf("failed to read zfs version: %w", err)
	}

	properties, err := client.PoolGet(context.Background(), rootPool, blockCloningFeature)
	if err != nil {
		return BlockCloningProbe{}, fmt.Errorf("failed to read %s of %s: %w", blockCloningFeature, rootPool, err)
	}

	if len(properties) != 1 {
		return BlockCloningProbe{}, fmt.Errorf("zpool reported %d values for %s of %s", len(properties), blockCloningFeature, rootPool)
	}

	return BlockCloningProbe{
		ZFSVersion:    version,
		BlockCloning:  properties[0].Raw,
		BcloneEnabled: readBcloneEnabled(bcloneParamPath),
	}, nil
}

// ConnectToCloneDB returns a new connection to dbName inside the clone identified by cloneID.
func (c *Base) ConnectToCloneDB(ctx context.Context, cloneID, dbName string) (*pgx.Conn, error) {
	w, ok := c.findWrapper(cloneID)
	if !ok || w.Session == nil {
		return nil, models.New(models.ErrCodeNotFound, "clone not found")
	}

	port := strconv.FormatUint(uint64(w.Session.Port), 10)
	connStr := connectionString(w.Session.SocketHost, port, w.Session.User, dbName)

	return pgx.Connect(ctx, connStr)
}

// SubcloneDSN returns the connection string users reach subclone dbName with.
func SubcloneDSN(clone *models.Clone, dbName string) string {
	cloneDB := clone.DB
	cloneDB.DBName = dbName

	return cloneConnStr(cloneDB)
}

// ErrSubcloneNotFound is returned for a subclone the registry does not know.
var ErrSubcloneNotFound = errors.New("subclone not found")

type subcloneLockEntry struct {
	mu   sync.Mutex
	refs int
}

// SubcloneRegistry tracks subclones per clone and serializes per-subclone mutations.
type SubcloneRegistry struct {
	mu        sync.RWMutex
	subclones map[string]map[string]models.SubcloneInfo
	locksMu   sync.Mutex
	locks     map[string]*subcloneLockEntry
}

// NewSubcloneRegistry creates an empty registry.
func NewSubcloneRegistry() *SubcloneRegistry {
	return &SubcloneRegistry{
		subclones: make(map[string]map[string]models.SubcloneInfo),
		locks:     make(map[string]*subcloneLockEntry),
	}
}

// LockSubclone acquires a per-(cloneID, name) mutex to serialize concurrent operations
// (such as reset and delete) on the same subclone. Callers must call the returned unlock func.
func (r *SubcloneRegistry) LockSubclone(cloneID, name string) func() {
	key := cloneID + "/" + name

	r.locksMu.Lock()
	if r.locks == nil {
		r.locks = make(map[string]*subcloneLockEntry)
	}

	entry, ok := r.locks[key]
	if !ok {
		entry = &subcloneLockEntry{}
		r.locks[key] = entry
	}

	entry.refs++
	r.locksMu.Unlock()

	entry.mu.Lock()

	return func() {
		entry.mu.Unlock()

		r.locksMu.Lock()
		entry.refs--

		if entry.refs == 0 {
			delete(r.locks, key)
		}

		r.locksMu.Unlock()
	}
}

// Put records a subclone, replacing an existing record with the same name.
func (r *SubcloneRegistry) Put(info models.SubcloneInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.subclones[info.CloneID] == nil {
		r.subclones[info.CloneID] = make(map[string]models.SubcloneInfo)
	}

	r.subclones[info.CloneID][info.Name] = info
}

// Get returns a subclone record.
func (r *SubcloneRegistry) Get(cloneID, name string) (models.SubcloneInfo, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	info, ok := r.subclones[cloneID][name]
	if !ok {
		return models.SubcloneInfo{}, ErrSubcloneNotFound
	}

	return info, nil
}

// List returns the subclones of a clone sorted by creation time, then name.
func (r *SubcloneRegistry) List(cloneID string) []models.SubcloneInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()

	list := make([]models.SubcloneInfo, 0, len(r.subclones[cloneID]))
	for _, info := range r.subclones[cloneID] {
		list = append(list, info)
	}

	sort.Slice(list, func(i, j int) bool {
		if !list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].CreatedAt.Before(list[j].CreatedAt)
		}

		return list[i].Name < list[j].Name
	})

	return list
}

// Delete forgets a subclone.
func (r *SubcloneRegistry) Delete(cloneID, name string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.subclones[cloneID], name)
}

// DeleteClone forgets all subclones belonging to cloneID.
func (r *SubcloneRegistry) DeleteClone(cloneID string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.subclones, cloneID)
}

// Touch updates the creation time of a subclone after a reset.
func (r *SubcloneRegistry) Touch(cloneID, name string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if info, ok := r.subclones[cloneID][name]; ok {
		info.CreatedAt = at
		r.subclones[cloneID][name] = info
	}
}
