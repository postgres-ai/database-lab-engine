/*
2026 © Postgres.ai
*/

package tools

import "strings"

var baseAllowedEnvKeys = map[string]struct{}{
	"PATH":          {},
	"HOME":          {},
	"TZ":            {},
	"LANG":          {},
	"LANGUAGE":      {},
	"HTTP_PROXY":    {},
	"HTTPS_PROXY":   {},
	"NO_PROXY":      {},
	"http_proxy":    {},
	"https_proxy":   {},
	"no_proxy":      {},
	"SSL_CERT_FILE": {},
	"SSL_CERT_DIR":  {},
	"SSH_AUTH_SOCK": {},
}

const (
	localeEnvPrefix = "LC_"
	osEnvPrefix     = "OS_"
)

// FilterEnv returns entries from environ whose variable name is in the base safe set
// (PATH, HOME, TZ, LANG, LANGUAGE, LC_*, proxy/TLS/SSH variables, OS_*) or starts with one of
// extraPrefixes. Engine secrets such as DBLAB_REMOTE_* tokens or CDC credentials are never forwarded.
func FilterEnv(environ []string, extraPrefixes ...string) []string {
	filtered := make([]string, 0, len(environ))

	for _, entry := range environ {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}

		if isAllowedEnvKey(key, extraPrefixes) {
			filtered = append(filtered, entry)
		}
	}

	return filtered
}

func isAllowedEnvKey(key string, extraPrefixes []string) bool {
	if _, ok := baseAllowedEnvKeys[key]; ok {
		return true
	}

	if strings.HasPrefix(key, localeEnvPrefix) || strings.HasPrefix(key, osEnvPrefix) {
		return true
	}

	for _, prefix := range extraPrefixes {
		if prefix != "" && strings.HasPrefix(key, prefix) {
			return true
		}
	}

	return false
}
