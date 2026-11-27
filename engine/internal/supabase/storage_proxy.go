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
	"io/fs"
	"mime"
	"net"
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
	"syscall"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	// DefaultMaxObjectBytes is the default per-object size limit (32 MiB) for overlay writes.
	DefaultMaxObjectBytes int64 = 32 << 20
	// HardMaxObjectBytes is the hard server-side ceiling (64 MiB) on per-object writes.
	HardMaxObjectBytes int64 = 64 << 20
	// DefaultMaxOverlayBytes is the default per-branch disk quota (256 MiB) for CoW overlay objects.
	DefaultMaxOverlayBytes int64 = 256 << 20

	defaultUpstreamTimeout   = 15 * time.Second
	defaultUpstreamKeepAlive = 30 * time.Second
	headerStorageSource      = "X-DBLab-Storage-Source"
	storageSourceOverlay     = "overlay"
	storageSourceUpstream    = "upstream"
	storageSourceTombstone   = "tombstone"
	storageSourceSynthetic   = "synthetic-placeholder"
	overlayDirPerm           = 0o700
	mimeSniffBytes           = 512
)

var (
	validBucketRegexp = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)
	cgnatPrefix       = netip.MustParsePrefix("100.64.0.0/10")
	thisNetPrefix     = netip.MustParsePrefix("0.0.0.0/8")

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

// StorageProxyOption configures optional server-side StorageProxy behavior.
type StorageProxyOption func(*storageProxyOptions)

type storageProxyOptions struct {
	allowLoopbackForTest bool
	maxOverlayBytes      int64
}

// AllowLoopbackForTest permits loopback upstream addresses (127.0.0.0/8, ::1, localhost)
// strictly for unit tests backed by httptest.NewServer. Never enable in production.
func AllowLoopbackForTest() StorageProxyOption {
	return func(o *storageProxyOptions) {
		o.allowLoopbackForTest = true
	}
}

// WithMaxOverlayBytes overrides the per-branch overlay disk quota (default 256 MiB).
func WithMaxOverlayBytes(limit int64) StorageProxyOption {
	return func(o *storageProxyOptions) {
		if limit > 0 {
			o.maxOverlayBytes = limit
		}
	}
}

// StorageProxy is a Copy-on-Write read-through HTTP S3 proxy for a single branch.
// Writes and deletes stay isolated inside OverlayDir (using tombstones for deletes)
// while unmodified reads fall back to UpstreamURL or return MIME-matched synthetic
// placeholders for sensitive buckets.
type StorageProxy struct {
	cfg             models.StorageProxyConfig
	httpClient      *http.Client
	sensitive       map[string]struct{}
	maxOverlayBytes int64
	overlayBytes    int64
	mu              sync.RWMutex
}

// NewStorageProxy creates a branch-local CoW S3 storage proxy.
func NewStorageProxy(
	cfg models.StorageProxyConfig,
	httpClient *http.Client,
	opts ...StorageProxyOption,
) (*StorageProxy, error) {
	if strings.TrimSpace(cfg.OverlayDir) == "" {
		return nil, fmt.Errorf("storage proxy overlayDir must not be empty")
	}

	opt := storageProxyOptions{
		maxOverlayBytes: DefaultMaxOverlayBytes,
	}

	for _, fn := range opts {
		if fn != nil {
			fn(&opt)
		}
	}

	absOverlay, err := filepath.Abs(cfg.OverlayDir)
	if err != nil {
		return nil, fmt.Errorf("resolve overlay dir: %w", err)
	}

	cfg.OverlayDir = absOverlay

	if err := os.MkdirAll(cfg.OverlayDir, overlayDirPerm); err != nil {
		return nil, fmt.Errorf("create overlay dir: %w", err)
	}

	for _, sub := range []string{"objects", "meta", "tombstones"} {
		if err := os.MkdirAll(filepath.Join(cfg.OverlayDir, sub), overlayDirPerm); err != nil {
			return nil, fmt.Errorf("create overlay %s dir: %w", sub, err)
		}
	}

	if cfg.MaxObjectBytes <= 0 {
		cfg.MaxObjectBytes = DefaultMaxObjectBytes
	}

	if cfg.MaxObjectBytes > HardMaxObjectBytes {
		cfg.MaxObjectBytes = HardMaxObjectBytes
	}

	cfg.UpstreamURL = strings.TrimRight(strings.TrimSpace(cfg.UpstreamURL), "/")
	if cfg.UpstreamURL != "" {
		if err := validateStorageUpstreamURL(cfg.UpstreamURL, opt.allowLoopbackForTest); err != nil {
			return nil, fmt.Errorf("invalid storage upstreamUrl: %w", err)
		}

		if !cfg.ReadThroughEnabled {
			// ReadThroughEnabled defaults to true whenever UpstreamURL is configured.
			cfg.ReadThroughEnabled = true
		}
	}

	clientCopy := buildSafeUpstreamHTTPClient(httpClient, opt.allowLoopbackForTest)

	sensitive := make(map[string]struct{}, len(cfg.SensitiveBuckets))

	for _, b := range cfg.SensitiveBuckets {
		normalized := strings.ToLower(strings.TrimSpace(b))
		if normalized != "" {
			sensitive[normalized] = struct{}{}
		}
	}

	initialBytes := calculateDirBytes(filepath.Join(cfg.OverlayDir, "objects"))

	return &StorageProxy{
		cfg:             cfg,
		httpClient:      clientCopy,
		sensitive:       sensitive,
		maxOverlayBytes: opt.maxOverlayBytes,
		overlayBytes:    initialBytes,
	}, nil
}

func buildSafeUpstreamHTTPClient(base *http.Client, allowLoopback bool) *http.Client {
	var clientCopy http.Client
	if base != nil {
		clientCopy = *base
	} else {
		clientCopy = http.Client{Timeout: defaultUpstreamTimeout}
	}

	dialer := &net.Dialer{
		Timeout:   defaultUpstreamTimeout,
		KeepAlive: defaultUpstreamKeepAlive,
		Control:   makeUpstreamDialControl(allowLoopback),
	}

	switch tr := clientCopy.Transport.(type) {
	case *http.Transport:
		cloned := tr.Clone()
		cloned.DialContext = dialer.DialContext
		clientCopy.Transport = cloned
	case nil:
		if defTr, ok := http.DefaultTransport.(*http.Transport); ok {
			cloned := defTr.Clone()
			cloned.DialContext = dialer.DialContext
			clientCopy.Transport = cloned
		} else {
			clientCopy.Transport = &http.Transport{DialContext: dialer.DialContext}
		}
	}

	origCheckRedirect := clientCopy.CheckRedirect
	clientCopy.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := validateStorageRedirectURL(req.URL.String(), allowLoopback); err != nil {
			return fmt.Errorf("storage upstream redirect blocked: %w", err)
		}

		if origCheckRedirect != nil {
			return origCheckRedirect(req, via)
		}

		return nil
	}

	return &clientCopy
}

func makeUpstreamDialControl(allowLoopback bool) func(network, address string, c syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return fmt.Errorf("blocked invalid upstream dial address %q: %w", address, err)
		}

		addr, err := netip.ParseAddr(host)
		if err != nil {
			return fmt.Errorf("blocked non-ip upstream dial address %q: %w", host, err)
		}

		return validateUpstreamAddr(addr, allowLoopback)
	}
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

	if f, err := os.Open(objPath); err == nil {
		info, statErr := f.Stat()
		if statErr == nil && !info.IsDir() {
			meta := p.readMeta(bucket, key)
			p.mu.RUnlock()

			defer func() { _ = f.Close() }()

			ct := meta.ContentType
			if ct == "" {
				var sniff [mimeSniffBytes]byte
				n, _ := f.Read(sniff[:])
				_, _ = f.Seek(0, io.SeekStart)
				ct = detectContentType(key, sniff[:n])
			}

			w.Header().Set("Content-Type", ct)
			w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))

			if meta.ETag != "" {
				w.Header().Set("ETag", meta.ETag)
			}

			w.Header().Set(headerStorageSource, storageSourceOverlay)
			w.WriteHeader(http.StatusOK)

			if r.Method == http.MethodGet {
				_, _ = io.Copy(w, f)
			}

			return
		}

		_ = f.Close()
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
	keySegments := strings.Split(key, "/")
	escapedSegments := make([]string, len(keySegments))

	for i, seg := range keySegments {
		escapedSegments[i] = url.PathEscape(seg)
	}

	upstreamTarget := p.cfg.UpstreamURL + "/" + url.PathEscape(bucket) + "/" + strings.Join(escapedSegments, "/")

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

	ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if ct == "" {
		ct = "application/octet-stream"
	}

	w.Header().Set("Content-Type", ct)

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

type boundedSniffWriter struct {
	buf []byte
}

func (b *boundedSniffWriter) Write(p []byte) (int, error) {
	rem := mimeSniffBytes - len(b.buf)
	if rem > 0 {
		if len(p) < rem {
			b.buf = append(b.buf, p...)
		} else {
			b.buf = append(b.buf, p[:rem]...)
		}
	}

	return len(p), nil
}

func (p *StorageProxy) handleWrite(w http.ResponseWriter, r *http.Request, bucket, key string) {
	objPath, okObj := p.objectPath(bucket, key)
	metaPath, okMeta := p.metaPath(bucket, key)
	tombstonePath, okTomb := p.tombstonePath(bucket, key)

	if !okObj || !okMeta || !okTomb {
		http.Error(w, "invalid object path", http.StatusBadRequest)

		return
	}

	objDir := filepath.Dir(objPath)
	if err := os.MkdirAll(objDir, overlayDirPerm); err != nil {
		http.Error(w, "failed to prepare overlay directory", http.StatusInternalServerError)

		return
	}

	tmp, err := os.CreateTemp(objDir, ".dblab-cow-*")
	if err != nil {
		http.Error(w, "failed to create overlay temp file", http.StatusInternalServerError)

		return
	}

	tmpName := tmp.Name()
	renamed := false

	defer func() {
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()

	hasher := sha256.New()
	sniff := &boundedSniffWriter{}
	limited := io.LimitReader(r.Body, p.cfg.MaxObjectBytes+1)

	written, err := io.Copy(io.MultiWriter(tmp, hasher, sniff), limited)
	if err != nil {
		_ = tmp.Close()

		http.Error(w, "failed to read object body", http.StatusBadRequest)

		return
	}

	if err := tmp.Close(); err != nil {
		http.Error(w, "failed to finalize overlay temp file", http.StatusInternalServerError)

		return
	}

	if written > p.cfg.MaxObjectBytes {
		http.Error(w, "object exceeds maxObjectBytes", http.StatusRequestEntityTooLarge)

		return
	}

	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		ct = detectContentType(key, sniff.buf)
	}

	etag := `"` + hex.EncodeToString(hasher.Sum(nil)) + `"`

	p.mu.Lock()
	defer p.mu.Unlock()

	var prevSize int64
	if info, statErr := os.Stat(objPath); statErr == nil && !info.IsDir() {
		prevSize = info.Size()
	}

	newTotal := p.overlayBytes - prevSize + written
	if p.maxOverlayBytes > 0 && newTotal > p.maxOverlayBytes {
		http.Error(w, "branch storage overlay quota exceeded", http.StatusInsufficientStorage)

		return
	}

	if err := os.Rename(tmpName, objPath); err != nil {
		http.Error(w, "failed to commit overlay object", http.StatusInternalServerError)

		return
	}

	renamed = true
	p.overlayBytes = newTotal

	if p.overlayBytes < 0 {
		p.overlayBytes = 0
	}

	metaBytes, err := json.Marshal(objectMetadata{
		ContentType: ct,
		ETag:        etag,
		Size:        written,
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

	if info, statErr := os.Stat(objPath); statErr == nil && !info.IsDir() {
		p.overlayBytes -= info.Size()
		if p.overlayBytes < 0 {
			p.overlayBytes = 0
		}
	}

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

// validateStorageUpstreamURL blocks non-HTTP schemes, userinfo, query/fragment injection,
// cloud metadata hosts, and private/internal IP ranges on configured upstream S3 URLs.
func validateStorageUpstreamURL(rawURL string, allowLoopback bool) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("parse url: %w", err)
	}

	if u.RawQuery != "" || u.ForceQuery {
		return fmt.Errorf("query string is not allowed in upstream url")
	}

	if u.Fragment != "" {
		return fmt.Errorf("fragment is not allowed in upstream url")
	}

	return validateStorageParsedURL(u, allowLoopback)
}

func validateStorageRedirectURL(rawURL string, allowLoopback bool) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("parse url: %w", err)
	}

	if u.Fragment != "" {
		return fmt.Errorf("fragment is not allowed in upstream redirect url")
	}

	return validateStorageParsedURL(u, allowLoopback)
}

func validateStorageParsedURL(u *url.URL, allowLoopback bool) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("unsupported scheme %q: must be http or https", u.Scheme)
	}

	if u.User != nil {
		return fmt.Errorf("userinfo is not allowed in upstream url")
	}

	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "" {
		return fmt.Errorf("upstream url host must not be empty")
	}

	if host == "metadata.google.internal" || host == "metadata" || host == "metadata.goog" {
		return fmt.Errorf("upstream host %q is blocked", host)
	}

	if !allowLoopback && (host == "localhost" || strings.HasSuffix(host, ".localhost")) {
		return fmt.Errorf("upstream host %q is blocked", host)
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		return validateUpstreamAddr(addr, allowLoopback)
	}

	return nil
}

func validateUpstreamAddr(addr netip.Addr, allowLoopback bool) error {
	addr = addr.Unmap()

	if addr.IsLoopback() {
		if allowLoopback {
			return nil
		}

		return fmt.Errorf("upstream address %q is blocked (loopback)", addr)
	}

	if addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		cgnatPrefix.Contains(addr) ||
		thisNetPrefix.Contains(addr) {
		return fmt.Errorf("upstream address %q is blocked", addr)
	}

	return nil
}

func calculateDirBytes(root string) int64 {
	var total int64

	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}

		if info, infoErr := d.Info(); infoErr == nil {
			total += info.Size()
		}

		return nil
	})

	return total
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
