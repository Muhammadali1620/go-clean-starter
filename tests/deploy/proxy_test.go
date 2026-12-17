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

// caddyfileDirectives is docker/proxy/Caddyfile without its comment lines, each line trimmed.
func caddyfileDirectives(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "docker", "proxy", "Caddyfile"))
	require.NoError(t, err)
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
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

func grep(lines []string, prefix string) []string {
	var out []string
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}
