//go:build dockerimage && linux

package deploy_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	// >>> module: ws
	"github.com/coder/websocket"
	// <<< module: ws
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// docker/proxy/Caddyfile in the pinned Caddy image of docker/docker-compose.yml, in front of a backend that tells what
// reached it (tests/deploy/testdata/proxyecho, network alias api, as the real part has).
//
// The production Caddyfile has no test seam. Caddy takes a certificate from its own local CA instead of an ACME CA for
// a name that cannot have a public one (*.localhost): OPS_DOMAIN=dt-<id>.localhost is the only difference from the
// server, and the test proves it ran the repo's file (hash inside the container), that the certificate came from the
// local CA, and that the same file adapts to the ACME issuer for a public name.
//
// Nothing is published on the host: the test dials the proxy container's address on its own bridge network, so the
// client's real address, as the proxy sees it, is that network's gateway. Every container and network has a random
// new_project_dt_px_* name and is removed at the end; nothing touches the dev or test servers.

const (
	proxyWait      = 2 * time.Minute // a container's start and the local certificate on a loaded machine
	proxyEchoMark  = "proxyecho-backend"
	proxyMiB       = 1 << 20
	proxyAppLimit  = 10 * proxyMiB                   // MAX_BODY_SIZE's default 10M (TestProxyCaddyfile_Static ties the numbers)
	proxyAdminWait = "http://127.0.0.1:2019/config/" // ops's readiness probe (proxy_reload)
)

type proxyEnv struct {
	t       *testing.T
	id      string
	dir     string // data/, config/
	net     string
	backend string
	proxy   string
	domain  string
	ip      string // the proxy's address on the test network
	gateway string // the client's address as the proxy sees it
	pool    *x509.CertPool
	volumes []string // the service's volumes as -v flags, mapped into this test's folders
}

// proxyHardening is the compose service's hardening as docker run flags (the test runs the proxy exactly as hardened
// as the server does).
func proxyHardening(t *testing.T, s serverService) []string {
	t.Helper()
	require.True(t, s.ReadOnly, "the proxy runs read-only")
	a := []string{"--read-only"}
	for _, m := range s.Tmpfs {
		a = append(a, "--tmpfs", m)
	}
	for _, c := range s.CapDrop {
		a = append(a, "--cap-drop", c)
	}
	for _, c := range s.CapAdd {
		a = append(a, "--cap-add", c)
	}
	for _, o := range s.SecurityOpt {
		a = append(a, "--security-opt", o)
	}
	require.NotEmpty(t, s.MemLimit)
	require.Positive(t, s.PidsLimit)
	return append(a, "--memory", s.MemLimit, "--memory-swap", s.MemLimit, "--pids-limit", strconv.Itoa(s.PidsLimit))
}

// assertProxyHardened reads the running container back: the hardening is in force, not only on the command line.
func assertProxyHardened(t *testing.T, name string, s serverService) {
	t.Helper()
	var hc struct {
		ReadonlyRootfs bool
		Tmpfs          map[string]string
		CapDrop        []string
		CapAdd         []string
		SecurityOpt    []string
		Memory         int64
		PidsLimit      int64
	}
	require.NoError(t, json.Unmarshal([]byte(mustDocker(t, nil, "inspect", "-f", "{{json .HostConfig}}", name)), &hc))
	assert.True(t, hc.ReadonlyRootfs, "read-only root")
	for _, m := range s.Tmpfs {
		path, opts, _ := strings.Cut(m, ":")
		assert.Equal(t, opts, hc.Tmpfs[path], "tmpfs %s", path)
	}
	assert.Len(t, hc.Tmpfs, len(s.Tmpfs))
	capNames := func(l []string) []string { // docker stores NET_BIND_SERVICE as CAP_NET_BIND_SERVICE
		var out []string
		for _, c := range l {
			out = append(out, strings.TrimPrefix(strings.ToUpper(c), "CAP_"))
		}
		return out
	}
	assert.Equal(t, capNames(s.CapDrop), capNames(hc.CapDrop))
	assert.Equal(t, capNames(s.CapAdd), capNames(hc.CapAdd))
	assert.Equal(t, s.SecurityOpt, hc.SecurityOpt)
	assert.Equal(t, composeBytes(t, s.MemLimit), hc.Memory)
	assert.Equal(t, int64(s.PidsLimit), hc.PidsLimit)
	// And from inside: the process has only NET_BIND_SERVICE (bit 10) and cannot gain more.
	status := mustDocker(t, nil, "exec", name, "cat", "/proc/1/status")
	assert.Contains(t, status, "CapEff:\t0000000000000400", "only NET_BIND_SERVICE")
	assert.Contains(t, status, "NoNewPrivs:\t1")
	out, err := docker(t, nil, "exec", name, "touch", "/etc/caddy-write-probe")
	assert.Error(t, err, "the root is read-only: %s", out)
}

// composeBytes reads a compose byte size like 512m (binary units, as docker reads them).
func composeBytes(t *testing.T, v string) int64 {
	t.Helper()
	mult := map[byte]int64{'k': 1 << 10, 'm': 1 << 20, 'g': 1 << 30}[v[len(v)-1]]
	require.Positive(t, mult, "a size with k, m or g: %s", v)
	n, err := strconv.ParseInt(v[:len(v)-1], 10, 64)
	require.NoError(t, err, v)
	return n * mult
}

// proxyPeaks logs the proxy container's peak memory and process count (cgroup v2), the measured basis of mem_limit and
// pids_limit, and returns them.
func proxyPeaks(t *testing.T, name string) (memPeak, pidsPeak int64) {
	t.Helper()
	read := func(f string) int64 {
		out, err := docker(t, nil, "exec", name, "cat", "/sys/fs/cgroup/"+f)
		require.NoError(t, err, "%s: %s", f, out)
		n, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
		require.NoError(t, err, out)
		return n
	}
	memPeak, pidsPeak = read("memory.peak"), read("pids.peak")
	t.Logf("proxy %s: memory.peak %.1f MiB, pids.peak %d", name, float64(memPeak)/proxyMiB, pidsPeak)
	return memPeak, pidsPeak
}

// proxyEchoBinary builds the echo backend once per test binary (into the gate's run folder when there is one).
var (
	proxyEchoOnce sync.Once
	proxyEchoPath string
	proxyEchoErr  error
)

func proxyEchoBinary(t *testing.T) string {
	t.Helper()
	proxyEchoOnce.Do(func() {
		dir := os.Getenv("APP_TEST_BUILD_CACHE")
		if dir == "" {
			dir, proxyEchoErr = os.MkdirTemp("", "proxyecho")
			if proxyEchoErr != nil {
				return
			}
		}
		proxyEchoPath = filepath.Join(dir, "proxyecho")
		cmd := exec.Command("go", "build", "-o", proxyEchoPath, "./tests/deploy/testdata/proxyecho")
		cmd.Dir = repoRoot(t)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
		if out, err := cmd.CombinedOutput(); err != nil {
			proxyEchoErr = fmt.Errorf("%w: %s", err, out)
		}
	})
	require.NoError(t, proxyEchoErr)
	return proxyEchoPath
}

// newProxyEnv starts the backend and the proxy, with the proxy's config folder at confDir (the repo's docker/proxy, or
// a copy of it).
func newProxyEnv(t *testing.T, confDir string) *proxyEnv {
	t.Helper()
	e := &proxyEnv{t: t, id: hexID(t), dir: t.TempDir()}
	e.net, e.backend, e.proxy = dtPrefix+"px_net_"+e.id, dtPrefix+"px_echo_"+e.id, dtPrefix+"px_proxy_"+e.id
	e.domain = "dt-" + e.id + ".localhost"
	// data/ and config/ are NOT made here: docker makes them as root, as compose does on the server (a proxy without
	// capabilities could not write into a folder of this test's user). Removed through docker, before TempDir's cleanup.
	t.Cleanup(func() {
		cleanupDocker(t, "run", "--rm", "-v", e.dir+":/d", "alpine:3", "rm", "-rf", "/d/data", "/d/config")
	})

	mustDocker(t, nil, "network", "create", e.net)
	t.Cleanup(func() { cleanupDocker(t, "network", "rm", e.net) })
	e.gateway = strings.TrimSpace(mustDocker(t, nil, "network", "inspect", "-f", "{{range .IPAM.Config}}{{.Gateway}}{{end}}", e.net))
	require.NotNil(t, net.ParseIP(e.gateway), e.gateway)

	mustDocker(t, nil, "run", "-d", "--name", e.backend, "--network", e.net, "--network-alias", "api",
		"-v", proxyEchoBinary(t)+":/proxyecho:ro", "alpine:3", "/proxyecho")
	t.Cleanup(func() { cleanupDocker(t, "rm", "-f", e.backend) })

	// The proxy exactly as the compose service runs it: its image, its environment names (values by -e NAME), its
	// volumes with the host folders mapped into this test's folders.
	s := serverCompose(t).Services["proxy"]
	args := append([]string{"run", "-d", "--name", e.proxy, "--network", e.net}, proxyHardening(t, s)...)
	vals := map[string]string{"OPS_DOMAIN": e.domain, "OPS_ACME_EMAIL": "", "TZ": "UTC"}
	var env []string
	for name := range s.Environment {
		v, ok := vals[name]
		require.True(t, ok, "the test knows every variable of the proxy service: %s", name)
		args = append(args, "-e", name)
		env = append(env, name+"="+v)
	}
	hosts := map[string]string{"./proxy": confDir, "./.volumes/caddy/data": filepath.Join(e.dir, "data"),
		"./.volumes/caddy/config": filepath.Join(e.dir, "config")}
	for _, v := range s.Volumes {
		host, rest, ok := strings.Cut(v, ":")
		require.True(t, ok, v)
		local, ok := hosts[host]
		require.True(t, ok, "the test maps every volume of the proxy service: %s", v)
		e.volumes = append(e.volumes, "-v", local+":"+rest)
	}
	args = append(append(args, e.volumes...), s.Image)
	mustDocker(t, env, args...)
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := docker(t, nil, "logs", "--tail", "60", e.proxy) // the log helps a failure
			t.Logf("proxy log:\n%s", out)
		}
		cleanupDocker(t, "rm", "-f", e.proxy)
	})
	assertProxyHardened(t, e.proxy, s)
	e.ip = strings.TrimSpace(mustDocker(t, nil, "inspect", "-f", "{{(index .NetworkSettings.Networks \""+e.net+"\").IPAddress}}", e.proxy))
	require.NotNil(t, net.ParseIP(e.ip), e.ip)

	// The local CA's root, then a handshake that verifies the chain for the domain (never skipped).
	var root []byte
	e.eventually("the local CA root", func() bool {
		out, err := docker(t, nil, "exec", e.proxy, "cat", "/data/caddy/pki/authorities/local/root.crt")
		root = []byte(out)
		return err == nil && strings.Contains(out, "BEGIN CERTIFICATE")
	})
	e.pool = x509.NewCertPool()
	require.True(t, e.pool.AppendCertsFromPEM(root))
	e.eventually("a verified TLS handshake for "+e.domain, func() bool {
		c, err := e.dialTLS()
		if err != nil {
			return false
		}
		return c.Close() == nil
	})
	return e
}

func (e *proxyEnv) eventually(what string, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(proxyWait)
	for !cond() {
		require.True(e.t, time.Now().Before(deadline), "waited %s for %s", proxyWait, what)
		time.Sleep(200 * time.Millisecond) // polling a container's readiness
	}
}

func (e *proxyEnv) tlsConfig() *tls.Config {
	return &tls.Config{RootCAs: e.pool, ServerName: e.domain, MinVersion: tls.VersionTLS12}
}

func (e *proxyEnv) dialTLS() (*tls.Conn, error) {
	d := &net.Dialer{Timeout: 5 * time.Second}
	return tls.DialWithDialer(d, "tcp", net.JoinHostPort(e.ip, "443"), e.tlsConfig())
}

// client reaches https://<domain> and http://<domain> at the proxy container over HTTP/1.1; it never follows a
// redirect.
func (e *proxyEnv) client() *http.Client { return e.clientProto(false) }

// clientProto is client, over HTTP/2 when h2 (as browsers and phones reach the proxy).
func (e *proxyEnv) clientProto(h2 bool) *http.Client {
	tr := &http.Transport{
		ForceAttemptHTTP2: h2,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			var d net.Dialer
			return d.DialContext(ctx, network, net.JoinHostPort(e.ip, port))
		},
		TLSClientConfig:   e.tlsConfig(),
		DisableKeepAlives: true,
		// Only for a request with "Expect: 100-continue" (the over-limit body): the body waits for the proxy's go.
		ExpectContinueTimeout: 30 * time.Second,
	}
	return &http.Client{Transport: tr, Timeout: 2 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type proxyAnswer struct {
	resp *http.Response
	body string
}

func (e *proxyEnv) do(req *http.Request) proxyAnswer {
	e.t.Helper()
	resp, err := e.client().Do(req)
	require.NoError(e.t, err, "%s %s", req.Method, req.URL)
	b, err := io.ReadAll(resp.Body)
	require.NoError(e.t, err)
	require.NoError(e.t, resp.Body.Close())
	return proxyAnswer{resp: resp, body: string(b)}
}

func (e *proxyEnv) get(rawURL string) proxyAnswer {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	require.NoError(e.t, err)
	return e.do(req)
}

func (e *proxyEnv) url(path string) string { return "https://" + e.domain + path }

// echoSeen is the backend's record of a request.
type echoSeen struct {
	Marker  string              `json:"marker"`
	Port    string              `json:"port"`
	Method  string              `json:"method"`
	Path    string              `json:"path"`
	Host    string              `json:"host"`
	Headers map[string][]string `json:"headers"`
	Bytes   int64               `json:"bytes"`
	BodyErr string              `json:"body_err"`
}

func (e *proxyEnv) seen(body string) echoSeen {
	e.t.Helper()
	var s echoSeen
	require.NoError(e.t, json.Unmarshal([]byte(body), &s), body)
	require.Equal(e.t, proxyEchoMark, s.Marker)
	return s
}

// spoofed sets client-sent forwarding headers, repeated and in several spellings (the raw header map keeps them as
// sent on the wire).
func spoofed(h http.Header) {
	h["X-Real-IP"] = []string{"1.2.3.4", "1.2.3.5"}
	h["x-real-ip"] = []string{"6.6.6.6"}
	h["X-Forwarded-Proto"] = []string{"http"}
	h["x-forwarded-proto"] = []string{"http"}
	h["X-Forwarded-For"] = []string{"5.6.7.8", "7.7.7.7"}
	h["Forwarded"] = []string{"for=9.9.9.9;proto=http"}
}

// assertForwarding: whatever the client sent, the backend sees the proxy's own values only.
func (e *proxyEnv) assertForwarding(s echoSeen, where string) {
	e.t.Helper()
	assert.Equal(e.t, []string{e.gateway}, s.Headers["X-Real-Ip"], "%s: X-Real-IP is the real peer, set by the proxy", where)
	assert.Equal(e.t, []string{"https"}, s.Headers["X-Forwarded-Proto"], where)
	assert.Equal(e.t, []string{e.gateway}, s.Headers["X-Forwarded-For"], where)
	assert.NotContains(e.t, s.Headers, "Forwarded", where)
	for k, vs := range s.Headers {
		for _, v := range vs {
			for _, bad := range []string{"1.2.3.4", "1.2.3.5", "6.6.6.6", "5.6.7.8", "7.7.7.7", "9.9.9.9"} {
				assert.NotContains(e.t, v, bad, "%s: the client's value reached the backend in %s", where, k)
			}
		}
	}
	assert.Equal(e.t, e.domain, s.Host, "%s: the Host is passed as the client sent it", where)
}

// slowBody sends size bytes in n chunks, one every gap, and returns the backend's record.
func (e *proxyEnv) slowBody(size, n int, gap time.Duration) (int, echoSeen, error) {
	pr, pw := io.Pipe()
	go func() { // the paced writer of this request's body; it ends with the request
		chunk := make([]byte, size/n)
		for i := 0; i < n; i++ {
			if i > 0 {
				time.Sleep(gap) // pacing the upload: the slowness is what is tested
			}
			if _, err := pw.Write(chunk); err != nil {
				return
			}
		}
		_ = pw.Close() // the pipe's writer end; the reader sees EOF
	}()
	req, err := http.NewRequest(http.MethodPost, e.url("/api/v1/media/upload"), pr)
	if err != nil {
		return 0, echoSeen{}, err
	}
	req.ContentLength = int64(size)
	resp, err := e.client().Do(req)
	if err != nil {
		return 0, echoSeen{}, err
	}
	defer func() { _ = resp.Body.Close() }() // read below
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, echoSeen{}, err
	}
	var s echoSeen
	if err := json.Unmarshal(b, &s); err != nil {
		return resp.StatusCode, echoSeen{}, fmt.Errorf("%w: %s", err, b)
	}
	return resp.StatusCode, s, nil
}

// TestDockerImageProxy: the TLS proxy in its real image with the repo's Caddyfile (./ops test-image runs
// ^TestDockerImage).
func TestDockerImageProxy(t *testing.T) {
	confDir := filepath.Join(repoRoot(t), "docker", "proxy")
	e := newProxyEnv(t, confDir)

	t.Run("TheRepoFileInTheRealImage", func(t *testing.T) { testProxyTheRepoFile(t, e, confDir) })
	t.Run("HTTPSAndTheRedirect", func(t *testing.T) { testProxyHTTPS(t, e) })
	t.Run("ForwardingHeadersAreTheProxys", func(t *testing.T) { testProxyForwarding(t, e) })
	t.Run("BodyLimit", func(t *testing.T) { testProxyBodyLimit(t, e) })
	t.Run("HSTS", func(t *testing.T) { testProxyHSTS(t, e) })
	t.Run("HTTP2", func(t *testing.T) { testProxyHTTP2(t, e) })
	// The slow ones together: each holds a connection open for its own reason.
	t.Run("Slow", func(t *testing.T) {
		t.Run("SlowHeadersAreCut", func(t *testing.T) { t.Parallel(); testProxySlowHeaders(t, e) })
		t.Run("SlowBodyIsNeverCut", func(t *testing.T) { t.Parallel(); testProxySlowBody(t, e) })
		// >>> module: ws
		t.Run("WebSocketOutlivesTheTimeouts", func(t *testing.T) { t.Parallel(); testProxyWebSocket(t, e) })
		// <<< module: ws
	})
	t.Run("UnderLoadWithinTheLimits", func(t *testing.T) { testProxyUnderLoad(t, e) })
	t.Run("GracefulReload", testProxyReload)
	t.Run("ReadBodyCutsATrickledBody", testProxyReadBody)
}

// >>> module: ws
// testProxyWebSocket: a WebSocket through the proxy's own route of the ws module stays open past read_body and idle
// (120 s) with pings flowing both ways, then still echoes: the server timeouts do not apply to an upgraded connection.
func testProxyWebSocket(t *testing.T, e *proxyEnv) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// No client timeout: http.Client.Timeout would also bound the upgraded connection.
	hc := &http.Client{Transport: e.client().Transport}
	c, resp, err := websocket.Dial(ctx, "wss://"+e.domain+"/api/v1/ws", &websocket.DialOptions{HTTPClient: hc})
	require.NoError(t, err, "upgrade through the proxy: %v", resp)
	defer func() { _ = c.CloseNow() }()
	echoes := make(chan string, 4)
	readErr := make(chan error, 1)
	go func() { // the reader answers the backend's pings and receives the echoes
		for {
			_, b, err := c.Read(ctx)
			if err != nil {
				readErr <- err
				return
			}
			echoes <- string(b)
		}
	}()
	start := time.Now()
	for time.Since(start) < 130*time.Second { // the subject of this test is time: past the proxy's 120 s timeouts
		time.Sleep(10 * time.Second)
		pctx, pcancel := context.WithTimeout(ctx, 30*time.Second)
		err := c.Ping(pctx)
		pcancel()
		require.NoError(t, err, "ping after %s", time.Since(start).Round(time.Second))
	}
	require.NoError(t, c.Write(ctx, websocket.MessageText, []byte("still here")))
	select {
	case got := <-echoes:
		assert.Equal(t, "still here", got)
	case err := <-readErr:
		t.Fatalf("the WebSocket ended after %s: %v", time.Since(start).Round(time.Second), err)
	case <-time.After(30 * time.Second):
		t.Fatal("no echo")
	}
	assert.NoError(t, c.Close(websocket.StatusNormalClosure, "done"))
}

// <<< module: ws
// testProxyTheRepoFile: the container runs the repo's Caddyfile byte for byte; the certificate came from Caddy's local
// CA (the only test difference: a *.localhost domain); the same file adapts to the ACME issuer for a public name, with
// or without an email.
func testProxyTheRepoFile(t *testing.T, e *proxyEnv, confDir string) {
	b, err := os.ReadFile(filepath.Join(confDir, "Caddyfile"))
	require.NoError(t, err)
	h := sha256.Sum256(b)
	out := mustDocker(t, nil, "exec", e.proxy, "sha256sum", "/etc/caddy/Caddyfile")
	assert.Equal(t, hex.EncodeToString(h[:]), strings.Fields(out)[0], "the container runs the repo's Caddyfile")

	c, err := e.dialTLS()
	require.NoError(t, err)
	st := c.ConnectionState()
	require.NoError(t, c.Close())
	require.NotEmpty(t, st.PeerCertificates)
	assert.Contains(t, st.PeerCertificates[0].Issuer.CommonName, "Caddy Local Authority")
	// The read-only root did not stop the certificate from being stored where the server keeps it (.volumes/caddy/data).
	out = mustDocker(t, nil, "exec", e.proxy, "ls", "/data/caddy/certificates/local/"+e.domain)
	assert.Contains(t, strings.Fields(out), e.domain+".crt")
	assert.Contains(t, strings.Fields(out), e.domain+".key")
	assert.Equal(t, []string{e.domain}, st.PeerCertificates[0].DNSNames)

	svc := serverCompose(t).Services["proxy"]
	for _, email := range []string{"", "ops@example.com"} {
		args := append(append([]string{"run", "--rm"}, proxyHardening(t, svc)...), "-e", "OPS_DOMAIN", "-e", "OPS_ACME_EMAIL",
			"-v", confDir+":/etc/caddy:ro", svc.Image, "caddy", "adapt", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile")
		out := mustDocker(t, []string{"OPS_DOMAIN=api.example.com", "OPS_ACME_EMAIL=" + email}, args...)
		js := out[strings.Index(out, `{"apps"`):]
		js = js[:strings.Index(js, "\n")] // the config is one line; log lines may follow
		var top struct {
			Apps map[string]json.RawMessage `json:"apps"`
		}
		require.NoError(t, json.Unmarshal([]byte(js), &top))
		assert.NotContains(t, top.Apps, "pki", "a public name never uses Caddy's local CA (it would try to change the read-only trust store)")
		var cfg struct {
			Apps struct {
				TLS struct {
					Automation struct {
						Policies []struct {
							Subjects []string         `json:"subjects"`
							Issuers  []map[string]any `json:"issuers"`
						} `json:"policies"`
					} `json:"automation"`
				} `json:"tls"`
			} `json:"apps"`
		}
		require.NoError(t, json.Unmarshal([]byte(js), &cfg), js)
		require.Len(t, cfg.Apps.TLS.Automation.Policies, 1)
		p := cfg.Apps.TLS.Automation.Policies[0]
		assert.Equal(t, []string{"api.example.com"}, p.Subjects)
		require.NotEmpty(t, p.Issuers)
		for _, iss := range p.Issuers {
			assert.Equal(t, "acme", iss["module"], "a public name gets an ACME certificate, never the local CA")
			if email == "" {
				assert.NotContains(t, iss, "email")
			} else {
				assert.Equal(t, email, iss["email"])
			}
		}
		if email == "" {
			assert.Nil(t, p.Issuers[0]["ca"], "Let's Encrypt (Caddy's default ACME CA)")
		}
	}
}

// testProxyHTTPS: HTTPS reaches the API; plain HTTP is only a redirect; no HTTP/3 advert.
func testProxyHTTPS(t *testing.T, e *proxyEnv) {
	a := e.get(e.url("/health"))
	assert.Equal(t, http.StatusOK, a.resp.StatusCode)
	s := e.seen(a.body)
	assert.Equal(t, "8080", s.Port, "everything goes to the API")
	assert.Equal(t, "/health", s.Path)
	assert.Empty(t, a.resp.Header.Get("Alt-Svc"), "no HTTP/3: only TCP 443 is published")
	require.NotNil(t, a.resp.TLS)
	a = e.get(e.url("/uploads/x.png"))
	assert.Equal(t, "/uploads/x.png", e.seen(a.body).Path, "the app serves its own uploads: the proxy forwards them")

	for _, p := range []string{"/health", "/api/v1/things?x=1", "/uploads/x.png"} {
		a := e.get("http://" + e.domain + p)
		assert.Equal(t, http.StatusPermanentRedirect, a.resp.StatusCode, p)
		assert.Equal(t, "https://"+e.domain+p, a.resp.Header.Get("Location"), p)
		assert.NotContains(t, a.body, proxyEchoMark, "%s: plain HTTP never reaches a backend", p)
	}
}

// testProxyForwarding: client-sent X-Real-IP / X-Forwarded-* / Forwarded never reach the API; it sees the real peer
// and https.
func testProxyForwarding(t *testing.T, e *proxyEnv) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req, err := http.NewRequest(method, e.url("/api/v1/auth/login"), strings.NewReader("{}"))
		require.NoError(t, err)
		spoofed(req.Header)
		a := e.do(req)
		require.Equal(t, http.StatusOK, a.resp.StatusCode)
		e.assertForwarding(e.seen(a.body), "api "+method)
	}
}

// testProxyBodyLimit: a body just under MAX_BODY_SIZE reaches the API whole; one above the proxy's limit is refused
// with 413.
func testProxyBodyLimit(t *testing.T, e *proxyEnv) {
	post := func(n int) proxyAnswer {
		req, err := http.NewRequest(http.MethodPost, e.url("/api/v1/media/upload"), strings.NewReader(strings.Repeat("a", n)))
		require.NoError(t, err)
		// As curl does for a big body: without it the proxy's 413 can race the client's still-running write (the proxy
		// closes after its answer, and the client then sees a reset instead of the answer).
		req.Header.Set("Expect", "100-continue")
		return e.do(req)
	}
	a := post(proxyAppLimit - 1)
	require.Equal(t, http.StatusOK, a.resp.StatusCode)
	s := e.seen(a.body)
	assert.Equal(t, int64(proxyAppLimit-1), s.Bytes, "the whole body reached the API")
	assert.Empty(t, s.BodyErr)
	a = post(11*proxyMiB + 1)
	assert.Equal(t, http.StatusRequestEntityTooLarge, a.resp.StatusCode)
	assert.NotContains(t, a.body, proxyEchoMark, "the proxy answers it, not the API")
	// Without a length (chunked) the proxy cuts the body while it streams: the API never gets it whole. The client gets
	// the proxy's answer, or a reset when the proxy closes before the client has finished writing.
	req, err := http.NewRequest(http.MethodPost, e.url("/api/v1/media/upload"),
		io.MultiReader(strings.NewReader(strings.Repeat("a", 11*proxyMiB+1))))
	require.NoError(t, err)
	req.ContentLength = -1
	resp, err := e.client().Do(req)
	if err != nil {
		t.Logf("chunked over-limit body: %v", err)
		return
	}
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	t.Logf("chunked over-limit body: %d %.200s (read error %v)", resp.StatusCode, b, err)
	assert.NotEqual(t, http.StatusOK, resp.StatusCode, "a body over the limit never passes whole")
}

// testProxyHSTS: one year, no includeSubDomains, no preload, on every HTTPS answer.
func testProxyHSTS(t *testing.T, e *proxyEnv) {
	for _, p := range []string{"/health", "/uploads/x.png", "/api/v1/nothing"} {
		a := e.get(e.url(p))
		assert.Equal(t, []string{"max-age=31536000"}, a.resp.Header.Values("Strict-Transport-Security"), p)
	}
}

// testProxyHTTP2: the same rules over HTTP/2, as browsers and phones speak to the proxy (header names are lower case
// and repeated values merge on that path).
func testProxyHTTP2(t *testing.T, e *proxyEnv) {
	c := e.clientProto(true)
	req, err := http.NewRequest(http.MethodGet, e.url("/api/v1/auth/login"), nil)
	require.NoError(t, err)
	spoofed(req.Header)
	resp, err := c.Do(req)
	require.NoError(t, err)
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, 2, resp.ProtoMajor, "over HTTP/2")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	e.assertForwarding(e.seen(string(b)), "api over HTTP/2")
	assert.Equal(t, []string{"max-age=31536000"}, resp.Header.Values("Strict-Transport-Security"))
}

// testProxyReadBody: read_body bounds a whole request, body included. A copy of the repo's file with read_body cut to
// 3 s: a body sent slower than that is cut. (The repo's value, 120 s, is pinned by TestProxyCaddyfile_Static.)
func testProxyReadBody(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(repoRoot(t), "docker", "proxy", "Caddyfile"))
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(src), "\t\t\tread_body 120s\n"))
	conf := t.TempDir()
	require.NoError(t, os.Chmod(conf, 0o755)) // as docker/proxy in git
	require.NoError(t, os.WriteFile(filepath.Join(conf, "Caddyfile"),
		[]byte(strings.Replace(string(src), "\t\t\tread_body 120s\n", "\t\t\tread_body 3s\n", 1)), 0o644))
	e := newProxyEnv(t, conf)
	code, s, err := e.slowBody(proxyMiB, 4, 2*time.Second)
	cut := err != nil || code != http.StatusOK || s.Bytes != proxyMiB || s.BodyErr != ""
	assert.True(t, cut, "a body slower than read_body is cut (code %d, bytes %d, err %v)", code, s.Bytes, err)
}

// The load of the measured run behind mem_limit / pids_limit: idle keep-alive connections (phones between two
// requests) and concurrent uploads (the heaviest requests the API takes).
const (
	proxyLoadConns   = 400
	proxyLoadUploads = 40
)

// testProxyUnderLoad: under the compose limits, 400 open keep-alive connections and 40 concurrent 1 MiB uploads all
// work; the cgroup's peaks are logged (the measured basis of mem_limit and pids_limit) and stay under half of each
// limit.
func testProxyUnderLoad(t *testing.T, e *proxyEnv) {
	current := func() int64 {
		out := mustDocker(t, nil, "exec", e.proxy, "cat", "/sys/fs/cgroup/memory.current")
		n, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
		require.NoError(t, err, out)
		return n
	}
	before := current()
	conns := make([]*tls.Conn, proxyLoadConns)
	var wg sync.WaitGroup
	errs := make(chan error, proxyLoadConns+proxyLoadUploads)
	for i := range conns {
		wg.Add(1)
		go func(i int) { // one keep-alive connection: a request, then it stays open
			defer wg.Done()
			c, err := e.dialTLS()
			if err != nil {
				errs <- fmt.Errorf("conn %d: %w", i, err)
				return
			}
			if _, err := fmt.Fprintf(c, "GET /health HTTP/1.1\r\nHost: %s\r\n\r\n", e.domain); err != nil {
				errs <- fmt.Errorf("conn %d: %w", i, err)
				return
			}
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				errs <- fmt.Errorf("conn %d: %w", i, err)
				return
			}
			if _, err := io.Copy(io.Discard, resp.Body); err != nil || resp.StatusCode != http.StatusOK {
				errs <- fmt.Errorf("conn %d: %d %v", i, resp.StatusCode, err)
				return
			}
			conns[i] = c
		}(i)
	}
	for i := 0; i < proxyLoadUploads; i++ {
		wg.Add(1)
		go func(i int) { // one upload
			defer wg.Done()
			req, err := http.NewRequest(http.MethodPost, e.url("/api/v1/media/upload"), strings.NewReader(strings.Repeat("u", proxyMiB)))
			if err != nil {
				errs <- err
				return
			}
			resp, err := e.client().Do(req)
			if err != nil {
				errs <- fmt.Errorf("upload %d: %w", i, err)
				return
			}
			b, err := io.ReadAll(resp.Body)
			if cerr := resp.Body.Close(); cerr != nil && err == nil {
				err = cerr
			}
			if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(b), fmt.Sprintf(`"bytes":%d`, proxyMiB)) {
				errs <- fmt.Errorf("upload %d: %d %v %.200s", i, resp.StatusCode, err, b)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	open := current()
	t.Logf("proxy memory: %.1f MiB before, %.1f MiB with %d keep-alive connections open (%.1f KiB a connection, uploads done)",
		float64(before)/proxyMiB, float64(open)/proxyMiB, proxyLoadConns, float64(open-before)/1024/proxyLoadConns)
	for _, c := range conns {
		if c != nil {
			assert.NoError(t, c.Close())
		}
	}
	s := serverCompose(t).Services["proxy"]
	mem, pids := proxyPeaks(t, e.proxy)
	assert.Less(t, mem, composeBytes(t, s.MemLimit)/2, "memory headroom: the peak stays under half of mem_limit")
	assert.Less(t, pids, int64(s.PidsLimit)/2, "process headroom: the peak stays under half of pids_limit")
}

// testProxySlowHeaders: a client that never finishes its headers is cut (slow-loris).
func testProxySlowHeaders(t *testing.T, e *proxyEnv) {
	c, err := e.dialTLS()
	require.NoError(t, err)
	defer func() { _ = c.Close() }() // the probe connection: the proxy closed it already
	_, err = fmt.Fprintf(c, "GET /health HTTP/1.1\r\nHost: %s\r\n", e.domain)
	require.NoError(t, err)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(30*time.Second)))
	_, err = bufio.NewReader(c).ReadByte()
	var ne net.Error
	require.Error(t, err)
	assert.False(t, errors.As(err, &ne) && ne.Timeout(), "the proxy closed the connection within 30 s (not our deadline): %v", err)
}

// testProxySlowBody: an upload that takes longer than the header bound is never cut.
func testProxySlowBody(t *testing.T, e *proxyEnv) {
	code, s, err := e.slowBody(proxyMiB, 16, time.Second)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, int64(proxyMiB), s.Bytes, "the whole slow body arrived")
	assert.Empty(t, s.BodyErr)
}

// testProxyReload: ./ops server-update applies a pulled Caddyfile with "caddy reload" in the running proxy, after the
// same readiness probe. Here a copy of the repo's folder: the same file reloads with an upload in flight, which
// survives; a changed file is applied; a broken file is refused and the proxy keeps serving the previous one.
func testProxyReload(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(repoRoot(t), "docker", "proxy", "Caddyfile"))
	require.NoError(t, err)
	conf := t.TempDir()
	require.NoError(t, os.Chmod(conf, 0o755)) // as docker/proxy in git: the proxy has no capability to read past modes
	write := func(b []byte) { require.NoError(t, os.WriteFile(filepath.Join(conf, "Caddyfile"), b, 0o644)) }
	write(src)
	e := newProxyEnv(t, conf)
	// ops's own commands (proxy_reload and the check before server-update restarts anything; tests/ops pins them).
	reload := func() (string, error) {
		_, err := docker(t, nil, "exec", e.proxy, "wget", "-q", "-T", "2", "-O", "/dev/null", proxyAdminWait)
		require.NoError(t, err, "ops's readiness probe works in the image")
		return docker(t, nil, "exec", e.proxy, "timeout", "60", "caddy", "reload", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile")
	}
	validate := func() (string, error) {
		// As "docker compose run --rm proxy" in ops: the hardening and every volume of the service (the read-only root
		// leaves Caddy only /data and /config to write).
		s := serverCompose(t).Services["proxy"]
		args := append(append(append([]string{"run", "--rm"}, proxyHardening(t, s)...), e.volumes...),
			"-e", "OPS_DOMAIN", "-e", "OPS_ACME_EMAIL", s.Image,
			"timeout", "60", "caddy", "validate", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile")
		return docker(t, []string{"OPS_DOMAIN=" + e.domain, "OPS_ACME_EMAIL="}, args...)
	}
	out, err := validate()
	require.NoError(t, err, "the repo's file passes ops's check: %s", out)
	type upload struct {
		code int
		s    echoSeen
		err  error
	}
	// reloadUnderLoad reloads while an upload is in flight, by construction: half of its body is sent (the pipe
	// write returns only once the client took it), the reload runs, then the rest is sent. It must survive.
	reloadUnderLoad := func(what string) {
		pr, pw := io.Pipe()
		half := make(chan error, 1)
		rest := make(chan struct{})
		go func() { // the gated body writer of this upload; it ends with the request
			chunk := make([]byte, proxyMiB/2)
			if _, err := pw.Write(chunk); err != nil {
				half <- err
				return
			}
			half <- nil
			<-rest
			if _, err := pw.Write(chunk); err != nil {
				return
			}
			_ = pw.Close() // the pipe's writer end; the reader sees EOF
		}()
		done := make(chan upload, 1)
		go func() { // the upload; its result is read below
			req, err := http.NewRequest(http.MethodPost, e.url("/api/v1/media/upload"), pr)
			if err != nil {
				done <- upload{err: err}
				return
			}
			req.ContentLength = proxyMiB
			resp, err := e.client().Do(req)
			if err != nil {
				done <- upload{err: err}
				return
			}
			b, err := io.ReadAll(resp.Body)
			if cerr := resp.Body.Close(); err == nil {
				err = cerr
			}
			var s echoSeen
			if err == nil {
				err = json.Unmarshal(b, &s)
			}
			done <- upload{resp.StatusCode, s, err}
		}()
		select {
		case err := <-half:
			require.NoError(t, err, "the first half of the body was sent")
		case <-time.After(proxyWait):
			t.Fatal("the first half of the upload was never taken")
		}
		out, err := reload()
		close(rest)
		require.NoError(t, err, "%s reloads: %s", what, out)
		u := <-done
		require.NoError(t, u.err)
		assert.Equal(t, http.StatusOK, u.code, what)
		assert.Equal(t, int64(proxyMiB), u.s.Bytes, "the upload in flight survived the reload of %s", what)
	}
	reloadUnderLoad("the same file")
	// A changed file is applied (a header the next answer carries).
	write([]byte(strings.Replace(string(src), "\theader Strict-Transport-Security \"max-age=31536000\"\n",
		"\theader Strict-Transport-Security \"max-age=31536000\"\n\theader X-Ops-Reload yes\n", 1)))
	reloadUnderLoad("a changed file")
	assert.Equal(t, "yes", e.get(e.url("/health")).resp.Header.Get("X-Ops-Reload"), "the changed file is in force")
	// A broken file is refused with the proxy's error, and the previous one keeps serving.
	write([]byte(string(src) + "\nthis is { not a caddyfile\n"))
	out, err = validate()
	require.Error(t, err, "ops's check refuses a broken file before anything restarts")
	assert.Contains(t, out, "syntax error")
	out, err = reload()
	require.Error(t, err, "a broken file is refused")
	assert.Contains(t, out, "syntax error", "the proxy's own error, for ops to show")
	a := e.get(e.url("/health"))
	assert.Equal(t, http.StatusOK, a.resp.StatusCode, "the previous config still serves")
	assert.Equal(t, "yes", a.resp.Header.Get("X-Ops-Reload"))
	e.seen(a.body)
}
