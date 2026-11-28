/*
2026 © Postgres.ai
*/

package supabase

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AlekSi/pointer"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/jackc/pgx/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultContainerStopTimeoutSec = 10
	kongConfigDirPerm              = 0o755
	kongConfigFilePerm             = 0o644
	kongConfigFileName             = "kong.yml"
	kongStateSubdir                = "supabase-kong"
	extraContainerLabelSlots       = 3
	containerStateRunning          = "running"

	// DefaultStateRoot is the directory an engine keeps its Supabase state under when it exists.
	DefaultStateRoot = "/var/lib/dblab"

	// DefaultMaxActiveStacks caps the number of concurrent active Supabase companion stacks.
	DefaultMaxActiveStacks = 32
)

var (
	// ErrStackNotFound indicates no Supabase companion stack is registered for the requested branch.
	ErrStackNotFound = errors.New("supabase stack not found for branch")
	// ErrMaxActiveStacksReached indicates the server-side cap on concurrent active Supabase stacks was reached.
	ErrMaxActiveStacksReached = errors.New("maximum concurrent active supabase stacks reached")

	errDockerClientNotInit = errors.New("docker client is not initialized")
)

// ContainerInfo reports minimal runtime inspection state for a managed companion container.
type ContainerInfo struct {
	ID             string
	Name           string
	State          string
	Running        bool
	Image          string
	Networks       []string
	NetworkAliases map[string][]string
	Labels         map[string]string
}

// ContainerRuntime abstracts container and network operations so the orchestrator
// runs against Docker in production and against an in-memory mock in tests.
type ContainerRuntime interface {
	EnsureNetwork(ctx context.Context, name string) error
	EnsureRunning(ctx context.Context, spec ContainerSpec) (ContainerInfo, error)
	StopAndRemove(ctx context.Context, name string) error
	Inspect(ctx context.Context, name string) (ContainerInfo, bool, error)
}

// InternalNetworkRuntime is an optional ContainerRuntime capability for creating
// zero-egress Docker bridge networks (internal: true) and attaching/detaching
// existing containers (such as the branch Postgres clone) to them.
type InternalNetworkRuntime interface {
	EnsureInternalNetwork(ctx context.Context, name string) error
	ConnectContainerToNetwork(ctx context.Context, containerName, networkName string, aliases []string) error
	DisconnectContainerFromNetwork(ctx context.Context, containerName, networkName string) error
}

type networkRemover interface {
	RemoveNetwork(ctx context.Context, name string) error
}

// KongReloader is an optional ContainerRuntime capability for signaling or reloading
// the shared Kong gateway after its declarative kong.yml configuration changes on disk.
type KongReloader interface {
	ReloadSharedKong(ctx context.Context, containerName string) error
}

// SQLExecutor runs branch-local SQL statements (such as installing safe side-effect sinks).
type SQLExecutor interface {
	ExecSQL(ctx context.Context, connStr, sql string) error
}

// PGXExecutor executes SQL directly against a Postgres branch clone via pgx/v5.
type PGXExecutor struct{}

// ExecSQL opens a short-lived Postgres connection and executes the SQL script.
func (PGXExecutor) ExecSQL(ctx context.Context, connStr, sql string) error {
	if strings.TrimSpace(connStr) == "" {
		return fmt.Errorf("database connection string must not be empty")
	}

	conn, err := pgx.Connect(ctx, connStr)
	if err != nil {
		return fmt.Errorf("connect to branch database: %w", err)
	}

	defer func() { _ = conn.Close(ctx) }()

	if _, err := conn.Exec(ctx, sql); err != nil {
		return fmt.Errorf("execute branch sql: %w", err)
	}

	return nil
}

// DockerRuntime implements ContainerRuntime using the Moby/Docker Engine client.
type DockerRuntime struct {
	cli *client.Client
}

// NewDockerRuntime wraps a Docker Engine client.
func NewDockerRuntime(cli *client.Client) *DockerRuntime {
	return &DockerRuntime{cli: cli}
}

func buildDockerNetworkCreateOptions(internal bool) client.NetworkCreateOptions {
	labels := map[string]string{
		"dblab.supabase.managed": strTrue,
	}
	if internal {
		labels["dblab.pii.isolated"] = strTrue
	}

	return client.NetworkCreateOptions{
		Driver:     "bridge",
		Internal:   internal,
		Attachable: true,
		Labels:     labels,
	}
}

// EnsureNetwork creates the Docker bridge network if it does not already exist.
func (d *DockerRuntime) EnsureNetwork(ctx context.Context, name string) error {
	return d.ensureNetwork(ctx, name, false)
}

// EnsureInternalNetwork creates a zero-egress Docker bridge network (internal: true) if it does not exist.
func (d *DockerRuntime) EnsureInternalNetwork(ctx context.Context, name string) error {
	return d.ensureNetwork(ctx, name, true)
}

// IsNetworkInternal reports whether the Docker network is configured with internal=true.
func (d *DockerRuntime) IsNetworkInternal(ctx context.Context, name string) (bool, error) {
	if d == nil || d.cli == nil {
		return false, errDockerClientNotInit
	}

	inspected, err := d.cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err != nil {
		return false, fmt.Errorf("inspect docker network %q: %w", name, err)
	}

	return inspected.Network.Internal, nil
}

func (d *DockerRuntime) ensureNetwork(ctx context.Context, name string, internal bool) error {
	if d == nil || d.cli == nil {
		return errDockerClientNotInit
	}

	if inspected, err := d.cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{}); err == nil {
		if internal && !inspected.Network.Internal {
			return fmt.Errorf(
				"docker network %q already exists with internal=false; refusing to attach PII-isolated stack to non-internal network",
				name,
			)
		}

		return nil
	}

	_, err := d.cli.NetworkCreate(ctx, name, buildDockerNetworkCreateOptions(internal))
	if err != nil {
		return fmt.Errorf("create docker network %q: %w", name, err)
	}

	return nil
}

// ReloadSharedKong triggers a best-effort declarative config reload in the shared Kong container
// via `kong reload` exec with SIGHUP fallback.
func (d *DockerRuntime) ReloadSharedKong(ctx context.Context, containerName string) error {
	if d == nil || d.cli == nil {
		return errDockerClientNotInit
	}

	execRes, err := d.cli.ExecCreate(ctx, containerName, client.ExecCreateOptions{
		Cmd: []string{"kong", "reload"},
	})
	if err == nil {
		if _, startErr := d.cli.ExecStart(ctx, execRes.ID, client.ExecStartOptions{Detach: true}); startErr == nil {
			return nil
		}
	}

	if _, killErr := d.cli.ContainerKill(ctx, containerName, client.ContainerKillOptions{
		Signal: "HUP",
	}); killErr != nil {
		return fmt.Errorf("reload shared kong container %q: %w", containerName, killErr)
	}

	return nil
}

// ConnectContainerToNetwork attaches an existing container (such as a branch Postgres clone)
// to networkName with optional DNS aliases. Existing attachments are tolerated idempotently.
func (d *DockerRuntime) ConnectContainerToNetwork(
	ctx context.Context,
	containerName, networkName string,
	aliases []string,
) error {
	if d == nil || d.cli == nil {
		return errDockerClientNotInit
	}

	if strings.TrimSpace(containerName) == "" || strings.TrimSpace(networkName) == "" {
		return fmt.Errorf("container name and network name must not be empty")
	}

	var endpointCfg *network.EndpointSettings
	if len(aliases) > 0 {
		endpointCfg = &network.EndpointSettings{
			Aliases: append([]string(nil), aliases...),
		}
	}

	_, err := d.cli.NetworkConnect(ctx, networkName, client.NetworkConnectOptions{
		Container:      containerName,
		EndpointConfig: endpointCfg,
	})
	if err != nil {
		if isAlreadyConnectedToNetworkErr(err) {
			return nil
		}

		return fmt.Errorf("connect container %q to network %q: %w", containerName, networkName, err)
	}

	return nil
}

// DisconnectContainerFromNetwork detaches containerName from networkName.
// Missing containers, missing networks, or already-detached containers are tolerated idempotently.
func (d *DockerRuntime) DisconnectContainerFromNetwork(
	ctx context.Context,
	containerName, networkName string,
) error {
	if d == nil || d.cli == nil {
		return errDockerClientNotInit
	}

	if strings.TrimSpace(containerName) == "" || strings.TrimSpace(networkName) == "" {
		return fmt.Errorf("container name and network name must not be empty")
	}

	_, err := d.cli.NetworkDisconnect(ctx, networkName, client.NetworkDisconnectOptions{
		Container: containerName,
		Force:     false,
	})
	if err != nil {
		if cerrdefs.IsNotFound(err) || isNotConnectedToNetworkErr(err) {
			return nil
		}

		return fmt.Errorf("disconnect container %q from network %q: %w", containerName, networkName, err)
	}

	return nil
}

// RemoveNetwork deletes an existing Docker bridge network if present.
func (d *DockerRuntime) RemoveNetwork(ctx context.Context, name string) error {
	if d == nil || d.cli == nil {
		return errDockerClientNotInit
	}

	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("network name must not be empty")
	}

	_, err := d.cli.NetworkRemove(ctx, name, client.NetworkRemoveOptions{})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove docker network %q: %w", name, err)
	}

	return nil
}

func isAlreadyConnectedToNetworkErr(err error) bool {
	if err == nil {
		return false
	}

	return strings.Contains(strings.ToLower(err.Error()), "already exists in network")
}

func isNotConnectedToNetworkErr(err error) bool {
	if err == nil {
		return false
	}

	lower := strings.ToLower(err.Error())

	return strings.Contains(lower, "is not connected to network") || strings.Contains(lower, "not found")
}

func ensureContainerLabels(spec ContainerSpec) map[string]string {
	labels := make(map[string]string, len(spec.Labels)+extraContainerLabelSlots)
	for k, v := range spec.Labels {
		labels[k] = v
	}

	if _, ok := labels[LabelContainerNetwork]; !ok && spec.Network != "" {
		labels[LabelContainerNetwork] = spec.Network
	}

	if _, ok := labels[LabelContainerPIIIsolated]; !ok {
		labels[LabelContainerPIIIsolated] = strconv.FormatBool(spec.Internal)
	}

	labels[LabelContainerSpecHash] = ComputeContainerSpecHash(spec)

	return labels
}

func desiredPIIIsolatedLabel(spec ContainerSpec) string {
	if v, ok := spec.Labels[LabelContainerPIIIsolated]; ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}

	return strconv.FormatBool(spec.Internal)
}

func containerMatchesSpec(info ContainerInfo, spec ContainerSpec) bool {
	if desiredImg := strings.TrimSpace(spec.Image); desiredImg != "" && strings.TrimSpace(info.Image) != desiredImg {
		return false
	}

	if info.Labels[LabelContainerPIIIsolated] != desiredPIIIsolatedLabel(spec) {
		return false
	}

	if spec.Network != "" {
		if info.Labels[LabelContainerNetwork] != spec.Network {
			return false
		}

		if len(info.Networks) != 1 || info.Networks[0] != spec.Network {
			return false
		}
	}

	if info.Labels[LabelContainerSpecHash] != ComputeContainerSpecHash(spec) {
		return false
	}

	return true
}

// buildDockerContainerCreateOptions translates a ContainerSpec into Moby ContainerCreateOptions
// with strict memory caps, bind mounts, extra hosts, loopback port bindings, and network aliases.
func buildDockerContainerCreateOptions(spec ContainerSpec) client.ContainerCreateOptions {
	portBindings := network.PortMap{}
	exposedPorts := network.PortSet{}

	if spec.ExposedPort > 0 {
		p := network.MustParsePort(fmt.Sprintf("%d/tcp", spec.ExposedPort))
		exposedPorts[p] = struct{}{}

		if spec.HostPort > 0 {
			portBindings[p] = []network.PortBinding{
				{
					HostIP:   netip.MustParseAddr("127.0.0.1"),
					HostPort: strconv.Itoa(spec.HostPort),
				},
			}
		}
	}

	mounts := make([]mount.Mount, 0, len(spec.Mounts))
	for _, m := range spec.Mounts {
		mounts = append(mounts, mount.Mount{
			Type:     mount.TypeBind,
			Source:   m.Source,
			Target:   m.Target,
			ReadOnly: m.ReadOnly,
		})
	}

	cfg := &container.Config{
		Image:        spec.Image,
		Env:          sortedEnvSlice(spec.Env),
		Cmd:          spec.Cmd,
		Labels:       ensureContainerLabels(spec),
		ExposedPorts: exposedPorts,
	}

	extraHosts := spec.ExtraHosts
	if spec.Internal {
		extraHosts = nil
	}

	hostCfg := &container.HostConfig{
		PortBindings: portBindings,
		Mounts:       mounts,
		ExtraHosts:   extraHosts,
		Privileged:   false,
		Resources: container.Resources{
			Memory:     spec.MemoryLimitBytes,
			MemorySwap: spec.MemoryLimitBytes,
		},
	}

	netCfg := &network.NetworkingConfig{}
	if spec.Network != "" {
		netCfg.EndpointsConfig = map[string]*network.EndpointSettings{
			spec.Network: {
				Aliases: spec.NetworkAliases,
			},
		}
	}

	return client.ContainerCreateOptions{
		Name:             spec.Name,
		Config:           cfg,
		HostConfig:       hostCfg,
		NetworkingConfig: netCfg,
	}
}

// EnsureRunning creates (if missing) and starts a container with the exact memory limits,
// mounts, extra hosts, and environment configured in spec. When an existing container's
// network, PII-isolation label, or image drifts from spec, it is stopped, removed, and recreated.
func (d *DockerRuntime) EnsureRunning(ctx context.Context, spec ContainerSpec) (ContainerInfo, error) {
	if d == nil || d.cli == nil {
		return ContainerInfo{}, fmt.Errorf("docker client is not initialized")
	}

	if info, exists, err := d.Inspect(ctx, spec.Name); err == nil && exists {
		if containerMatchesSpec(info, spec) {
			if !info.Running {
				if _, err := d.cli.ContainerStart(ctx, info.ID, client.ContainerStartOptions{}); err != nil {
					return ContainerInfo{}, fmt.Errorf("start container %q: %w", spec.Name, err)
				}

				info.Running = true
				info.State = containerStateRunning
			}

			return info, nil
		}

		if err := d.StopAndRemove(ctx, spec.Name); err != nil {
			return ContainerInfo{}, fmt.Errorf("remove drifted container %q: %w", spec.Name, err)
		}
	}

	labels := ensureContainerLabels(spec)

	created, err := d.cli.ContainerCreate(ctx, buildDockerContainerCreateOptions(spec))
	if err != nil {
		return ContainerInfo{}, fmt.Errorf("create container %q: %w", spec.Name, err)
	}

	if _, err := d.cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return ContainerInfo{}, fmt.Errorf("start container %q: %w", spec.Name, err)
	}

	var nets []string
	if spec.Network != "" {
		nets = []string{spec.Network}
	}

	return ContainerInfo{
		ID:       created.ID,
		Name:     spec.Name,
		State:    containerStateRunning,
		Running:  true,
		Image:    spec.Image,
		Networks: nets,
		Labels:   labels,
	}, nil
}

// StopAndRemove stops and force-removes a container if it exists.
func (d *DockerRuntime) StopAndRemove(ctx context.Context, name string) error {
	if d == nil || d.cli == nil {
		return fmt.Errorf("docker client is not initialized")
	}

	_, err := d.cli.ContainerStop(ctx, name, client.ContainerStopOptions{
		Timeout: pointer.ToInt(defaultContainerStopTimeoutSec),
	})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("stop container %q: %w", name, err)
	}

	_, err = d.cli.ContainerRemove(ctx, name, client.ContainerRemoveOptions{
		RemoveVolumes: true,
		Force:         true,
	})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove container %q: %w", name, err)
	}

	return nil
}

// Inspect checks whether a container exists and whether it is running.
func (d *DockerRuntime) Inspect(ctx context.Context, name string) (ContainerInfo, bool, error) {
	if d == nil || d.cli == nil {
		return ContainerInfo{}, false, fmt.Errorf("docker client is not initialized")
	}

	res, err := d.cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return ContainerInfo{}, false, nil
		}

		return ContainerInfo{}, false, fmt.Errorf("inspect container %q: %w", name, err)
	}

	state := "unknown"
	running := false

	if res.Container.State != nil {
		state = string(res.Container.State.Status)
		running = res.Container.State.Running
	}

	img := res.Container.Image

	var labels map[string]string

	if res.Container.Config != nil {
		if res.Container.Config.Image != "" {
			img = res.Container.Config.Image
		}

		if len(res.Container.Config.Labels) > 0 {
			labels = make(map[string]string, len(res.Container.Config.Labels))
			for k, v := range res.Container.Config.Labels {
				labels[k] = v
			}
		}
	}

	var (
		nets       []string
		netAliases map[string][]string
	)

	if res.Container.NetworkSettings != nil && len(res.Container.NetworkSettings.Networks) > 0 {
		nets = make([]string, 0, len(res.Container.NetworkSettings.Networks))
		netAliases = make(map[string][]string, len(res.Container.NetworkSettings.Networks))

		for netName, ep := range res.Container.NetworkSettings.Networks {
			nets = append(nets, netName)

			if ep != nil && len(ep.Aliases) > 0 {
				netAliases[netName] = append([]string(nil), ep.Aliases...)
			}
		}

		sort.Strings(nets)
	}

	return ContainerInfo{
		ID:             res.Container.ID,
		Name:           name,
		State:          state,
		Running:        running,
		Image:          img,
		Networks:       nets,
		NetworkAliases: netAliases,
		Labels:         labels,
	}, true, nil
}

// MemoryRuntime is a thread-safe in-memory ContainerRuntime used by unit tests and dry-run modes.
type MemoryRuntime struct {
	mu                 sync.RWMutex
	networks           map[string]bool
	internalNetworks   map[string]bool
	networkAttachments map[string]map[string][]string
	containers         map[string]memoryContainer
	recreated          map[string]int
	kongReloads        map[string]int
	nextSeq            int
	FailOnStart        map[string]error
	FailOnRemove       map[string]error
	FailOnConnect      map[string]error
	FailOnDisconnect   map[string]error
	FailOnInspect      map[string]error
	FailOnRemoveNet    map[string]error
	IgnoreDisconnect   map[string]bool
	// VanishOnConnect names containers that disappear between an inspection and the next attempt
	// to connect them to a network: the attempt removes the container and fails as docker does
	// for a missing one.
	VanishOnConnect map[string]bool
}

type memoryContainer struct {
	spec ContainerSpec
	info ContainerInfo
}

// NewMemoryRuntime creates a fresh in-memory ContainerRuntime.
func NewMemoryRuntime() *MemoryRuntime {
	return &MemoryRuntime{
		networks:           make(map[string]bool),
		internalNetworks:   make(map[string]bool),
		networkAttachments: make(map[string]map[string][]string),
		containers:         make(map[string]memoryContainer),
		recreated:          make(map[string]int),
		kongReloads:        make(map[string]int),
		FailOnStart:        make(map[string]error),
		FailOnRemove:       make(map[string]error),
		FailOnConnect:      make(map[string]error),
		FailOnDisconnect:   make(map[string]error),
		FailOnInspect:      make(map[string]error),
		FailOnRemoveNet:    make(map[string]error),
		IgnoreDisconnect:   make(map[string]bool),
		VanishOnConnect:    make(map[string]bool),
	}
}

// EnsureNetwork records the network in memory.
func (m *MemoryRuntime) EnsureNetwork(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.networks[name] = true

	return nil
}

// EnsureInternalNetwork records a zero-egress internal network in memory, failing closed
// if name already exists as a non-internal network.
func (m *MemoryRuntime) EnsureInternalNetwork(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.networks[name] && !m.internalNetworks[name] {
		return fmt.Errorf(
			"docker network %q already exists with internal=false; refusing to attach PII-isolated stack to non-internal network",
			name,
		)
	}

	m.networks[name] = true
	m.internalNetworks[name] = true

	return nil
}

// ReloadSharedKong records a declarative config reload signal for containerName.
func (m *MemoryRuntime) ReloadSharedKong(_ context.Context, containerName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.kongReloads[containerName]++

	return nil
}

// KongReloadCount returns the number of ReloadSharedKong calls recorded for containerName.
func (m *MemoryRuntime) KongReloadCount(containerName string) int {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.kongReloads[containerName]
}

// HasNetwork reports whether name currently exists in the in-memory runtime.
func (m *MemoryRuntime) HasNetwork(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.networks[name]
}

// IsInternalNetwork reports whether name was created as a zero-egress internal network.
func (m *MemoryRuntime) IsInternalNetwork(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.internalNetworks[name]
}

// IsNetworkInternal implements networkInspector for MemoryRuntime.
func (m *MemoryRuntime) IsNetworkInternal(_ context.Context, name string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.internalNetworks[name], nil
}

// ConnectContainerToNetwork records an attached container and its DNS aliases on networkName.
func (m *MemoryRuntime) ConnectContainerToNetwork(
	_ context.Context,
	containerName, networkName string,
	aliases []string,
) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if strings.TrimSpace(containerName) == "" || strings.TrimSpace(networkName) == "" {
		return fmt.Errorf("container name and network name must not be empty")
	}

	if err := m.FailOnConnect[containerName]; err != nil {
		return err
	}

	if m.VanishOnConnect[containerName] {
		delete(m.VanishOnConnect, containerName)
		delete(m.containers, containerName)

		return fmt.Errorf("connect container %q to network %q: %w", containerName, networkName, cerrdefs.ErrNotFound)
	}

	if m.networkAttachments[networkName] == nil {
		m.networkAttachments[networkName] = make(map[string][]string)
	}

	m.networkAttachments[networkName][containerName] = append([]string(nil), aliases...)

	if c, ok := m.containers[containerName]; ok {
		found := false

		for _, n := range c.info.Networks {
			if n == networkName {
				found = true

				break
			}
		}

		if !found {
			c.info.Networks = append(c.info.Networks, networkName)
			sort.Strings(c.info.Networks)
			m.containers[containerName] = c
		}
	}

	return nil
}

// DisconnectContainerFromNetwork removes containerName's attachment from networkName.
func (m *MemoryRuntime) DisconnectContainerFromNetwork(_ context.Context, containerName, networkName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.FailOnDisconnect[containerName]; err != nil {
		return err
	}

	if err := m.FailOnDisconnect[networkName]; err != nil {
		return err
	}

	if m.IgnoreDisconnect[networkName] || m.IgnoreDisconnect[containerName] {
		return nil
	}

	if attached, ok := m.networkAttachments[networkName]; ok {
		delete(attached, containerName)

		if len(attached) == 0 {
			delete(m.networkAttachments, networkName)
		}
	}

	if c, ok := m.containers[containerName]; ok {
		filtered := make([]string, 0, len(c.info.Networks))

		for _, n := range c.info.Networks {
			if n != networkName {
				filtered = append(filtered, n)
			}
		}

		c.info.Networks = filtered
		m.containers[containerName] = c
	}

	return nil
}

// RemoveNetwork deletes an in-memory network and its attachment table.
func (m *MemoryRuntime) RemoveNetwork(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.FailOnRemoveNet[name]; err != nil {
		return err
	}

	delete(m.networks, name)
	delete(m.internalNetworks, name)
	delete(m.networkAttachments, name)

	return nil
}

// NetworkAliasesFor reports whether containerName is attached to networkName and returns a copy of its aliases.
func (m *MemoryRuntime) NetworkAliasesFor(networkName, containerName string) ([]string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	attached, ok := m.networkAttachments[networkName]
	if !ok {
		return nil, false
	}

	aliases, exists := attached[containerName]
	if !exists {
		return nil, false
	}

	return append([]string(nil), aliases...), true
}

// ConnectedContainers returns a sorted list of external containers currently attached to networkName.
func (m *MemoryRuntime) ConnectedContainers(networkName string) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	attached := m.networkAttachments[networkName]
	if len(attached) == 0 {
		return nil
	}

	names := make([]string, 0, len(attached))
	for name := range attached {
		names = append(names, name)
	}

	sort.Strings(names)

	return names
}

// EnsureRunning creates or starts the container in memory, recreating it cleanly when an
// existing container's network, PII-isolation label, or image does not match spec.
func (m *MemoryRuntime) EnsureRunning(_ context.Context, spec ContainerSpec) (ContainerInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, exists := m.containers[spec.Name]; exists {
		if containerMatchesSpec(existing.info, spec) {
			if err := m.FailOnStart[spec.Service]; err != nil && !existing.info.Running {
				return ContainerInfo{}, err
			}

			existing.info.Running = true
			existing.info.State = containerStateRunning
			m.containers[spec.Name] = existing

			return existing.info, nil
		}

		if err := m.FailOnRemove[spec.Name]; err != nil {
			return ContainerInfo{}, fmt.Errorf("remove drifted container %q: %w", spec.Name, err)
		}

		delete(m.containers, spec.Name)

		m.recreated[spec.Name]++
	}

	if err := m.FailOnStart[spec.Service]; err != nil {
		return ContainerInfo{}, err
	}

	m.nextSeq++
	labels := ensureContainerLabels(spec)

	var nets []string
	if spec.Network != "" {
		nets = []string{spec.Network}
	}

	specCopy := spec
	specCopy.Labels = labels

	info := ContainerInfo{
		ID:       fmt.Sprintf("mem-%s-%d", spec.Name, m.nextSeq),
		Name:     spec.Name,
		State:    containerStateRunning,
		Running:  true,
		Image:    spec.Image,
		Networks: nets,
		Labels:   labels,
	}
	m.containers[spec.Name] = memoryContainer{spec: specCopy, info: info}

	return info, nil
}

// RecreateCount reports how many times name was removed and recreated due to spec drift.
func (m *MemoryRuntime) RecreateCount(name string) int {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.recreated[name]
}

// StopAndRemove deletes the container from memory.
func (m *MemoryRuntime) StopAndRemove(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.FailOnRemove[name]; err != nil {
		return err
	}

	delete(m.containers, name)

	return nil
}

// Inspect returns the in-memory container state.
func (m *MemoryRuntime) Inspect(_ context.Context, name string) (ContainerInfo, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if err := m.FailOnInspect[name]; err != nil {
		return ContainerInfo{}, false, err
	}

	c, ok := m.containers[name]
	if !ok {
		return ContainerInfo{}, false, nil
	}

	info := c.info
	info.Networks = append([]string(nil), c.info.Networks...)

	if len(info.Networks) > 0 {
		aliases := make(map[string][]string, len(info.Networks))

		for _, netName := range info.Networks {
			if att, ok := m.networkAttachments[netName]; ok {
				if al := att[name]; len(al) > 0 {
					aliases[netName] = append([]string(nil), al...)
				}
			}
		}

		if len(aliases) > 0 {
			info.NetworkAliases = aliases
		}
	}

	return info, true, nil
}

// ContainerNames returns a sorted slice of currently active container names.
func (m *MemoryRuntime) ContainerNames() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	names := make([]string, 0, len(m.containers))
	for name := range m.containers {
		names = append(names, name)
	}

	sort.Strings(names)

	return names
}

// SpecFor returns the last ContainerSpec passed to EnsureRunning for name.
func (m *MemoryRuntime) SpecFor(name string) (ContainerSpec, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	c, ok := m.containers[name]
	if !ok {
		return ContainerSpec{}, false
	}

	return c.spec, true
}

// SetState updates a container's state in memory (for degraded-state tests).
func (m *MemoryRuntime) SetState(name, state string, running bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if c, ok := m.containers[name]; ok {
		c.info.State = state
		c.info.Running = running
		m.containers[name] = c
	}
}

// StartOptions carries server-controlled runtime metadata passed to Orchestrator.UpWithOptions.
type StartOptions struct {
	CloneContainerName string
}

type managedStack struct {
	branchID               string
	req                    models.SupabaseBranchRequest
	spec                   *StackSpec
	cloneContainerName     string
	attachedCloneContainer string
	attachedCloneNetwork   string
	detachedCloneNetworks  []detachedNetworkRecord
	jwtSecret              string
	anonKey                string
	serviceKey             string
	sinksApplied           bool
	storageProxy           *StorageProxy
	updatedAt              time.Time
}

// OrchestratorOption configures an Orchestrator.
type OrchestratorOption func(*Orchestrator)

// WithStorageBaseDir configures the parent directory for branch CoW storage overlays.
func WithStorageBaseDir(dir string) OrchestratorOption {
	return func(o *Orchestrator) {
		if strings.TrimSpace(dir) != "" {
			o.storageBaseDir = dir
		}
	}
}

// WithStateRoot configures the directory the default storage and Kong state directories are
// created under when it exists. Without it they live in the user cache directory.
func WithStateRoot(dir string) OrchestratorOption {
	return func(o *Orchestrator) {
		if strings.TrimSpace(dir) != "" {
			o.stateRoot = dir
		}
	}
}

// WithKongConfigDir configures the shared directory where merged Kong declarative kong.yml is written.
func WithKongConfigDir(dir string) OrchestratorOption {
	return func(o *Orchestrator) {
		if strings.TrimSpace(dir) != "" {
			o.kongConfigDir = dir
		}
	}
}

// WithSQLExecutor injects a custom SQL executor for applying safe sink guards.
func WithSQLExecutor(exec SQLExecutor) OrchestratorOption {
	return func(o *Orchestrator) {
		if exec != nil {
			o.sqlExecutor = exec
		}
	}
}

// WithDefaultKongURL configures the server-controlled shared Kong base URL.
func WithDefaultKongURL(u string) OrchestratorOption {
	return func(o *Orchestrator) {
		o.defaultKongURL = strings.TrimRight(strings.TrimSpace(u), "/")
	}
}

// WithAPIKeyTTL configures the lifetime of minted anon and service_role JWT API keys.
func WithAPIKeyTTL(ttl time.Duration) OrchestratorOption {
	return func(o *Orchestrator) {
		if ttl > 0 {
			o.apiKeyTTL = ttl
		}
	}
}

// WithEnginePort configures the DLE HTTP port used by the Storage container to reach the CoW S3 proxy.
func WithEnginePort(port int) OrchestratorOption {
	return func(o *Orchestrator) {
		if port > 0 {
			o.enginePort = port
		}
	}
}

// WithMaxActiveStacks configures the maximum number of concurrent active Supabase stacks.
func WithMaxActiveStacks(limit int) OrchestratorOption {
	return func(o *Orchestrator) {
		if limit > 0 {
			o.maxActiveStacks = limit
		}
	}
}

// WithStorageProxyConfig configures server-side CoW storage proxy settings (upstream URL, auth, limits).
// Client requests can never supply upstream storage proxy settings.
func WithStorageProxyConfig(cfg models.StorageProxyConfig) OrchestratorOption {
	return func(o *Orchestrator) {
		o.storageProxyConfig = cfg
	}
}

// WithStorageProxyOptions configures optional server-side StorageProxyOption values (such as quotas or test options).
func WithStorageProxyOptions(opts ...StorageProxyOption) OrchestratorOption {
	return func(o *Orchestrator) {
		o.storageProxyOpts = append(o.storageProxyOpts, opts...)
	}
}

// Orchestrator manages per-branch Supabase companion stacks across profiles (db, api, full).
type Orchestrator struct {
	runtime            ContainerRuntime
	sqlExecutor        SQLExecutor
	defaultKongURL     string
	stateRoot          string
	storageBaseDir     string
	kongConfigDir      string
	apiKeyTTL          time.Duration
	enginePort         int
	maxActiveStacks    int
	storageProxyConfig models.StorageProxyConfig
	storageProxyOpts   []StorageProxyOption

	mu                 sync.RWMutex
	stacks             map[string]*managedStack
	persistedIsolation map[string]persistedIsolationRecord
	// isolationStateUnsaved is set while the state file lags behind persistedIsolation because
	// the last write failed.
	isolationStateUnsaved bool
	allocatedPorts        map[int]string
	kongConfigFile        string
	mergedKongYAML        string
}

// NewOrchestrator creates a new Supabase stack orchestrator.
func NewOrchestrator(runtime ContainerRuntime, opts ...OrchestratorOption) *Orchestrator {
	o := &Orchestrator{
		runtime:            runtime,
		sqlExecutor:        PGXExecutor{},
		defaultKongURL:     DefaultKongBaseURL,
		apiKeyTTL:          DefaultAPIKeyTTL,
		enginePort:         DefaultEnginePort,
		maxActiveStacks:    DefaultMaxActiveStacks,
		stacks:             make(map[string]*managedStack),
		persistedIsolation: make(map[string]persistedIsolationRecord),
		allocatedPorts:     make(map[int]string),
	}

	for _, opt := range opts {
		opt(o)
	}

	if strings.TrimSpace(o.storageBaseDir) == "" {
		o.storageBaseDir = defaultSupabaseStateDir(o.stateRoot, "supabase-storage", overlayDirPerm)
	}

	if strings.TrimSpace(o.kongConfigDir) == "" {
		o.kongConfigDir = defaultSupabaseStateDir(o.stateRoot, kongStateSubdir, kongConfigDirPerm)
	}

	o.loadPersistedIsolationLocked()

	return o
}

// defaultStateDirCandidates lists, in order of preference, the persistent locations of a state
// directory: under root when that directory exists, then in the user cache directory. It creates
// nothing.
func defaultStateDirCandidates(root, subdir string) []string {
	var candidates []string

	if info, err := os.Stat(root); root != "" && err == nil && info.IsDir() {
		candidates = append(candidates, filepath.Join(root, subdir))
	}

	if cacheDir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(cacheDir) != "" {
		candidates = append(candidates, filepath.Join(cacheDir, "dblab", subdir))
	}

	return candidates
}

func defaultSupabaseStateDir(root, subdir string, perm os.FileMode) string {
	for _, candidate := range defaultStateDirCandidates(root, subdir) {
		if err := os.MkdirAll(candidate, perm); err != nil {
			continue
		}

		if perm == kongConfigDirPerm {
			_ = os.Chmod(candidate, perm)
		}

		return candidate
	}

	if tmpDir, err := os.MkdirTemp("", "dblab-"+subdir+"-"); err == nil {
		if perm == kongConfigDirPerm {
			_ = os.Chmod(tmpDir, perm)
		}

		return tmpDir
	}

	return filepath.Join(os.TempDir(), fmt.Sprintf("dblab-%s-%d", subdir, os.Getuid()))
}

// Up starts or reconciles a per-branch Supabase companion stack for the requested profile.
func (o *Orchestrator) Up(
	ctx context.Context,
	branchID string,
	req models.SupabaseBranchRequest,
) (*models.SupabaseStackStatus, error) {
	return o.UpWithOptions(ctx, branchID, req, StartOptions{})
}

// UpWithOptions starts or reconciles a per-branch Supabase companion stack with server-controlled
// runtime options such as the branch Postgres clone container name. An Up that fails takes back
// only what it added: containers, the internal network and the clone attachment of a stack that
// existed before the call stay, and so do its registration and its isolation record.
func (o *Orchestrator) UpWithOptions(
	ctx context.Context,
	branchID string,
	req models.SupabaseBranchRequest,
	opts StartOptions,
) (*models.SupabaseStackStatus, error) {
	if o.runtime == nil {
		return nil, fmt.Errorf("container runtime is not configured")
	}

	if strings.TrimSpace(req.KongBaseURL) != "" {
		return nil, fmt.Errorf("client-supplied kongBaseUrl is not allowed")
	}

	if strings.TrimSpace(req.SharedNetwork) != "" {
		return nil, fmt.Errorf("client-supplied sharedNetwork is not allowed")
	}

	if req.StorageProxy != nil {
		if strings.TrimSpace(req.StorageProxy.OverlayDir) != "" {
			return nil, fmt.Errorf("client-supplied storage overlayDir is not allowed")
		}

		if strings.TrimSpace(req.StorageProxy.UpstreamURL) != "" {
			return nil, fmt.Errorf("client-supplied storage upstreamUrl is not allowed")
		}

		if strings.TrimSpace(req.StorageProxy.UpstreamAuthHeader) != "" {
			return nil, fmt.Errorf("client-supplied storage upstreamAuthHeader is not allowed")
		}

		if req.StorageProxy.MaxObjectBytes != 0 {
			return nil, fmt.Errorf("client-supplied storage maxObjectBytes is not allowed")
		}
	}

	piiIsolated, err := req.IsPIIIsolated()
	if err != nil {
		return nil, err
	}

	kongBase := o.defaultKongURL
	if kongBase == "" {
		kongBase = DefaultKongBaseURL
	}

	if !piiIsolated {
		if err := ValidateInternalServiceURL(kongBase); err != nil {
			return nil, fmt.Errorf("invalid server kong url: %w", err)
		}
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	ownTeardowns := []string{branchID}

	defer func() { o.retryOtherTeardownsLocked(ctx, ownTeardowns) }()

	// a stack never inherits a record its previous owner is being torn down with.
	if err := o.finishTeardownsLocked(ctx, ownTeardowns); err != nil {
		return nil, err
	}

	existing, exists := o.stacks[branchID]
	if !exists && o.maxActiveStacks > 0 && len(o.stacks) >= o.maxActiveStacks {
		return nil, fmt.Errorf("%w (%d)", ErrMaxActiveStacksReached, o.maxActiveStacks)
	}

	jwtSecret := strings.TrimSpace(req.JWTSecret)
	if jwtSecret == "" {
		if exists && existing.jwtSecret != "" {
			jwtSecret = existing.jwtSecret
		} else {
			generated, genErr := GenerateJWTSecret()
			if genErr != nil {
				return nil, fmt.Errorf("generate branch jwt secret: %w", genErr)
			}

			jwtSecret = generated
		}

		req.JWTSecret = jwtSecret
	}

	now := time.Now().UTC().Truncate(time.Second)
	keyExp := now.Add(o.apiKeyTTL)

	anonKey, _, err := MintJWT(jwtSecret, SupabaseClaims{
		Role:      RoleAnon,
		IssuedAt:  now,
		ExpiresAt: keyExp,
	})
	if err != nil {
		return nil, fmt.Errorf("mint anon key: %w", err)
	}

	serviceKey, _, err := MintJWT(jwtSecret, SupabaseClaims{
		Role:      RoleServiceRole,
		IssuedAt:  now,
		ExpiresAt: keyExp,
	})
	if err != nil {
		return nil, fmt.Errorf("mint service role key: %w", err)
	}

	slug := o.resolveBranchSlugLocked(branchID)

	cloneContainer := strings.TrimSpace(opts.CloneContainerName)
	if cloneContainer == "" {
		cloneContainer = extractContainerHostFromDSN(req.DBConnStr)
	}

	if cloneContainer == "" && exists {
		cloneContainer = existing.cloneContainerName
	}

	// an unfinished teardown that names the same clone container would put the clone back onto its
	// external networks if it ran after the clone has been isolated for this stack.
	cloneTeardowns := o.pendingTeardownsLocked(func(_ string, rec persistedIsolationRecord) bool {
		return cloneContainer != "" && rec.CloneContainer == cloneContainer
	})
	ownTeardowns = append(ownTeardowns, cloneTeardowns...)

	if err := o.finishTeardownsLocked(ctx, cloneTeardowns); err != nil {
		return nil, err
	}

	profile, err := models.ParseSupabaseProfile(string(req.Profile))
	if err != nil {
		return nil, err
	}

	prevPorts := o.branchPortsLocked(branchID)

	isolatedKongPort := 0
	isolatedStudioPort := 0

	if piiIsolated && profile != models.SupabaseProfileDB {
		isolatedKongPort = o.reserveIsolatedPortLocked(
			branchID, slug, serviceKong, IsolatedKongPortBase, IsolatedKongPortRange, PortKong, IsolatedKongPort,
		)
	}

	if piiIsolated && profile == models.SupabaseProfileFull {
		isolatedStudioPort = o.reserveIsolatedPortLocked(
			branchID, slug, serviceStudio, IsolatedStudioPortBase, IsolatedStudioPortRange, PortStudioHost, IsolatedStudioPort,
		)
	}

	specReq := req
	if !piiIsolated {
		specReq.KongBaseURL = kongBase
	}

	spec, err := BuildStackSpecWithOptions(branchID, specReq, StackBuildOptions{
		Slug:               slug,
		EnginePort:         o.enginePort,
		IsolatedKongPort:   isolatedKongPort,
		IsolatedStudioPort: isolatedStudioPort,
		CloneContainerName: cloneContainer,
	})
	if err != nil {
		o.restoreBranchPortsLocked(branchID, prevPorts)

		return nil, err
	}

	prev := o.stackBeforeUpLocked(branchID)
	isNewInternalNet := prev.internalNet != spec.InternalNetwork

	attachedClone := ""
	attachedCloneNet := ""
	newlyAttachedClone := false
	detachedExternalNets := []detachedNetworkRecord(nil)
	preDetachedSinksApplied := false
	createdInternalNet := ""
	writtenIsolatedKongFile := ""
	startedThisCall := make([]ContainerSpec, 0, len(spec.Containers))

	rollback := func() {
		for _, s := range startedThisCall {
			if !s.Shared && !slices.Contains(prev.containers, s.Name) {
				_ = o.runtime.StopAndRemove(ctx, s.Name)
			}
		}

		if len(detachedExternalNets) > 0 && attachedClone != "" {
			if irt, ok := o.runtime.(InternalNetworkRuntime); ok {
				_ = reconnectDetachedNetworks(ctx, irt, attachedClone, detachedExternalNets, true)
			}
		}

		if newlyAttachedClone && attachedClone != "" && attachedCloneNet != "" {
			if irt, ok := o.runtime.(InternalNetworkRuntime); ok {
				_ = irt.DisconnectContainerFromNetwork(ctx, attachedClone, attachedCloneNet)
			}
		}

		if createdInternalNet != "" {
			if nr, ok := o.runtime.(networkRemover); ok {
				_ = nr.RemoveNetwork(ctx, createdInternalNet)
			}
		}

		if writtenIsolatedKongFile != "" && isNewInternalNet {
			_ = os.Remove(writtenIsolatedKongFile)
		}

		o.restoreBranchPortsLocked(branchID, prevPorts)
	}

	sharedKongWasRunning := false
	if info, ok, inspectErr := o.runtime.Inspect(ctx, SharedKongContainerName); inspectErr == nil && ok && info.Running {
		sharedKongWasRunning = true
	}

	isolatedKongName := ""
	isolatedKongWasRunning := false

	if spec.NetworkIsolated {
		for _, c := range spec.Containers {
			if c.Service == serviceKong {
				isolatedKongName = c.Name

				if info, ok, inspectErr := o.runtime.Inspect(ctx, c.Name); inspectErr == nil && ok && info.Running {
					isolatedKongWasRunning = true
				}

				break
			}
		}
	}

	if spec.NetworkIsolated {
		if irt, ok := o.runtime.(InternalNetworkRuntime); ok {
			if err := irt.EnsureInternalNetwork(ctx, spec.InternalNetwork); err != nil {
				rollback()

				return nil, fmt.Errorf("ensure isolated pii network: %w", err)
			}

			if isNewInternalNet {
				createdInternalNet = spec.InternalNetwork
			}

			if cloneContainer != "" {
				// Apply safe DB egress sinks before detaching external networks so loopback TCP
				// DSNs remain reachable while installing webhook/pg_net guards.
				if (!exists || !existing.sinksApplied) && o.sqlExecutor != nil {
					if rawDSN := strings.TrimSpace(req.DBConnStr); rawDSN != "" {
						if execErr := o.sqlExecutor.ExecSQL(ctx, rawDSN, BuildSafeSinkSQL()); execErr == nil {
							preDetachedSinksApplied = true
						}
					}
				}

				aliases := []string{CloneNetworkAlias(slug)}
				if err := irt.ConnectContainerToNetwork(ctx, cloneContainer, spec.InternalNetwork, aliases); err != nil {
					rollback()

					return nil, fmt.Errorf("attach clone container %q to %q: %w", cloneContainer, spec.InternalNetwork, err)
				}

				attachedClone = cloneContainer
				attachedCloneNet = spec.InternalNetwork
				newlyAttachedClone = prev.clone != cloneContainer || prev.cloneNet != spec.InternalNetwork

				detached, detachErr := o.detachCloneExternalNetworks(ctx, irt, cloneContainer, spec.InternalNetwork)
				detachedExternalNets = detached

				if detachErr != nil {
					rollback()

					return nil, detachErr
				}
			}
		} else if err := o.runtime.EnsureNetwork(ctx, spec.InternalNetwork); err != nil {
			rollback()

			return nil, fmt.Errorf("ensure isolated pii network: %w", err)
		} else if isNewInternalNet {
			createdInternalNet = spec.InternalNetwork
		}
	} else if len(spec.Containers) > 0 {
		if err := o.runtime.EnsureNetwork(ctx, spec.Network); err != nil {
			rollback()

			return nil, fmt.Errorf("ensure supabase network: %w", err)
		}

		// Attach the branch Postgres clone container to the Supabase bridge with its DNS alias so
		// companion containers (PostgREST, GoTrue, Realtime, Storage) reach it over the bridge
		// instead of their own container loopback.
		if cloneContainer != "" {
			if irt, ok := o.runtime.(InternalNetworkRuntime); ok {
				aliases := []string{CloneNetworkAlias(slug)}
				if err := irt.ConnectContainerToNetwork(ctx, cloneContainer, spec.Network, aliases); err != nil {
					rollback()

					return nil, fmt.Errorf("attach clone container %q to %q: %w", cloneContainer, spec.Network, err)
				}

				attachedClone = cloneContainer
				attachedCloneNet = spec.Network
				newlyAttachedClone = prev.clone != cloneContainer || prev.cloneNet != spec.Network
			}
		}
	}

	mergedKongUpdated := false

	if len(spec.KongRoutes) > 0 {
		var kongFilePath string

		if spec.NetworkIsolated {
			kongFilePath, err = o.writeIsolatedKongConfigLocked(spec)
			if err != nil {
				rollback()

				return nil, fmt.Errorf("write isolated kong declarative config: %w", err)
			}

			writtenIsolatedKongFile = kongFilePath

			if exists && existing.spec != nil && !existing.spec.NetworkIsolated &&
				o.isSharedContainerReferencedLocked(SharedKongContainerName, branchID) {
				if _, mergeErr := o.writeMergedKongConfigLocked(branchID, nil); mergeErr == nil {
					mergedKongUpdated = true
				}
			}
		} else {
			kongFilePath, err = o.writeMergedKongConfigLocked(branchID, spec)
			if err != nil {
				rollback()

				return nil, fmt.Errorf("write merged kong declarative config: %w", err)
			}

			mergedKongUpdated = true
		}

		attachKongMount(spec, kongFilePath)
	}

	// Reconcile previously running containers when switching or updating a branch stack.
	var prevSinksApplied bool

	if exists {
		prevSinksApplied = existing.sinksApplied

		desired := make(map[string]struct{}, len(spec.Containers))
		for _, c := range spec.Containers {
			desired[c.Name] = struct{}{}
		}

		for _, oldC := range existing.spec.Containers {
			if _, keep := desired[oldC.Name]; keep {
				continue
			}

			if oldC.Shared && o.isSharedContainerReferencedLocked(oldC.Name, branchID) {
				continue
			}

			if err := o.runtime.StopAndRemove(ctx, oldC.Name); err != nil {
				rollback()

				return nil, fmt.Errorf("stop obsolete container %q: %w", oldC.Name, err)
			}
		}

		prevAttachedNet := existing.attachedCloneNetwork
		if prevAttachedNet == "" && existing.spec != nil && existing.spec.NetworkIsolated {
			prevAttachedNet = existing.spec.InternalNetwork
		}

		if existing.attachedCloneContainer != "" && prevAttachedNet != "" {
			if prevAttachedNet != attachedCloneNet || existing.attachedCloneContainer != attachedClone {
				if irt, ok := o.runtime.(InternalNetworkRuntime); ok {
					_ = irt.DisconnectContainerFromNetwork(ctx, existing.attachedCloneContainer, prevAttachedNet)
				}
			}
		}

		if existing.spec != nil && existing.spec.NetworkIsolated && existing.spec.InternalNetwork != "" {
			oldNet := existing.spec.InternalNetwork
			netChanged := !spec.NetworkIsolated || oldNet != spec.InternalNetwork

			if netChanged {
				if nr, ok := o.runtime.(networkRemover); ok {
					_ = nr.RemoveNetwork(ctx, oldNet)
				}

				_ = os.Remove(o.isolatedKongConfigPath(existing.spec.SanitizedBranch))
			}
		}
	}

	for _, c := range spec.Containers {
		if _, err := o.runtime.EnsureRunning(ctx, c); err != nil {
			rollback()

			return nil, fmt.Errorf("start supabase service %q: %w", c.Service, err)
		}

		startedThisCall = append(startedThisCall, c)
	}

	if mergedKongUpdated && sharedKongWasRunning {
		o.reloadKongContainerLocked(ctx, SharedKongContainerName)
	}

	if spec.NetworkIsolated && len(spec.KongRoutes) > 0 && isolatedKongName != "" && isolatedKongWasRunning {
		o.reloadKongContainerLocked(ctx, isolatedKongName)
	}

	var proxy *StorageProxy

	if spec.Profile == models.SupabaseProfileFull && !spec.NetworkIsolated {
		proxyCfg := o.storageProxyConfig
		proxyCfg.SensitiveBuckets = append([]string(nil), o.storageProxyConfig.SensitiveBuckets...)

		if req.StorageProxy != nil && len(req.StorageProxy.SensitiveBuckets) > 0 {
			proxyCfg.SensitiveBuckets = append(proxyCfg.SensitiveBuckets, req.StorageProxy.SensitiveBuckets...)
		}

		proxyCfg.OverlayDir = filepath.Join(o.storageBaseDir, spec.SanitizedBranch)

		sp, err := NewStorageProxy(proxyCfg, nil, o.storageProxyOpts...)
		if err != nil {
			rollback()

			return nil, fmt.Errorf("initialize storage proxy: %w", err)
		}

		proxy = sp
	}

	// Synchronize reserved ports to the exact ports owned by the finalized stack.
	var finalPorts []int
	if isolatedKongPort > 0 {
		finalPorts = append(finalPorts, isolatedKongPort)
	}

	if isolatedStudioPort > 0 {
		finalPorts = append(finalPorts, isolatedStudioPort)
	}

	o.restoreBranchPortsLocked(branchID, finalPorts)

	sinksApplied := prevSinksApplied || preDetachedSinksApplied
	if spec.NetworkIsolated && !sinksApplied && o.sqlExecutor != nil {
		if rawDSN := strings.TrimSpace(req.DBConnStr); rawDSN != "" {
			if execErr := o.sqlExecutor.ExecSQL(ctx, rawDSN, BuildSafeSinkSQL()); execErr == nil {
				sinksApplied = true
			}
		}
	}

	if spec.NetworkIsolated {
		var prevDetached []detachedNetworkRecord

		switch {
		case exists && existing.attachedCloneContainer == attachedClone:
			prevDetached = existing.detachedCloneNetworks
		default:
			if persisted, ok := o.persistedIsolation[branchID]; ok && persisted.CloneContainer == attachedClone {
				prevDetached = persisted.DetachedNetworks
			}
		}

		merged := mergeDetachedNetworks(prevDetached, detachedExternalNets)

		// isolation that is not on disk would not be re-applied or torn down after an engine restart.
		if err := o.persistStackIsolationLocked(branchID, attachedClone, spec, merged); err != nil {
			rollback()

			return nil, err
		}

		detachedExternalNets = merged
	}

	storedReq := req
	storedReq.KongBaseURL = ""

	managed := &managedStack{
		branchID:               branchID,
		req:                    storedReq,
		spec:                   spec,
		cloneContainerName:     cloneContainer,
		attachedCloneContainer: attachedClone,
		attachedCloneNetwork:   attachedCloneNet,
		detachedCloneNetworks:  detachedExternalNets,
		jwtSecret:              jwtSecret,
		anonKey:                anonKey,
		serviceKey:             serviceKey,
		sinksApplied:           sinksApplied,
		storageProxy:           proxy,
		updatedAt:              time.Now().UTC(),
	}
	o.stacks[branchID] = managed

	return o.buildStatusLocked(ctx, managed), nil
}

// stackBeforeUp is what the stack of a branch had when an Up began. The zero value is a new stack.
type stackBeforeUp struct {
	internalNet string
	clone       string
	cloneNet    string
	containers  []string
}

// stackBeforeUpLocked describes the registered stack of branchID or, when none is registered, as
// after an engine restart, the one its live isolation record describes.
func (o *Orchestrator) stackBeforeUpLocked(branchID string) stackBeforeUp {
	if existing, ok := o.stacks[branchID]; ok && existing.spec != nil {
		prev := stackBeforeUp{
			internalNet: existing.spec.InternalNetwork,
			clone:       existing.attachedCloneContainer,
			cloneNet:    existing.attachedCloneNetwork,
		}

		for _, c := range existing.spec.Containers {
			prev.containers = append(prev.containers, c.Name)
		}

		return prev
	}

	rec, ok := o.persistedIsolation[branchID]
	if !ok || rec.TearingDown {
		return stackBeforeUp{}
	}

	// a record that cannot name its companions leaves them to the rollback, as for a new stack.
	containers, _ := rec.companionNames()

	return stackBeforeUp{
		internalNet: rec.InternalNetwork,
		clone:       rec.CloneContainer,
		cloneNet:    rec.InternalNetwork,
		containers:  containers,
	}
}

// Down stops and removes all containers owned by the branch stack.
// Shared containers (Kong, Studio) are stopped only when no other branch references them.
// The isolation record of a stack is marked as being torn down on disk before anything is
// removed; when the mark cannot be written nothing is removed and the stack stays registered.
// A Down that fails part-way keeps the marked record, so a later request finishes the teardown.
func (o *Orchestrator) Down(ctx context.Context, branchID string) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	defer o.retryOtherTeardownsLocked(ctx, []string{branchID})

	managed, ok := o.stacks[branchID]
	if !ok {
		if persisted, hasPersisted := o.persistedIsolation[branchID]; hasPersisted {
			return o.downPersistedIsolationLocked(ctx, branchID, persisted)
		}

		return fmt.Errorf("%w: %s", ErrStackNotFound, branchID)
	}

	// without the mark on disk, an engine that stops during the removal would keep a live record
	// that isolates, after a restart, a new clone reusing the name.
	if rec, isolated := o.persistedIsolation[branchID]; isolated && (!rec.TearingDown || o.isolationStateUnsaved) {
		rec.TearingDown = true

		if err := o.saveIsolationRecordLocked(branchID, rec); err != nil {
			return fmt.Errorf("record the teardown of branch %q, nothing is removed: %w", branchID, err)
		}
	}

	var cleanupErr error

	for _, c := range managed.spec.Containers {
		if c.Shared && o.isSharedContainerReferencedLocked(c.Name, branchID) {
			continue
		}

		if err := o.runtime.StopAndRemove(ctx, c.Name); err != nil && cleanupErr == nil {
			cleanupErr = fmt.Errorf("remove container %q: %w", c.Name, err)
		}
	}

	attachedNet := managed.attachedCloneNetwork
	if attachedNet == "" && managed.spec.NetworkIsolated {
		attachedNet = managed.spec.InternalNetwork
	}

	if managed.attachedCloneContainer != "" && attachedNet != "" {
		if irt, ok := o.runtime.(InternalNetworkRuntime); ok {
			if err := irt.DisconnectContainerFromNetwork(
				ctx,
				managed.attachedCloneContainer,
				attachedNet,
			); err != nil && cleanupErr == nil {
				cleanupErr = fmt.Errorf(
					"disconnect clone container %q from %q: %w",
					managed.attachedCloneContainer,
					attachedNet,
					err,
				)
			}

			if recErr := reconnectDetachedNetworks(
				ctx, irt, managed.attachedCloneContainer, managed.detachedCloneNetworks, false,
			); recErr != nil && cleanupErr == nil {
				cleanupErr = recErr
			}
		}
	}

	if managed.spec.NetworkIsolated && managed.spec.InternalNetwork != "" {
		if nr, ok := o.runtime.(networkRemover); ok {
			_ = nr.RemoveNetwork(ctx, managed.spec.InternalNetwork)
		}

		_ = os.Remove(o.isolatedKongConfigPath(managed.spec.SanitizedBranch))
	}

	// Remove per-branch storage overlay directory so a subsequent clone reusing this ID cannot read old objects.
	if o.storageBaseDir != "" && managed.spec != nil && managed.spec.SanitizedBranch != "" {
		_ = os.RemoveAll(filepath.Join(o.storageBaseDir, managed.spec.SanitizedBranch))
	}

	// Always drop registry state and release ports even if Docker removal partially failed,
	// preventing a later clone with the same ID from inheriting the previous owner's keys or stack.
	o.releaseBranchPortsLocked(branchID)
	delete(o.stacks, branchID)

	if cleanupErr == nil {
		cleanupErr = o.dropIsolationRecordLocked(branchID)
	}

	if o.isSharedContainerReferencedLocked(SharedKongContainerName, "") {
		if _, err := o.writeMergedKongConfigLocked("", nil); err == nil {
			o.reloadSharedKongLocked(ctx)
		}
	}

	return cleanupErr
}

// downPersistedIsolationLocked tears down an isolated stack known only from the persisted record,
// as after an engine restart. The record is marked as being torn down before anything is removed
// and is kept until every step has succeeded, so that a repeated Down can finish the cleanup. The
// clone leaves the internal network only after the last companion is gone.
func (o *Orchestrator) downPersistedIsolationLocked(
	ctx context.Context,
	branchID string,
	rec persistedIsolationRecord,
) error {
	// the mark has to be on disk first: without it a record whose stack is partly removed would
	// isolate, after an engine restart, a new clone that reuses the name.
	if !rec.TearingDown || o.isolationStateUnsaved {
		rec.TearingDown = true
		o.persistedIsolation[branchID] = rec

		if err := o.savePersistedIsolationLocked(); err != nil {
			return fmt.Errorf("record the teardown of branch %q, nothing is removed: %w", branchID, err)
		}
	}

	companions, err := rec.companionNames()
	if err != nil {
		return err
	}

	var removeErr error

	// companions go first: docker refuses to remove a network that still has endpoints.
	for _, name := range companions {
		if err := o.runtime.StopAndRemove(ctx, name); err != nil && removeErr == nil {
			removeErr = fmt.Errorf("remove container %q: %w", name, err)
		}
	}

	if removeErr != nil {
		return removeErr
	}

	if err := o.restorePersistedCloneNetworks(ctx, rec); err != nil {
		return err
	}

	if nr, ok := o.runtime.(networkRemover); ok && rec.InternalNetwork != "" {
		if err := nr.RemoveNetwork(ctx, rec.InternalNetwork); err != nil {
			return fmt.Errorf("remove internal network %q: %w", rec.InternalNetwork, err)
		}
	}

	if err := o.removeBranchFiles(rec.branchSlug()); err != nil {
		return err
	}

	return o.dropIsolationRecordLocked(branchID)
}

// dropIsolationRecordLocked removes the isolation record of a branch whose stack is gone. When the
// state file cannot be rewritten the record stays as a pending teardown and the error is
// returned: the file still holds it, and a later request finishes the removal.
func (o *Orchestrator) dropIsolationRecordLocked(branchID string) error {
	rec, ok := o.persistedIsolation[branchID]
	if !ok {
		return nil
	}

	delete(o.persistedIsolation, branchID)

	if err := o.savePersistedIsolationLocked(); err != nil {
		rec.TearingDown = true
		o.persistedIsolation[branchID] = rec

		return fmt.Errorf("drop the isolation record of branch %q: %w", branchID, err)
	}

	return nil
}

// persistStackIsolationLocked records the isolation of a stack that has a clone attached, so that
// it survives an engine restart. A record that cannot be written is not kept in memory either.
func (o *Orchestrator) persistStackIsolationLocked(
	branchID, attachedClone string,
	spec *StackSpec,
	detached []detachedNetworkRecord,
) error {
	if attachedClone == "" {
		return nil
	}

	err := o.saveIsolationRecordLocked(branchID, persistedIsolationRecord{
		BranchID:         branchID,
		CloneContainer:   attachedClone,
		InternalNetwork:  spec.InternalNetwork,
		CloneAlias:       CloneNetworkAlias(spec.SanitizedBranch),
		DetachedNetworks: detached,
		Containers:       ownedContainerNames(spec),
		Slug:             spec.SanitizedBranch,
	})
	if err != nil {
		return fmt.Errorf("persist the pii isolation of branch %q: %w", branchID, err)
	}

	return nil
}

// removeBranchFiles deletes the per-branch Kong config of an isolated stack and the branch storage
// overlay, so that a later stack with the same slug starts from neither. A file that does not
// exist is not an error.
func (o *Orchestrator) removeBranchFiles(slug string) error {
	if slug == "" {
		return nil
	}

	kongConfig := o.isolatedKongConfigPath(slug)
	if err := os.Remove(kongConfig); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove branch kong config %q: %w", kongConfig, err)
	}

	if o.storageBaseDir == "" {
		return nil
	}

	overlay := filepath.Join(o.storageBaseDir, slug)
	if err := os.RemoveAll(overlay); err != nil {
		return fmt.Errorf("remove branch storage overlay %q: %w", overlay, err)
	}

	return nil
}

// restorePersistedCloneNetworks puts the clone container back onto the networks isolation
// detached it from and then takes it off the internal network. A clone that is gone, also when it
// goes while being restored, or a container that is not on the internal network (a new clone that
// reuses the name), is left as is.
func (o *Orchestrator) restorePersistedCloneNetworks(ctx context.Context, rec persistedIsolationRecord) error {
	irt, ok := o.runtime.(InternalNetworkRuntime)
	if !ok || rec.CloneContainer == "" || rec.InternalNetwork == "" {
		return nil
	}

	info, found, err := o.runtime.Inspect(ctx, rec.CloneContainer)
	if err != nil {
		return fmt.Errorf("inspect clone container %q: %w", rec.CloneContainer, err)
	}

	if !found || !slices.Contains(info.Networks, rec.InternalNetwork) {
		return nil
	}

	if err := reconnectDetachedNetworks(ctx, irt, rec.CloneContainer, rec.DetachedNetworks, false); err != nil {
		return o.errUnlessContainerGone(ctx, rec.CloneContainer, err)
	}

	if err := irt.DisconnectContainerFromNetwork(ctx, rec.CloneContainer, rec.InternalNetwork); err != nil {
		return o.errUnlessContainerGone(ctx, rec.CloneContainer,
			fmt.Errorf("disconnect clone container %q from %q: %w", rec.CloneContainer, rec.InternalNetwork, err))
	}

	return nil
}

// errUnlessContainerGone returns err unless an inspection shows that the container no longer
// exists. An inspection that fails itself proves nothing and keeps err.
func (o *Orchestrator) errUnlessContainerGone(ctx context.Context, name string, err error) error {
	if _, found, inspectErr := o.runtime.Inspect(ctx, name); inspectErr == nil && !found {
		return nil
	}

	return err
}

// Status inspects live container states and returns the current Supabase stack status for a branch.
func (o *Orchestrator) Status(ctx context.Context, branchID string) (*models.SupabaseStackStatus, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	managed, ok := o.stacks[branchID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrStackNotFound, branchID)
	}

	return o.buildStatusLocked(ctx, managed), nil
}

// List returns the live status of all active Supabase branch stacks sorted by branch ID.
func (o *Orchestrator) List(ctx context.Context) ([]*models.SupabaseStackStatus, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	ids := make([]string, 0, len(o.stacks))
	for id := range o.stacks {
		ids = append(ids, id)
	}

	sort.Strings(ids)

	out := make([]*models.SupabaseStackStatus, 0, len(ids))
	for _, id := range ids {
		out = append(out, o.buildStatusLocked(ctx, o.stacks[id]))
	}

	return out, nil
}

// SwitchProfile transitions an existing branch stack between db, api, and full profiles.
func (o *Orchestrator) SwitchProfile(
	ctx context.Context,
	branchID string,
	target models.SupabaseProfile,
) (*models.SupabaseStackStatus, error) {
	if !target.IsValid() {
		return nil, fmt.Errorf("invalid supabase profile %q: expected one of db, api, full", target)
	}

	o.mu.RLock()

	existing, ok := o.stacks[branchID]
	if !ok {
		o.mu.RUnlock()

		return nil, fmt.Errorf("%w: %s", ErrStackNotFound, branchID)
	}

	reqCopy := existing.req
	cloneContainer := existing.cloneContainerName
	o.mu.RUnlock()

	reqCopy.Profile = target

	return o.UpWithOptions(ctx, branchID, reqCopy, StartOptions{
		CloneContainerName: cloneContainer,
	})
}

// ApplySinks generates and optionally executes the safe side-effect sink SQL guard on a branch,
// using the server-managed branch DSN (never accepting a client-supplied dbConnStr).
func (o *Orchestrator) ApplySinks(
	ctx context.Context,
	branchID string,
	req models.SinkApplyRequest,
) (*models.SinkApplyResponse, error) {
	return o.ApplySinksWithDSN(ctx, branchID, o.DBConnStrForBranch(branchID), req)
}

// ApplySinksWithDSN generates and optionally executes the safe side-effect sink SQL guard
// against a server-resolved clone DSN. Client-supplied req.DBConnStr is strictly rejected.
func (o *Orchestrator) ApplySinksWithDSN(
	ctx context.Context,
	branchID, resolvedDSN string,
	req models.SinkApplyRequest,
) (*models.SinkApplyResponse, error) {
	if strings.TrimSpace(req.DBConnStr) != "" {
		return nil, fmt.Errorf("client-supplied dbConnStr is not allowed")
	}

	sqlScript := BuildSafeSinkSQL(req.AllowHosts...)

	if req.DryRun {
		return &models.SinkApplyResponse{
			BranchID:   branchID,
			Applied:    false,
			DryRun:     true,
			AllowHosts: req.AllowHosts,
			SQL:        sqlScript,
			Message:    "dry run: sql generated without executing against branch database",
		}, nil
	}

	connStr := strings.TrimSpace(resolvedDSN)
	if connStr == "" {
		return nil, fmt.Errorf("no server-resolved database connection string available for %q", branchID)
	}

	if err := o.sqlExecutor.ExecSQL(ctx, connStr, sqlScript); err != nil {
		return nil, fmt.Errorf("apply safe side-effect sinks: %w", err)
	}

	o.MarkSinksApplied(branchID)

	return &models.SinkApplyResponse{
		BranchID:   branchID,
		Applied:    true,
		DryRun:     false,
		AllowHosts: req.AllowHosts,
		SQL:        sqlScript,
		Message:    "safe side-effect sinks installed (pg_net and supabase_functions webhooks blocked by default)",
	}, nil
}

// JWTSecretForBranch returns the configured JWT secret for an active branch stack, or "".
func (o *Orchestrator) JWTSecretForBranch(branchID string) string {
	o.mu.RLock()
	defer o.mu.RUnlock()

	if m, ok := o.stacks[branchID]; ok && m.jwtSecret != "" {
		return m.jwtSecret
	}

	return ""
}

// MailpitURLForBranch returns the validated server-derived Mailpit API URL for a running branch stack.
func (o *Orchestrator) MailpitURLForBranch(branchID string) string {
	o.mu.RLock()
	defer o.mu.RUnlock()

	m, ok := o.stacks[branchID]
	if !ok || m.spec == nil || m.spec.Profile == models.SupabaseProfileDB {
		return ""
	}

	kongBase := strings.TrimRight(strings.TrimSpace(o.defaultKongURL), "/")
	if m.spec.NetworkIsolated && strings.TrimSpace(m.spec.KongBaseURL) != "" {
		kongBase = strings.TrimRight(strings.TrimSpace(m.spec.KongBaseURL), "/")
	}

	if kongBase == "" {
		kongBase = DefaultKongBaseURL
	}

	derived := kongBase + "/b/" + m.spec.SanitizedBranch + "/mailpit/api/v1"
	if err := ValidateInternalServiceURL(derived); err != nil {
		return ""
	}

	return derived
}

// DBConnStrForBranch returns the server-recorded database connection string for a branch stack.
func (o *Orchestrator) DBConnStrForBranch(branchID string) string {
	o.mu.RLock()
	defer o.mu.RUnlock()

	if m, ok := o.stacks[branchID]; ok && m.spec != nil {
		return m.spec.URLs.Postgres
	}

	return ""
}

// StorageProxyForBranch returns the active CoW storage proxy for an exact branch ID when running profile "full".
func (o *Orchestrator) StorageProxyForBranch(branchID string) (*StorageProxy, bool) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	if m, ok := o.stacks[branchID]; ok && m.storageProxy != nil {
		return m.storageProxy, true
	}

	return nil, false
}

// ResetSinksApplied clears the cached sinksApplied marker for branchID (called when the underlying clone is reset).
func (o *Orchestrator) ResetSinksApplied(branchID string) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if m, ok := o.stacks[branchID]; ok {
		m.sinksApplied = false
	}
}

// KongConfigPath returns the path of the shared merged Kong declarative config file on disk.
func (o *Orchestrator) KongConfigPath() string {
	o.mu.RLock()
	defer o.mu.RUnlock()

	return o.kongConfigFile
}

// MergedKongYAML returns the latest merged Kong declarative YAML covering all active branches.
func (o *Orchestrator) MergedKongYAML() string {
	o.mu.RLock()
	defer o.mu.RUnlock()

	return o.mergedKongYAML
}

// MarkSinksApplied records that the safe sink SQL has been applied to the branch database.
func (o *Orchestrator) MarkSinksApplied(branchID string) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if m, ok := o.stacks[branchID]; ok {
		m.sinksApplied = true
		m.updatedAt = time.Now().UTC()
	}
}

func (o *Orchestrator) resolveBranchSlugLocked(branchID string) string {
	if existing, ok := o.stacks[branchID]; ok && existing.spec != nil && existing.spec.SanitizedBranch != "" {
		return existing.spec.SanitizedBranch
	}

	used := make(map[string]string, len(o.stacks))

	for id, rec := range o.persistedIsolation {
		if slug := rec.branchSlug(); slug != "" {
			used[slug] = id
		}
	}

	for id, st := range o.stacks {
		if st.spec != nil && st.spec.SanitizedBranch != "" {
			used[st.spec.SanitizedBranch] = id
		}
	}

	return UniqueBranchSlug(branchID, used)
}

func (o *Orchestrator) branchPortsLocked(branchID string) []int {
	var ports []int

	for port, owner := range o.allocatedPorts {
		if owner == branchID {
			ports = append(ports, port)
		}
	}

	sort.Ints(ports)

	return ports
}

func (o *Orchestrator) releaseBranchPortsLocked(branchID string) {
	for port, owner := range o.allocatedPorts {
		if owner == branchID {
			delete(o.allocatedPorts, port)
		}
	}
}

func (o *Orchestrator) restoreBranchPortsLocked(branchID string, ports []int) {
	o.releaseBranchPortsLocked(branchID)

	if o.allocatedPorts == nil {
		o.allocatedPorts = make(map[int]string)
	}

	for _, port := range ports {
		if port > 0 {
			o.allocatedPorts[port] = branchID
		}
	}
}

func (o *Orchestrator) reserveIsolatedPortLocked(
	branchID, slug, service string,
	base, portRange, reservedSharedPort int,
	defaultFn func(string) int,
) int {
	if o.allocatedPorts == nil {
		o.allocatedPorts = make(map[int]string)
	}

	if existing, ok := o.stacks[branchID]; ok && existing.spec != nil && existing.spec.NetworkIsolated {
		for _, c := range existing.spec.Containers {
			if c.Service == service && c.HostPort >= base && c.HostPort < base+portRange && c.HostPort != reservedSharedPort {
				o.allocatedPorts[c.HostPort] = branchID

				return c.HostPort
			}
		}
	}

	used := map[int]bool{
		PortKong:       true,
		PortStudioHost: true,
	}
	if reservedSharedPort > 0 {
		used[reservedSharedPort] = true
	}

	for port, owner := range o.allocatedPorts {
		if owner != branchID || (port < base || port >= base+portRange) {
			used[port] = true
		}
	}

	for id, st := range o.stacks {
		if id == branchID || st.spec == nil {
			continue
		}

		for _, c := range st.spec.Containers {
			if c.HostPort > 0 {
				used[c.HostPort] = true
			}
		}
	}

	candidate := defaultFn(slug)
	for i := 0; i < portRange; i++ {
		if !used[candidate] {
			o.allocatedPorts[candidate] = branchID

			return candidate
		}

		candidate = base + ((candidate - base + 1) % portRange)
	}

	fallback := defaultFn(slug)
	o.allocatedPorts[fallback] = branchID

	return fallback
}

// AllocatedPorts returns a snapshot of currently reserved isolated loopback ports mapped to branch IDs.
func (o *Orchestrator) AllocatedPorts() map[int]string {
	o.mu.RLock()
	defer o.mu.RUnlock()

	out := make(map[int]string, len(o.allocatedPorts))
	for port, branchID := range o.allocatedPorts {
		out[port] = branchID
	}

	return out
}

func (o *Orchestrator) reloadSharedKongLocked(ctx context.Context) {
	o.reloadKongContainerLocked(ctx, SharedKongContainerName)
}

func (o *Orchestrator) reloadKongContainerLocked(ctx context.Context, containerName string) {
	reloader, ok := o.runtime.(KongReloader)
	if !ok {
		return
	}

	if info, exists, err := o.runtime.Inspect(ctx, containerName); err == nil && exists && info.Running {
		_ = reloader.ReloadSharedKong(ctx, containerName)
	}
}

func (o *Orchestrator) isolatedKongConfigPath(slug string) string {
	dir := strings.TrimSpace(o.kongConfigDir)
	if dir == "" {
		dir = defaultSupabaseStateDir(o.stateRoot, kongStateSubdir, kongConfigDirPerm)
	}

	return filepath.Join(dir, fmt.Sprintf("kong-%s.yml", slug))
}

func (o *Orchestrator) writeMergedKongConfigLocked(pendingBranchID string, pendingSpec *StackSpec) (string, error) {
	specs := make([]*StackSpec, 0, len(o.stacks)+1)

	for id, st := range o.stacks {
		if id == pendingBranchID || (st.spec != nil && st.spec.NetworkIsolated) {
			continue
		}

		specs = append(specs, st.spec)
	}

	if pendingSpec != nil {
		specs = append(specs, pendingSpec)
	}

	mergedRoutes := MergeKongRoutes(specs)

	rendered, err := RenderKongDeclarativeYAML(mergedRoutes)
	if err != nil {
		return "", err
	}

	dir := strings.TrimSpace(o.kongConfigDir)
	if dir == "" {
		dir = defaultSupabaseStateDir(o.stateRoot, kongStateSubdir, kongConfigDirPerm)
	}

	if err := os.MkdirAll(dir, kongConfigDirPerm); err != nil {
		return "", fmt.Errorf("create kong config dir: %w", err)
	}

	_ = os.Chmod(dir, kongConfigDirPerm)

	target := filepath.Join(dir, kongConfigFileName)
	if err := os.WriteFile(target, []byte(rendered), kongConfigFilePerm); err != nil {
		return "", fmt.Errorf("write kong declarative config: %w", err)
	}

	_ = os.Chmod(target, kongConfigFilePerm)

	o.kongConfigFile = target
	o.mergedKongYAML = rendered

	return target, nil
}

func (o *Orchestrator) writeIsolatedKongConfigLocked(spec *StackSpec) (string, error) {
	rendered, err := RenderKongDeclarativeYAML(spec.KongRoutes)
	if err != nil {
		return "", err
	}

	dir := strings.TrimSpace(o.kongConfigDir)
	if dir == "" {
		dir = defaultSupabaseStateDir(o.stateRoot, kongStateSubdir, kongConfigDirPerm)
	}

	if err := os.MkdirAll(dir, kongConfigDirPerm); err != nil {
		return "", fmt.Errorf("create kong config dir: %w", err)
	}

	_ = os.Chmod(dir, kongConfigDirPerm)

	target := o.isolatedKongConfigPath(spec.SanitizedBranch)
	if err := os.WriteFile(target, []byte(rendered), kongConfigFilePerm); err != nil {
		return "", fmt.Errorf("write isolated kong declarative config: %w", err)
	}

	_ = os.Chmod(target, kongConfigFilePerm)

	return target, nil
}

func attachKongMount(spec *StackSpec, kongFilePath string) {
	for i := range spec.Containers {
		if spec.Containers[i].Service != serviceKong {
			continue
		}

		spec.Containers[i].Mounts = []MountSpec{
			{
				Source:   kongFilePath,
				Target:   KongDeclarativeConfigPath,
				ReadOnly: true,
			},
		}
	}
}

func (o *Orchestrator) isSharedContainerReferencedLocked(containerName, excludingBranch string) bool {
	for id, stack := range o.stacks {
		if id == excludingBranch {
			continue
		}

		for _, c := range stack.spec.Containers {
			if c.Name == containerName {
				return true
			}
		}
	}

	return false
}

func (o *Orchestrator) buildStatusLocked(ctx context.Context, m *managedStack) *models.SupabaseStackStatus {
	services := make([]models.SupabaseServiceStatus, 0, len(m.spec.Containers))
	allRunning := true

	for _, c := range m.spec.Containers {
		state := "stopped"

		if info, exists, err := o.runtime.Inspect(ctx, c.Name); err == nil && exists {
			state = info.State

			if !info.Running {
				allRunning = false
			}
		} else {
			allRunning = false
		}

		services = append(services, models.SupabaseServiceStatus{
			Name:          c.Service,
			ContainerName: c.Name,
			Image:         c.Image,
			State:         state,
			Shared:        c.Shared,
			MemoryLimitMB: c.MemoryLimitMB,
			Port:          c.ExposedPort,
			URL:           serviceURLForSpec(m.spec.URLs, c.Service),
		})
	}

	stackState := containerStateRunning
	if len(services) > 0 && !allRunning {
		stackState = "degraded"
	}

	cloneEgressWarning := ""

	if m.spec.NetworkIsolated && m.attachedCloneContainer != "" {
		externalNets, inspectErr := o.cloneExternalNetworks(ctx, m.attachedCloneContainer, m.spec.InternalNetwork)

		switch {
		case inspectErr != nil:
			cloneEgressWarning = fmt.Sprintf(
				"unable to verify clone container %q network isolation: %v",
				m.attachedCloneContainer,
				inspectErr,
			)
		case len(externalNets) > 0:
			cloneEgressWarning = fmt.Sprintf(
				"clone container %q remains attached to non-internal network(s) [%s]; "+
					"clone-side outbound egress is not fully blocked at the network layer",
				m.attachedCloneContainer,
				strings.Join(externalNets, ", "),
			)
			if !m.sinksApplied {
				cloneEgressWarning += "; safe database egress sinks have not been applied"
			}
		}
	}

	return &models.SupabaseStackStatus{
		BranchID:           m.branchID,
		Profile:            m.spec.Profile,
		State:              stackState,
		PerBranchMemoryMB:  m.spec.PerBranchMemoryMB,
		SharedMemoryMB:     m.spec.SharedMemoryMB,
		Services:           services,
		URLs:               m.spec.URLs,
		AnonKey:            m.anonKey,
		ServiceRoleKey:     m.serviceKey,
		SafeSinksEnabled:   m.spec.BlockExternalWebhooks && m.spec.BlockExternalEmail,
		SinksApplied:       m.sinksApplied,
		NetworkIsolated:    m.spec.NetworkIsolated,
		InternalNetwork:    m.spec.InternalNetwork,
		CloneEgressWarning: cloneEgressWarning,
		IssueRef:           m.req.IssueRef,
		UpdatedAt:          m.updatedAt,
	}
}

func serviceURLForSpec(urls models.SupabaseURLs, service string) string {
	switch service {
	case serviceKong:
		return urls.API
	case "postgrest":
		return urls.REST
	case "auth":
		return urls.Auth
	case "mailpit":
		return urls.MailpitUI
	case "realtime":
		return urls.Realtime
	case "storage":
		return urls.Storage
	case "functions":
		return urls.EdgeFunctions
	case "studio":
		return urls.Studio
	case ServicePreviewApp:
		return urls.App
	default:
		return ""
	}
}
