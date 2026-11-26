/*
2026 © Postgres.ai
*/

package srv

import (
	"os"
	"path"
	"slices"
	"strconv"

	"github.com/gorilla/mux"

	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/probe"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	v5 "gitlab.com/postgres-ai/database-lab/v3/internal/srv/v5"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/util"
	"gitlab.com/postgres-ai/database-lab/v3/version"
)

// registerV5API mounts the DBLab 5 API under /api/v5. Every route registered on r before this call
// is served there too, wrapped in the response envelope, so it has to run after the API routes and
// before the static file routes. An endpoint that exists only in the v5 contract is registered
// here, on the value Mount returns.
func (s *Server) registerV5API(r *mux.Router, authMW *mw.Auth) {
	s.v5API = v5.Mount(r, v5.Config{
		Authorize: authMW.Authorized,
		Engine:    s.v5EngineInfo,
		Runtime:   s.v5Runtime,
	})
}

func (s *Server) v5EngineInfo() v5.EngineInfo {
	info := v5.EngineInfo{Version: version.GetVersion()}

	if s.engProps != nil {
		info.Edition = s.engProps.GetEdition()
	}

	return info
}

// v5Runtime reports the facts the capability report depends on: the PostgreSQL the clones run and
// the storage pools.
func (s *Server) v5Runtime() v5.Runtime {
	runtime := v5.Runtime{Postgres: v5.PostgresRuntime{SupportedMajors: supportedPostgresMajors()}}

	if s.provisioner == nil {
		return runtime
	}

	runtime.Postgres.DockerImage = s.provisioner.ContainerOptions().DockerImage

	if major, ok := probe.MajorFromImage(runtime.Postgres.DockerImage); ok {
		runtime.Postgres.Major = major
	}

	if upgrade := s.cloneUpgradeStatus(); upgrade.Available {
		runtime.Postgres.CloneUpgradeTarget = upgrade.TargetVersion
	}

	for _, entry := range s.provisioner.GetPoolEntryList() {
		runtime.Pools = append(runtime.Pools, v5.PoolRuntime{Name: entry.Name, Mode: entry.Mode, Status: string(entry.Status)})
	}

	return runtime
}

// supportedPostgresMajors lists the PostgreSQL majors the engine ships a default configuration
// for, in ascending order. The directory is the same one a clone is configured from, so the list
// cannot drift from what the engine can actually run.
func supportedPostgresMajors() []int {
	majors := []int{}

	configPath, err := util.GetStandardConfigPath(path.Join("postgres", "default"))
	if err != nil {
		return majors
	}

	entries, err := os.ReadDir(configPath)
	if err != nil {
		return majors
	}

	for _, entry := range entries {
		major, err := strconv.Atoi(entry.Name())
		if err != nil || !entry.IsDir() {
			continue
		}

		majors = append(majors, major)
	}

	slices.Sort(majors)

	return majors
}
