/*
2026 © Postgres.ai
*/

package supabase

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultMaxObjectBytes  int64 = 64 << 20 // 64 MiB
	defaultUpstreamTimeout       = 15 * time.Second
	headerStorageSource          = "X-DBLab-Storage-Source"
	storageSourceOverlay         = "overlay"
	storageSourceUpstream        = "upstream"
	storageSourceTombstone       = "tombstone"
	storageSourceSynthetic       = "synthetic-placeholder"
	overlayDirPerm               = 0o750
)

var (
	validBucketRegexp = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)

	// Valid minimal 1x1 transparent PNG.
	syntheticPNGBytes, _ = base64.StdEncoding.DecodeString(
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=",
	)
	// Valid minimal 1x1 GIF89a.
	syntheticGIFBytes, _ = base64.StdEncoding.DecodeString(
		"R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7",
	)
	// Valid minimal 1x1 JPEG.
	syntheticJPEGBytes, _ = base64.StdEncoding.DecodeString(
		"/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAAgGBgcGBQgHBwcJCQgKDBQNDAsLDBkSEw8UHRofHh0aHBwgJC4nICIsIxwcKDcpLDAxNDQ0Hyc5" +
			"PTgyPC4zNDL/wAALCAABAAEBAREA/8QAFAABAAAAAAAAAAAAAAAAAAAACf/EABQQAQAAAAAAAAAAAAAAAAAAAAD/2gAIAQEAAD8AVN//2Q==",
	)
	// Minimal WebP RIFF container.
	syntheticWebPBytes = []byte(
		"RIFF\x1a\x00\x00\x00WEBPVP8L\x0d\x00\x00\x00\x2f\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00",
	)
	// Minimal valid PDF-1.4 document.
	syntheticPDFBytes = []byte("%PDF-1.4\n1 0 obj<<>>endobj\ntrailer<<>>\n%%EOF\n")
	// Minimal SVG image.
	syntheticSVGBytes = []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"></svg>`)
)

type objectMetadata struct {
	ContentType string    `json:"contentType"`
	ETag        string    `json:"etag"`
	Size        int64     `json:"size"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// StorageProxy is a Copy-on-Write read-through HTTP S3 proxy for a single branch.
// Writes and deletes stay isolated inside OverlayDir (using tombstones for deletes)
// while unmodified reads fall back to UpstreamURL or return MIME-matched synthetic
// placeholders for sensitive buckets.
type StorageProxy struct {
	cfg        models.StorageProxyConfig
	httpClient *http.Client
	sensitive  map[string]struct{}
	mu         sync.RWMutex
}

// NewStorageProxy creates a branch-local CoW S3 storage proxy.
func NewStorageProxy(cfg models.StorageProxyConfig, httpClient *http.Client) (*StorageProxy, error) {
	if strings.TrimSpace(cfg.OverlayDir) == "" {
		return nil, fmt.Errorf("storage proxy overlayDir must not be empty")
	}

	absOverlay, err := filepath.Abs(cfg.OverlayDir)
	if err != nil {
		return nil, fmt.Errorf("resolve overlay dir: %w", err)
	}

	cfg.OverlayDir = absOverlay

	for _, sub := range []string{"objects", "meta", "tombstones"} {
		if err := os.MkdirAll(filepath.Join(cfg.OverlayDir, sub), overlayDirPerm); err != nil {
			return nil, fmt.Errorf("create overlay %s dir: %w", sub, err)
		}
	}

	if cfg.MaxObjectBytes <= 0 {
		cfg.MaxObjectBytes = defaultMaxObjectBytes
	}

	cfg.UpstreamURL = strings.TrimRight(strings.TrimSpace(cfg.UpstreamURL), "/")
	if cfg.UpstreamURL != "" {
		if err := validateStorageUpstreamURL(cfg.UpstreamURL); err != nil {
			return nil, fmt.Errorf("invalid storage upstreamUrl: %w", err)
		}

		if !cfg.ReadThroughEnabled {
			// ReadThroughEnabled defaults to true whenever UpstreamURL is configured.
			cfg.ReadThroughEnabled = true
		}
	}

	var clientCopy http.Client
	if httpClient != nil {
		clientCopy = *httpClient
	} else {
		clientCopy = http.Client{Timeout: defaultUpstreamTimeout}
	}

	origCheckRedirect := clientCopy.CheckRedirect
	clientCopy.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := validateStorageUpstreamURL(req.URL.String()); err != nil {
			return fmt.Errorf("storage upstream redirect blocked: %w", err)
		}

		if origCheckRedirect != nil {
			return origCheckRedirect(req, via)
		}

		return nil
	}

	sensitive := make(map[string]struct{}, len(cfg.SensitiveBuckets))

	for _, b := range cfg.SensitiveBuckets {
		normalized := strings.ToLower(strings.TrimSpace(b))
		if normalized != "" {
			sensitive[normalized] = struct{}{}
		}
	}

	return &StorageProxy{
		cfg:        cfg,
		httpClient: &clientCopy,
		sensitive:  sensitive,
	}, nil
}

// ServeHTTP handles S3-style object requests for /<bucket>/<key>.
func (p *StorageProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bucket, key, err := parseBucketAndKey(r.URL.Path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		p.handleRead(w, r, bucket, key)
	case http.MethodPut, http.MethodPost:
		p.handleWrite(w, r, bucket, key)
	case http.MethodDelete:
		p.handleDelete(w, r, bucket, key)
	default:
		w.Header().Set("Allow", "GET, HEAD, PUT, POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (p *StorageProxy) handleRead(w http.ResponseWriter, r *http.Request, bucket, key string) {
	tombstonePath, ok := p.tombstonePath(bucket, key)
	if !ok {
		http.Error(w, "invalid object path", http.StatusBadRequest)

		return
	}

	objPath, ok := p.objectPath(bucket, key)
	if !ok {
		http.Error(w, "invalid object path", http.StatusBadRequest)

		return
	}

	p.mu.RLock()

	if fileExists(tombstonePath) {
		p.mu.RUnlock()
		w.Header().Set(headerStorageSource, storageSourceTombstone)
		http.NotFound(w, r)

		return
	}

	if data, err := os.ReadFile(objPath); err == nil {
		meta := p.readMeta(bucket, key)
		p.mu.RUnlock()

		ct := meta.ContentType
		if ct == "" {
			ct = detectContentType(key, data)
		}

		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))

		if meta.ETag != "" {
			w.Header().Set("ETag", meta.ETag)
		}

		w.Header().Set(headerStorageSource, storageSourceOverlay)
		w.WriteHeader(http.StatusOK)

		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}

		return
	}

	p.mu.RUnlock()

	// Sensitive buckets never contact upstream; they serve MIME-matched synthetic placeholders.
	if p.isSensitiveBucket(bucket) {
		ct, payload := syntheticPlaceholderForKey(key)
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set(headerStorageSource, storageSourceSynthetic)
		w.WriteHeader(http.StatusOK)

		if r.Method == http.MethodGet {
			_, _ = w.Write(payload)
		}

		return
	}

	if p.cfg.UpstreamURL == "" || !p.cfg.ReadThroughEnabled {
		http.NotFound(w, r)

		return
	}

	p.proxyUpstreamRead(w, r, bucket, key)
}

func (p *StorageProxy) proxyUpstreamRead(w http.ResponseWriter, r *http.Request, bucket, key string) {
	upstreamTarget := p.cfg.UpstreamURL + "/" + bucket + "/" + key

	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamTarget, nil)
	if err != nil {
		http.Error(w, "invalid upstream target", http.StatusBadGateway)

		return
	}

	if p.cfg.UpstreamAuthHeader != "" {
		upReq.Header.Set("Authorization", p.cfg.UpstreamAuthHeader)
	}

	resp, err := p.httpClient.Do(upReq)
	if err != nil {
		http.Error(w, "upstream storage unreachable", http.StatusBadGateway)

		return
	}

	defer func() { _ = resp.Body.Close() }()

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}

	if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	}

	if etag := resp.Header.Get("ETag"); etag != "" {
		w.Header().Set("ETag", etag)
	}

	w.Header().Set(headerStorageSource, storageSourceUpstream)
	w.WriteHeader(resp.StatusCode)

	if r.Method == http.MethodGet {
		_, _ = io.Copy(w, resp.Body)
	}
}

func (p *StorageProxy) handleWrite(w http.ResponseWriter, r *http.Request, bucket, key string) {
	objPath, okObj := p.objectPath(bucket, key)
	metaPath, okMeta := p.metaPath(bucket, key)
	tombstonePath, okTomb := p.tombstonePath(bucket, key)

	if !okObj || !okMeta || !okTomb {
		http.Error(w, "invalid object path", http.StatusBadRequest)

		return
	}

	limited := io.LimitReader(r.Body, p.cfg.MaxObjectBytes+1)

	data, err := io.ReadAll(limited)
	if err != nil {
		http.Error(w, "failed to read object body", http.StatusBadRequest)

		return
	}

	if int64(len(data)) > p.cfg.MaxObjectBytes {
		http.Error(w, "object exceeds maxObjectBytes", http.StatusRequestEntityTooLarge)

		return
	}

	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		ct = detectContentType(key, data)
	}

	sum := sha256.Sum256(data)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`

	p.mu.Lock()
	defer p.mu.Unlock()

	if err := writeFileAtomic(objPath, data); err != nil {
		http.Error(w, "failed to write overlay object", http.StatusInternalServerError)

		return
	}

	metaBytes, err := json.Marshal(objectMetadata{
		ContentType: ct,
		ETag:        etag,
		Size:        int64(len(data)),
		UpdatedAt:   time.Now().UTC(),
	})
	if err == nil {
		_ = writeFileAtomic(metaPath, metaBytes)
	}

	// Clear any prior tombstone so the newly written object is visible.
	_ = os.Remove(tombstonePath)

	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Type", ct)
	w.Header().Set(headerStorageSource, storageSourceOverlay)
	w.WriteHeader(http.StatusOK)
}

func (p *StorageProxy) handleDelete(w http.ResponseWriter, _ *http.Request, bucket, key string) {
	objPath, okObj := p.objectPath(bucket, key)
	metaPath, okMeta := p.metaPath(bucket, key)
	tombstonePath, okTomb := p.tombstonePath(bucket, key)

	if !okObj || !okMeta || !okTomb {
		http.Error(w, "invalid object path", http.StatusBadRequest)

		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	_ = os.Remove(objPath)
	_ = os.Remove(metaPath)

	marker := []byte(time.Now().UTC().Format(time.RFC3339Nano))
	if err := writeFileAtomic(tombstonePath, marker); err != nil {
		http.Error(w, "failed to write tombstone", http.StatusInternalServerError)

		return
	}

	w.Header().Set(headerStorageSource, storageSourceTombstone)
	w.WriteHeader(http.StatusNoContent)
}

func (p *StorageProxy) isSensitiveBucket(bucket string) bool {
	_, ok := p.sensitive[strings.ToLower(bucket)]

	return ok
}

func (p *StorageProxy) objectPath(bucket, key string) (string, bool) {
	base := filepath.Join(p.cfg.OverlayDir, "objects")
	target := filepath.Join(base, bucket, filepath.FromSlash(key))

	return target, isPathWithinBase(base, target)
}

func (p *StorageProxy) metaPath(bucket, key string) (string, bool) {
	base := filepath.Join(p.cfg.OverlayDir, "meta")
	target := filepath.Join(base, bucket, filepath.FromSlash(key)+".json")

	return target, isPathWithinBase(base, target)
}

func (p *StorageProxy) tombstonePath(bucket, key string) (string, bool) {
	base := filepath.Join(p.cfg.OverlayDir, "tombstones")
	target := filepath.Join(base, bucket, filepath.FromSlash(key)+".deleted")

	return target, isPathWithinBase(base, target)
}

func (p *StorageProxy) readMeta(bucket, key string) objectMetadata {
	mp, ok := p.metaPath(bucket, key)
	if !ok {
		return objectMetadata{}
	}

	raw, err := os.ReadFile(mp)
	if err != nil {
		return objectMetadata{}
	}

	var meta objectMetadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		return objectMetadata{}
	}

	return meta
}

func isPathWithinBase(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}

	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// validateStorageUpstreamURL blocks cloud metadata endpoints and non-HTTP schemes on upstream S3 URLs.
func validateStorageUpstreamURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("parse url: %w", err)
	}

	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("unsupported scheme %q: must be http or https", u.Scheme)
	}

	if u.User != nil {
		return fmt.Errorf("userinfo is not allowed in upstream url")
	}

	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return fmt.Errorf("upstream url host must not be empty")
	}

	if host == "metadata.google.internal" || host == "metadata" || host == "metadata.goog" {
		return fmt.Errorf("upstream host %q is blocked", host)
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsUnspecified() {
			return fmt.Errorf("upstream address %q is blocked", host)
		}
	}

	return nil
}

// parseBucketAndKey parses /<bucket>/<key> and blocks path traversal.
func parseBucketAndKey(urlPath string) (string, string, error) {
	trimmed := strings.TrimPrefix(urlPath, "/")
	if trimmed == "" {
		return "", "", errors.New("path must be /<bucket>/<key>")
	}

	slash := strings.IndexByte(trimmed, '/')
	if slash <= 0 || slash == len(trimmed)-1 {
		return "", "", errors.New("path must include both bucket and object key")
	}

	bucket := trimmed[:slash]
	rawKey := trimmed[slash+1:]

	if !validBucketRegexp.MatchString(bucket) || strings.Contains(bucket, "..") {
		return "", "", fmt.Errorf("invalid bucket name %q", bucket)
	}

	for _, seg := range strings.Split(rawKey, "/") {
		if seg == ".." || seg == "." || strings.ContainsRune(seg, '\\') || strings.ContainsRune(seg, '\x00') {
			return "", "", fmt.Errorf("invalid object key %q", rawKey)
		}
	}

	cleanKey := strings.TrimPrefix(path.Clean("/"+rawKey), "/")
	if cleanKey == "" || cleanKey == "." {
		return "", "", fmt.Errorf("invalid object key %q", rawKey)
	}

	return bucket, cleanKey, nil
}

func syntheticPlaceholderForKey(key string) (string, []byte) {
	switch strings.ToLower(path.Ext(key)) {
	case ".png":
		return "image/png", syntheticPNGBytes
	case ".jpg", ".jpeg":
		return "image/jpeg", syntheticJPEGBytes
	case ".gif":
		return "image/gif", syntheticGIFBytes
	case ".webp":
		return "image/webp", syntheticWebPBytes
	case ".svg":
		return "image/svg+xml", syntheticSVGBytes
	case ".pdf":
		return "application/pdf", syntheticPDFBytes
	case ".json":
		return "application/json", []byte(`{"synthetic":true,"placeholder":"dblab-sensitive-bucket"}`)
	case ".csv":
		return "text/csv; charset=utf-8", []byte("col1,col2\nsynthetic,placeholder\n")
	case ".txt", ".md":
		return "text/plain; charset=utf-8", []byte("dblab synthetic placeholder\n")
	default:
		return "application/octet-stream", []byte("dblab-synthetic-placeholder")
	}
}

func detectContentType(key string, data []byte) string {
	if ext := path.Ext(key); ext != "" {
		if ct := mime.TypeByExtension(strings.ToLower(ext)); ct != "" {
			return ct
		}
	}

	if len(data) > 0 {
		return http.DetectContentType(data)
	}

	return "application/octet-stream"
}

func fileExists(p string) bool {
	info, err := os.Stat(p)

	return err == nil && !info.IsDir()
}

func writeFileAtomic(target string, data []byte) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, overlayDirPerm); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".dblab-cow-*")
	if err != nil {
		return err
	}

	tmpName := tmp.Name()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)

		return err
	}

	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)

		return err
	}

	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)

		return err
	}

	return nil
}
