/*
2026 © Postgres.ai
*/

package pull

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

var (
	// ErrRemoteNotFound is returned when a remote name is not configured.
	ErrRemoteNotFound = errors.New("remote not found")
	// ErrRemoteExists is returned when adding a remote whose name already exists.
	ErrRemoteExists = errors.New("remote already exists")

	remoteNameRegexp = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
	envVarRegexp     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// IsValidRemoteName reports whether name is a safe remote identifier.
func IsValidRemoteName(name string) bool {
	return remoteNameRegexp.MatchString(name)
}

type remotesFile struct {
	Remotes []models.RemoteConfig `json:"remotes"`
}

// RemoteStore persists configured DBLab pull remotes in a JSON file (remotes.json).
type RemoteStore struct {
	path string
	mu   sync.RWMutex
	now  func() time.Time
}

// NewRemoteStore creates a RemoteStore backed by the JSON file at path.
func NewRemoteStore(path string) *RemoteStore {
	return &RemoteStore{
		path: path,
		now:  func() time.Time { return time.Now().UTC() },
	}
}

// AddRemote validates and stores a new remote configuration.
func (s *RemoteStore) AddRemote(cfg models.RemoteConfig) (models.RemoteConfig, error) {
	normalized, err := validateRemoteConfig(cfg)
	if err != nil {
		return models.RemoteConfig{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	remotes, err := s.loadLocked()
	if err != nil {
		return models.RemoteConfig{}, err
	}

	for _, existing := range remotes {
		if existing.Name == normalized.Name {
			return models.RemoteConfig{}, fmt.Errorf("%w: %s", ErrRemoteExists, normalized.Name)
		}
	}

	if normalized.AddedAt.IsZero() {
		normalized.AddedAt = s.now()
	}

	remotes = append(remotes, normalized)
	sort.Slice(remotes, func(i, j int) bool {
		return remotes[i].Name < remotes[j].Name
	})

	if err := s.saveLocked(remotes); err != nil {
		return models.RemoteConfig{}, err
	}

	return normalized, nil
}

// RemoveRemote deletes the named remote from remotes.json.
func (s *RemoteStore) RemoveRemote(name string) error {
	if !IsValidRemoteName(name) {
		return fmt.Errorf("invalid remote name %q", name)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	remotes, err := s.loadLocked()
	if err != nil {
		return err
	}

	idx := -1
	for i, existing := range remotes {
		if existing.Name == name {
			idx = i
			break
		}
	}

	if idx < 0 {
		return fmt.Errorf("%w: %s", ErrRemoteNotFound, name)
	}

	remotes = append(remotes[:idx], remotes[idx+1:]...)
	return s.saveLocked(remotes)
}

// ListRemotes returns all configured remotes sorted by name.
func (s *RemoteStore) ListRemotes() ([]models.RemoteConfig, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	remotes, err := s.loadLocked()
	if err != nil {
		return nil, err
	}

	out := make([]models.RemoteConfig, len(remotes))
	copy(out, remotes)
	return out, nil
}

// GetRemote looks up a single remote by name.
func (s *RemoteStore) GetRemote(name string) (models.RemoteConfig, error) {
	if !IsValidRemoteName(name) {
		return models.RemoteConfig{}, fmt.Errorf("invalid remote name %q", name)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	remotes, err := s.loadLocked()
	if err != nil {
		return models.RemoteConfig{}, err
	}

	for _, existing := range remotes {
		if existing.Name == name {
			return existing, nil
		}
	}

	return models.RemoteConfig{}, fmt.Errorf("%w: %s", ErrRemoteNotFound, name)
}

// ResolveToken reads the verification token from the environment variable named by remote.TokenEnv.
func ResolveToken(remote models.RemoteConfig) string {
	if remote.TokenEnv == "" {
		return ""
	}

	return os.Getenv(remote.TokenEnv)
}

func validateRemoteConfig(cfg models.RemoteConfig) (models.RemoteConfig, error) {
	cfg.Name = strings.TrimSpace(cfg.Name)
	cfg.URL = strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	cfg.TokenEnv = strings.TrimSpace(cfg.TokenEnv)

	if !IsValidRemoteName(cfg.Name) {
		return models.RemoteConfig{}, fmt.Errorf("invalid remote name %q", cfg.Name)
	}

	parsed, err := url.Parse(cfg.URL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return models.RemoteConfig{}, fmt.Errorf("invalid remote url %q: must be http or https with a host", cfg.URL)
	}

	if cfg.TokenEnv != "" && !envVarRegexp.MatchString(cfg.TokenEnv) {
		return models.RemoteConfig{}, fmt.Errorf("invalid token_env name %q", cfg.TokenEnv)
	}

	return cfg, nil
}

func (s *RemoteStore) loadLocked() ([]models.RemoteConfig, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []models.RemoteConfig{}, nil
		}

		return nil, fmt.Errorf("failed to read remotes file %s: %w", s.path, err)
	}

	if len(strings.TrimSpace(string(data))) == 0 {
		return []models.RemoteConfig{}, nil
	}

	var doc remotesFile
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("failed to parse remotes file %s: %w", s.path, err)
	}

	if doc.Remotes == nil {
		return []models.RemoteConfig{}, nil
	}

	return doc.Remotes, nil
}

func (s *RemoteStore) saveLocked(remotes []models.RemoteConfig) error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("failed to create remotes directory %s: %w", dir, err)
	}

	data, err := json.MarshalIndent(remotesFile{Remotes: remotes}, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal remotes: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".remotes-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp remotes file: %w", err)
	}

	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to set permissions on temp remotes file: %w", err)
	}

	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write temp remotes file: %w", err)
	}

	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close temp remotes file: %w", err)
	}

	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("failed to replace remotes file %s: %w", s.path, err)
	}

	cleanup = false
	return nil
}
