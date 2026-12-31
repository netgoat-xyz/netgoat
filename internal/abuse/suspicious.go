package abuse

import (
	"net/http"
	"net/url"
	"strings"
)

// suspiciousSegments are exact path segments used by common credential,
// metadata, VCS, and backup probes. Matching is case-insensitive after URL
// decoding and slash normalization.
var suspiciousSegments = map[string]struct{}{
	".env":             {},
	".envrc":           {},
	".git":             {},
	".svn":             {},
	".hg":              {},
	".bzr":             {},
	".ds_store":        {},
	".aws":             {},
	".ssh":             {},
	".docker":          {},
	".kube":            {},
	".npmrc":           {},
	".netrc":           {},
	".htpasswd":        {},
	".htaccess":        {},
	".bash_history":    {},
	".git-credentials": {},
}

// suspiciousExactPaths are complete scanner/admin/exploit probe paths. They
// are intentionally restricted to paths that have no legitimate place on a
// generic NetGoat edge.
var suspiciousExactPaths = map[string]struct{}{
	"/wp-admin":                   {},
	"/wp-login.php":               {},
	"/wp-config.php":              {},
	"/xmlrpc.php":                 {},
	"/phpinfo.php":                {},
	"/phpmyadmin":                 {},
	"/pma":                        {},
	"/myadmin":                    {},
	"/adminer":                    {},
	"/adminer.php":                {},
	"/server-status":              {},
	"/server-info":                {},
	"/nginx_status":               {},
	"/actuator":                   {},
	"/actuator/env":               {},
	"/actuator/health":            {},
	"/actuator/gateway/routes":    {},
	"/jolokia":                    {},
	"/manager/html":               {},
	"/host-manager/html":          {},
	"/_ignition/execute-solution": {},
	"/_profiler":                  {},
	"/telescope":                  {},
	"/vendor/phpunit/phpunit/src/util/php/getcomposerroot.php": {},
	"/debug/pprof": {},
}

var suspiciousPathFragments = []string{
	"/etc/passwd",
	"/etc/shadow",
	"/proc/self/environ",
	"/proc/self/cmdline",
	"win.ini",
	"boot.ini",
	"php://",
	"expect://",
}

var suspiciousPathPrefixes = []string{
	"/wp-content/",
	"/wp-includes/",
	"/wp-admin/",
	"/phpmyadmin/",
	"/pma/",
	"/cgi-bin/",
	"/vendor/phpunit/",
	"/_ignition/",
	"/actuator/",
	"/jolokia/",
	"/solr/",
	"/druid/",
	"/jenkins/",
	"/manager/html/",
	"/host-manager/",
	"/debug/pprof/",
	"/.git/",
	"/.svn/",
	"/.hg/",
	"/.aws/",
	"/.ssh/",
}

var suspiciousQueryFragments = []string{
	"../",
	"..\\",
	"/etc/passwd",
	"/etc/shadow",
	"/proc/self/environ",
	"win.ini",
	"boot.ini",
	"php://",
	"expect://",
	".env",
	".git/",
	"\x00",
}

// SuspiciousRequest reports whether a request targets a common credential,
// VCS, scanner, traversal, or null-byte probe. It inspects only the request
// target (path and query), never headers or bodies, so benign clients are not
// scored for their user agent or content type.
func SuspiciousRequest(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}

	paths := make([]string, 0, 3)
	if r.URL.Path != "" {
		paths = append(paths, r.URL.Path)
	}
	if r.URL.RawPath != "" {
		paths = append(paths, r.URL.RawPath)
	}
	if escaped := r.URL.EscapedPath(); escaped != "" {
		paths = append(paths, escaped)
	}
	for _, candidate := range paths {
		if suspiciousTargetPath(candidate) {
			return true
		}
	}

	if query := r.URL.RawQuery; query != "" && suspiciousTargetQuery(query) {
		return true
	}
	return false
}

func suspiciousTargetPath(raw string) bool {
	for _, decoded := range decodedCandidates(raw) {
		if strings.ContainsRune(decoded, '\x00') || strings.Contains(decoded, "%00") {
			return true
		}
		normalized := strings.ReplaceAll(decoded, "\\", "/")
		if !strings.HasPrefix(normalized, "/") {
			normalized = "/" + normalized
		}
		for _, segment := range strings.Split(normalized, "/") {
			if segment == ".." {
				return true
			}
		}
		if _, exact := suspiciousExactPaths[normalized]; exact {
			return true
		}
		trimmed := strings.TrimSuffix(normalized, "/")
		if trimmed != "" {
			if _, exact := suspiciousExactPaths[trimmed]; exact {
				return true
			}
		}
		for _, prefix := range suspiciousPathPrefixes {
			if strings.HasPrefix(normalized, prefix) {
				return true
			}
		}
		for _, fragment := range suspiciousPathFragments {
			if strings.Contains(normalized, fragment) {
				return true
			}
		}
		for _, segment := range strings.Split(normalized, "/") {
			if segment == "" {
				continue
			}
			if _, sensitive := suspiciousSegments[segment]; sensitive {
				return true
			}
			if strings.HasPrefix(segment, ".env") || strings.HasPrefix(segment, ".git") {
				// `.env.local`, `.env.bak`, `.git/config` etc. A bare
				// `.gitignore` is covered too; it is a common probe target.
				return true
			}
			if strings.HasPrefix(segment, "wp-config.php") ||
				segment == "xmlrpc.php" ||
				strings.HasSuffix(segment, ".sql") ||
				strings.HasSuffix(segment, ".sql.gz") {
				return true
			}
		}
	}
	return false
}

func suspiciousTargetQuery(raw string) bool {
	for _, decoded := range decodedCandidates(raw) {
		if strings.ContainsRune(decoded, '\x00') {
			return true
		}
		normalized := strings.ToLower(strings.ReplaceAll(decoded, "\\", "/"))
		for _, fragment := range suspiciousQueryFragments {
			if strings.Contains(normalized, fragment) {
				return true
			}
		}
	}
	return false
}

// decodedCandidates emits the original value plus up to two URL-decoded forms
// so single- and double-encoded traversal/null-byte probes are visible without
// looping on malformed escapes or attacker-controlled input.
func decodedCandidates(raw string) []string {
	candidates := []string{strings.ToLower(raw)}
	current := strings.ToLower(raw)
	for i := 0; i < 2; i++ {
		decoded, err := url.PathUnescape(current)
		if err != nil {
			break
		}
		decoded = strings.ToLower(decoded)
		if decoded == current {
			break
		}
		candidates = append(candidates, decoded)
		current = decoded
	}
	return candidates
}
