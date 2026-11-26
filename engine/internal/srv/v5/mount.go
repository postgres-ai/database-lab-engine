/*
2026 © Postgres.ai
*/

package v5

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/gorilla/mux"
)

// probedMethods are the methods tried to tell an unknown path from a known path asked with the
// wrong method.
var probedMethods = []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

// Config is what the API needs from the engine.
type Config struct {
	// Prefix is the path prefix of the API. DefaultPrefix is used when it is empty.
	Prefix string
	// MaxBodyBytes is the request body limit. DefaultMaxBodyBytes is used when it is zero.
	MaxBodyBytes int64
	// Authorize wraps a handler that needs an authenticated caller. The routes at the root path
	// keep their own authorization; this one protects the endpoints registered with Handle.
	Authorize func(http.HandlerFunc) http.HandlerFunc
	// Engine reports the version and the edition of the engine.
	Engine func() EngineInfo
	// Runtime reports the facts a capability depends on. It may be nil.
	Runtime func() Runtime
}

// API is the versioned API mounted on a router.
type API struct {
	cfg    Config
	root   *mux.Router
	native *mux.Router
	// bridged holds the root routes that are also served under the prefix.
	bridged map[*mux.Route]struct{}
	handler http.Handler
}

// Mount attaches the API to root under cfg.Prefix and returns it, so the caller can register
// endpoints with Handle.
//
// Every route already registered on root is also served under the prefix, wrapped in the
// envelope: GET /status and GET /api/v5/status run the same handler. Call Mount after the API
// routes and before any catch-all route such as a static file server, because a route registered
// later is not bridged and a catch-all registered earlier would shadow the prefix.
func Mount(root *mux.Router, cfg Config) *API {
	if cfg.Prefix == "" {
		cfg.Prefix = DefaultPrefix
	}

	if cfg.MaxBodyBytes == 0 {
		cfg.MaxBodyBytes = DefaultMaxBodyBytes
	}

	if cfg.Authorize == nil {
		cfg.Authorize = func(h http.HandlerFunc) http.HandlerFunc { return h }
	}

	if cfg.Engine == nil {
		cfg.Engine = func() EngineInfo { return EngineInfo{} }
	}

	a := &API{cfg: cfg, root: root, native: mux.NewRouter(), bridged: bridgeableRoutes(root)}

	a.native.NotFoundHandler = http.HandlerFunc(a.bridge)
	a.native.MethodNotAllowedHandler = http.HandlerFunc(a.bridge)

	a.Handle(http.MethodGet, "/", a.capabilities)
	a.Handle(http.MethodGet, capabilitiesPath, a.capabilities)

	engineVersion := func() string { return cfg.Engine().Version }

	a.handler = withRequestState(engineVersion,
		withSecurityHeaders(
			withTranslation(cfg.Prefix,
				withRecover(
					withBodyGuard(cfg.Prefix, cfg.MaxBodyBytes,
						stripPrefix(cfg.Prefix, a.native))))))

	root.PathPrefix(cfg.Prefix + "/").Handler(a.handler)
	root.Path(cfg.Prefix).Handler(a.handler)

	return a
}

// Handle registers an authorized endpoint. The path is relative to the prefix and uses the
// gorilla/mux template syntax.
func (a *API) Handle(method, path string, fn HandlerFunc) {
	a.native.Handle(path, a.cfg.Authorize(Handle(fn))).Methods(method)
}

// WalkNative walks every endpoint registered directly on this API with Handle.
func (a *API) WalkNative(fn mux.WalkFunc) error {
	return a.native.Walk(fn)
}

// ServeHTTP serves a request whose path starts with the prefix.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.handler.ServeHTTP(w, r)
}

// bridgeableRoutes collects the routes registered on root so far that have a handler.
func bridgeableRoutes(root *mux.Router) map[*mux.Route]struct{} {
	routes := make(map[*mux.Route]struct{})

	// the walk function returns no error, so Walk cannot fail.
	_ = root.Walk(func(route *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		if route.GetHandler() != nil {
			routes[route] = struct{}{}
		}

		return nil
	})

	return routes
}

// stripPrefix removes the API prefix from the request path, so the endpoints and the root routes
// match the same relative path.
func stripPrefix(prefix string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stripped := r.Clone(r.Context())
		stripped.URL.Path = relativePath(r.URL.Path, prefix)
		stripped.URL.RawPath = ""

		if r.URL.RawPath != "" {
			stripped.URL.RawPath = relativePath(r.URL.RawPath, prefix)
		}

		next.ServeHTTP(w, stripped)
	})
}

func relativePath(path, prefix string) string {
	rel := strings.TrimPrefix(path, prefix)
	if rel == "" {
		return "/"
	}

	return rel
}

// bridge serves a request no endpoint of this package matched by the handler registered for the
// same path at the root. The response reaches the client through the translator, as an envelope.
func (a *API) bridge(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") != "" {
		WriteError(w, r, NewError(CodeBadRequest, "connection upgrades are served at the root path only"))
		return
	}

	if a.bridges(r) {
		a.root.ServeHTTP(w, r)
		return
	}

	allowed := a.allowedMethods(r)
	if len(allowed) == 0 {
		WriteError(w, r, Errorf(CodeNotFound, "no endpoint at %s %s; list the endpoints with GET %s/capabilities",
			r.Method, a.cfg.Prefix+r.URL.Path, a.cfg.Prefix))

		return
	}

	w.Header().Set("Allow", strings.Join(allowed, ", "))
	WriteError(w, r, Errorf(CodeMethodNotAllowed, "%s is not allowed at %s", r.Method, a.cfg.Prefix+r.URL.Path).
		WithDetail("allowed", allowed))
}

// bridges reports whether a root route registered before Mount serves the request.
func (a *API) bridges(r *http.Request) bool {
	var match mux.RouteMatch

	if !a.root.Match(r, &match) || match.MatchErr != nil || match.Route == nil {
		return false
	}

	_, ok := a.bridged[match.Route]

	return ok
}

// serves reports whether an endpoint of this package serves the request.
func (a *API) serves(r *http.Request) bool {
	var match mux.RouteMatch

	return a.native.Match(r, &match) && match.MatchErr == nil && match.Route != nil
}

// mounted reports whether anything serves the method and the relative path.
func (a *API) mounted(method, path string) bool {
	r := &http.Request{Method: method, URL: &url.URL{Path: path}, Header: http.Header{}}

	return a.serves(r) || a.bridges(r)
}

// allowedMethods lists the methods that are served at the path of the request.
func (a *API) allowedMethods(r *http.Request) []string {
	var allowed []string

	for _, method := range probedMethods {
		if a.mounted(method, r.URL.Path) {
			allowed = append(allowed, method)
		}
	}

	return allowed
}
