package deploy_test

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/labstack/gommon/bytes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
)

// caddyfileDirectives is docker/proxy/Caddyfile without its comment lines and without its module blocks (a
// module's own route is checked by the module's test), each line trimmed.
func caddyfileDirectives(t *testing.T) []string {
	t.Helper()
	return caddyfileLines(t, "")
}

// caddyfileModuleDirectives is the directives of one module's block of docker/proxy/Caddyfile.
func caddyfileModuleDirectives(t *testing.T, module string) []string {
	t.Helper()
	return caddyfileLines(t, module)
}

// caddyfileLines returns the directive lines outside every module block (module "") or inside module's blocks.
func caddyfileLines(t *testing.T, module string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "docker", "proxy", "Caddyfile"))
	require.NoError(t, err)
	var out []string
	inside := ""
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if name, ok := strings.CutPrefix(l, "# >>> module: "); ok {
			inside = name
			continue
		}
		if strings.HasPrefix(l, "# <<< module: ") {
			inside = ""
			continue
		}
		if l == "" || strings.HasPrefix(l, "#") || inside != module {
			continue
		}
		out = append(out, l)
	}
	return out
}

// oneNumber returns the number of the one directive line matching re (one group).
func oneNumber(t *testing.T, lines []string, re string) int64 {
	t.Helper()
	r := regexp.MustCompile(re)
	var found []int64
	for _, l := range lines {
		if m := r.FindStringSubmatch(l); m != nil {
			n, err := strconv.ParseInt(m[1], 10, 64)
			require.NoError(t, err)
			found = append(found, n)
		}
	}
	require.Len(t, found, 1, re)
	return found[0]
}

// TestProxyCaddyfile_Static: the proxy's numbers against the app's own defaults, the header overwrite and HSTS,
// without docker (tests/deploy/proxy_docker_test.go runs the same file in the pinned image).
func TestProxyCaddyfile_Static(t *testing.T) {
	t.Parallel()
	lines := caddyfileDirectives(t)
	text := strings.Join(lines, "\n")

	// The body limit is a little above MAX_BODY_SIZE (the app answers its own 413 below it).
	appLimit, err := bytes.Parse(config.DefaultMaxBodySize)
	require.NoError(t, err)
	proxyLimit := oneNumber(t, lines, `^max_size ([0-9]+)MiB$`) << 20
	assert.Greater(t, proxyLimit, appLimit, "the proxy never refuses a body the app accepts")
	assert.LessOrEqual(t, proxyLimit, appLimit+2<<20, "only a little above MAX_BODY_SIZE")

	// Toward the API never shorter than the app's write timeout; the front bounds the headers only.
	assert.GreaterOrEqual(t, oneNumber(t, lines, `^response_header_timeout ([0-9]+)s$`), int64(config.DefaultHTTPWriteTimeoutSeconds))
	readHeader := oneNumber(t, lines, `^read_header ([0-9]+)s$`)
	assert.Positive(t, readHeader)
	assert.LessOrEqual(t, readHeader, int64(config.DefaultHTTPReadHeaderTimeoutSeconds))
	assert.GreaterOrEqual(t, oneNumber(t, lines, `^idle ([0-9]+)s$`), int64(config.DefaultHTTPIdleTimeoutSeconds))
	// The whole request (a trickled body) is bounded, never below the app's own read timeout.
	assert.GreaterOrEqual(t, oneNumber(t, lines, `^read_body ([0-9]+)s$`), int64(config.DefaultHTTPReadTimeoutSeconds))
	for _, l := range lines {
		for _, never := range []string{"write ", "stream_timeout", "read_timeout", "write_timeout", "browse",
			"trusted_proxies", "client_ip_headers", "admin", "log", "file_server"} {
			assert.False(t, strings.HasPrefix(l, never), "%q: %s is never set (it would cut an upload, trust a client's "+
				"header, turn off the reload, log tokens or serve files the app serves itself)", l, strings.TrimSpace(never))
		}
	}
	assert.Equal(t, 1, strings.Count(text, "\ndial_timeout 5s"))
	assert.Contains(t, lines, "protocols h1 h2", "no HTTP/3: only TCP 443 is published")

	// The forwarding headers are always set by the proxy.
	snippet := regexp.MustCompile(`(?s)\(forwarded\) \{\n(.*?)\n\}`).FindStringSubmatch(text)
	require.NotNil(t, snippet)
	assert.Equal(t, []string{"header_up X-Real-IP {remote_host}", "header_up X-Forwarded-For {remote_host}",
		"header_up X-Forwarded-Proto {scheme}", "header_up -Forwarded"}, strings.Split(snippet[1], "\n"),
		"the client's scheme (always https: port 80 only redirects), never a fixed https a plain-HTTP site would lie with")
	assert.Equal(t, []string{"reverse_proxy api:8080 {"}, grep(lines, "reverse_proxy"))
	for i, l := range lines {
		if strings.HasPrefix(l, "reverse_proxy ") {
			assert.Equal(t, "import forwarded", lines[i+1], "%s overwrites the forwarding headers first", l)
		}
	}
	assert.Equal(t, []string{"handle {"}, grep(lines, "handle"), "one route: everything goes to the API")

	// HSTS, one year, nothing more.
	assert.Equal(t, []string{`header Strict-Transport-Security "max-age=31536000"`}, grep(lines, "header Strict-Transport-Security"))

	// The one domain and the optional email, and nothing else from the environment; the compose service passes
	// exactly these names (and TZ).
	assert.Contains(t, lines, `email "{$OPS_ACME_EMAIL}"`, "quoted: an empty value is an empty token (no email), not a parse error")
	assert.Contains(t, lines, "{$OPS_DOMAIN} {")
	var names []string
	for _, m := range regexp.MustCompile(`\{\$([A-Z_][A-Z0-9_]*)`).FindAllStringSubmatch(text, -1) {
		names = append(names, m[1])
	}
	sort.Strings(names)
	assert.Equal(t, []string{"OPS_ACME_EMAIL", "OPS_DOMAIN"}, names)
	assert.Equal(t, append(names, "TZ"), sortedKeys(readServerCompose(t, "docker-compose.yml").Services["proxy"].Environment))
}

// >>> module: ws
// TestProxyCaddyfile_WebSocketRoute: the ws module's route in the proxy. Its own handle (the exact path) with the
// forwarding headers, the same transport bounds as the catch-all, a stream_close_delay above the access tokens'
// lifetime (a reload must not drop every connection at once), and nothing that would cut a live tunnel.
func TestProxyCaddyfile_WebSocketRoute(t *testing.T) {
	t.Parallel()
	lines := caddyfileModuleDirectives(t, "ws")
	require.NotEmpty(t, lines)
	assert.Equal(t, []string{"handle /api/v1/ws {"}, grep(lines, "handle"))
	assert.Equal(t, []string{"reverse_proxy api:8080 {"}, grep(lines, "reverse_proxy"))
	for i, l := range lines {
		if strings.HasPrefix(l, "reverse_proxy ") {
			assert.Equal(t, "import forwarded", lines[i+1])
		}
	}
	assert.Equal(t, []string{"dial_timeout 5s"}, grep(lines, "dial_timeout"))
	assert.GreaterOrEqual(t, oneNumber(t, lines, `^response_header_timeout ([0-9]+)s$`), int64(config.DefaultHTTPWriteTimeoutSeconds))
	delay := oneNumber(t, lines, `^stream_close_delay ([0-9]+)m$`)
	assert.Greater(t, delay, int64(config.DefaultJWTAccessExpiryMinutes),
		"a reload keeps the old streams until their own token expiry ends them")
	for _, l := range lines {
		for _, never := range []string{"stream_timeout", "read_timeout", "write_timeout", "request_body", "flush_interval"} {
			assert.False(t, strings.HasPrefix(l, never), "%q: never set on the WebSocket route (it would cut a live tunnel)", l)
		}
	}
	// The block sits before the catch-all in the file (Caddy sorts the matcher-less handle last anyway).
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "docker", "proxy", "Caddyfile"))
	require.NoError(t, err)
	text := string(b)
	assert.Less(t, strings.Index(text, "handle /api/v1/ws {"), strings.Index(text, "\thandle {"))
}

// <<< module: ws
// grep returns the lines that start with prefix.
func grep(lines []string, prefix string) []string {
	var out []string
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}
