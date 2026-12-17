package deploy_test

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// The server compose file (docker/docker-compose.yml, docs/server_deploy.md): one image for every app part, only
// the TLS proxy published, PostgreSQL and Redis with their own variables only, the internet-facing parts
// hardened. Optional modules add their parts (backup_compose_test.go).

type serverService struct {
	Image         string                       `yaml:"image"`
	Build         any                          `yaml:"build"`
	ContainerName string                       `yaml:"container_name"`
	Command       any                          `yaml:"command"`
	Entrypoint    []string                     `yaml:"entrypoint"`
	Ports         []string                     `yaml:"ports"`
	Expose        []string                     `yaml:"expose"`
	Profiles      []string                     `yaml:"profiles"`
	EnvFile       []string                     `yaml:"env_file"`
	Volumes       []string                     `yaml:"volumes"`
	DependsOn     map[string]map[string]string `yaml:"depends_on"`
	Healthcheck   map[string]any               `yaml:"healthcheck"`
	Networks      []string                     `yaml:"networks"`
	Restart       string                       `yaml:"restart"`
	Tmpfs         []string                     `yaml:"tmpfs"`
	Environment   map[string]string            `yaml:"environment"`
	MemLimit      string                       `yaml:"mem_limit"`
	ShmSize       string                       `yaml:"shm_size"`
	Cpus          any                          `yaml:"cpus"`
	ReadOnly      bool                         `yaml:"read_only"`
	CapDrop       []string                     `yaml:"cap_drop"`
	CapAdd        []string                     `yaml:"cap_add"`
	SecurityOpt   []string                     `yaml:"security_opt"`
	PidsLimit     int                          `yaml:"pids_limit"`
}

type serverComposeFile struct {
	Name     string                   `yaml:"name"`
	XApp     any                      `yaml:"x-app"`
	Services map[string]serverService `yaml:"services"`
	Networks map[string]any           `yaml:"networks"`
	Volumes  map[string]any           `yaml:"volumes"`
}

func readServerCompose(t *testing.T, name string) serverComposeFile {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "docker", name))
	require.NoError(t, err)
	var c serverComposeFile
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	require.NoError(t, dec.Decode(&c), name)
	return c
}

// Optional modules add their compose services here (backup_compose_test.go), so their checks go with them.
var moduleComposeServices []string

// serverImage is the image of every app part: from the registry (OPS_IMAGE in env/.env), tagged by ./ops.
const serverImage = "${OPS_IMAGE:?OPS_IMAGE is not set in env/.env (run compose only through ./ops)}:${OPS_TAG:-latest}"

// appServices are the parts that run the app image, with their run mode ("" = the migrator).
var appServices = map[string]string{"api": "http", "worker": "task-worker", "scheduler": "scheduler", "bot": "bot", "migrator": ""}

// interpolated is the form of a variable compose takes from env/.env for a part that never gets env/.env.
func interpolated(name string) string {
	return "${" + name + ":?" + name + " is not set in env/.env (run compose only through ./ops)}"
}

// TestServerCompose_Layout: no app part published (only the proxy publishes), one image, every app part started
// only after a healthy PostgreSQL (and Redis), the migrator and the polling bot only on request, PostgreSQL and
// Redis with their own variables only.
func TestServerCompose_Layout(t *testing.T) {
	t.Parallel()
	c := readServerCompose(t, "docker-compose.yml")
	local := readServerCompose(t, "docker-compose.local.yml")

	var names []string
	for n := range c.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	want := append([]string{"api", "bot", "migrator", "postgres-db", "proxy", "redis-db", "scheduler", "worker"}, moduleComposeServices...)
	sort.Strings(want)
	assert.Equal(t, want, names)
	assert.NotEqual(t, local.Name, c.Name, "never the local project name: a stray run must not touch the dev services")
	assert.NotEmpty(t, c.Name)

	pg := c.Services["postgres-db"]
	assert.Equal(t, local.Services["postgres-db"].Image, pg.Image, "the same PostgreSQL as the dev and test servers")
	assert.NotEqual(t, local.Services["postgres-db"].ContainerName, pg.ContainerName)
	assert.Empty(t, pg.Ports, "the database port is never published")
	assert.Empty(t, pg.Expose)
	assert.Equal(t, []string{"./.volumes/postgresql:/var/lib/postgresql", "./.volumes/pg_tls:/etc/postgresql/tls:ro"}, pg.Volumes,
		"the data volume where the 18 image expects it; the certificate outside it")
	assert.Equal(t, []any{"postgres", "-c", "timezone=UTC", "-c", "ssl=on", "-c", "ssl_cert_file=/etc/postgresql/tls/server.crt",
		"-c", "ssl_key_file=/etc/postgresql/tls/server.key"}, pg.Command)
	assert.Equal(t, []any{"CMD-SHELL", `pg_isready -h 127.0.0.1 -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"`}, pg.Healthcheck["test"],
		"over TCP: the first start's init server listens on the socket only")
	assert.Empty(t, pg.EnvFile, "postgres-db never gets the whole env/.env")
	assert.Equal(t, map[string]string{"TZ": "UTC", "PGTZ": "UTC", "POSTGRES_USER": interpolated("POSTGRES_USER"),
		"POSTGRES_PASSWORD": interpolated("POSTGRES_PASSWORD"), "POSTGRES_DB": interpolated("POSTGRES_DB")}, pg.Environment)

	redis := c.Services["redis-db"]
	assert.Empty(t, redis.EnvFile, "redis-db never gets the whole env/.env")
	assert.Equal(t, map[string]string{"TZ": "UTC", "REDIS_PASSWORD": interpolated("REDIS_PASSWORD")}, redis.Environment)
	assert.Empty(t, redis.Ports, "Redis is never published")
	assert.Empty(t, redis.Expose)
	cmd := strings.Join(toStrings(t, redis.Command), " ")
	assert.Contains(t, cmd, "requirepass")
	assert.Contains(t, cmd, `if [ -z "$$REDIS_PASSWORD" ]`)
	assert.NotContains(t, cmd, "--requirepass", "the password is never on a command line")
	assert.Equal(t, []any{"CMD-SHELL", `REDISCLI_AUTH="$$REDIS_PASSWORD" redis-cli ping | grep -q PONG`}, redis.Healthcheck["test"])

	for n, mode := range appServices {
		s := c.Services[n]
		assert.Nil(t, s.Build, "%s: the server never builds", n)
		assert.Equal(t, serverImage, s.Image, "%s: one image for every part", n)
		assert.Equal(t, "service_healthy", s.DependsOn["postgres-db"]["condition"], "%s waits for a healthy database", n)
		assert.Equal(t, []string{"./../env/.env"}, s.EnvFile, n)
		assert.Equal(t, "1", s.Environment["CONTAINER_MODE"], "%s reads the environment only", n)
		assert.Empty(t, s.Ports, "%s publishes no port (only the proxy does)", n)
		if mode == "" {
			continue
		}
		assert.Equal(t, []any{"./app", "-mode=" + mode}, s.Command, n)
		if n != "bot" {
			assert.Equal(t, "service_healthy", s.DependsOn["redis-db"]["condition"], "%s waits for a healthy Redis", n)
		}
	}
	assert.Equal(t, []string{"8080"}, c.Services["api"].Expose, "api only inside the network (the TLS proxy reaches it)")
	assert.Equal(t, []string{"./migrator"}, c.Services["migrator"].Entrypoint)
	assert.Equal(t, []string{"tools"}, c.Services["migrator"].Profiles, "up -d never starts the migrator")
	assert.Equal(t, []string{"bot"}, c.Services["bot"].Profiles, "the polling bot only on request")
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "docker", "docker-compose.yml"))
	require.NoError(t, err)
	assert.NotContains(t, string(b), "build:")
	assert.NotContains(t, string(b), "127.0.0.1:8080", "the API port is never published, not even on loopback")
}

// TestServerCompose_Proxy: the TLS proxy is the ONLY part that publishes ports, exactly 80 and 443; it is a pinned
// Caddy that gets only OPS_DOMAIN and OPS_ACME_EMAIL (never an env file: it faces the internet), its certificates
// live in a persistent folder under .volumes, it reads its config folder read-only, it is hardened, and it sits only
// on the edge network, which holds the API and never PostgreSQL or Redis.
func TestServerCompose_Proxy(t *testing.T) {
	t.Parallel()
	c := readServerCompose(t, "docker-compose.yml")
	p := c.Services["proxy"]

	for n, s := range c.Services {
		if n != "proxy" {
			assert.Empty(t, s.Ports, "%s publishes no port: only the TLS proxy does", n)
		}
	}
	assert.Equal(t, []string{"0.0.0.0:80:80", "0.0.0.0:443:443"}, p.Ports,
		"only 80 (the certificate check, the redirect) and 443, on IPv4 only (on IPv6 Docker's userland proxy would "+
			"show every client as the gateway)")
	assert.Regexp(t, `^caddy:[0-9]+\.[0-9]+\.[0-9]+@sha256:[0-9a-f]{64}$`, p.Image, "Caddy pinned by version and digest")
	assert.Nil(t, p.Build)
	assert.Empty(t, p.EnvFile, "the internet-facing proxy never gets an env file")
	assert.Equal(t, map[string]string{
		"TZ":             "UTC",
		"OPS_DOMAIN":     interpolated("OPS_DOMAIN"),
		"OPS_ACME_EMAIL": "${OPS_ACME_EMAIL:-}",
	}, p.Environment)
	assert.Equal(t, []string{"./proxy:/etc/caddy:ro", "./.volumes/caddy/data:/data", "./.volumes/caddy/config:/config"}, p.Volumes,
		"the certificates persist; the config folder is read-only")
	assert.Equal(t, "unless-stopped", p.Restart)
	assert.Empty(t, p.Command, "the image's own command: caddy run --config /etc/caddy/Caddyfile")
	assert.Empty(t, p.Entrypoint)
	assert.Empty(t, p.Profiles, "up -d starts it")

	// Hardening: read-only root with a small /tmp, only NET_BIND_SERVICE, no privilege gain, bounded memory and
	// processes (tests/deploy/proxy_docker_test.go measures it under load).
	assert.True(t, p.ReadOnly, "read-only root: Caddy writes only /data, /config and /tmp")
	assert.Equal(t, []string{"/tmp:size=16m,mode=1777"}, p.Tmpfs)
	assert.Equal(t, []string{"ALL"}, p.CapDrop)
	assert.Equal(t, []string{"NET_BIND_SERVICE"}, p.CapAdd, "only binding 80 and 443")
	assert.Equal(t, []string{"no-new-privileges:true"}, p.SecurityOpt)
	assert.Equal(t, "512m", p.MemLimit)
	assert.Equal(t, 512, p.PidsLimit)

	assert.Equal(t, []string{"edge"}, p.Networks, "no route to PostgreSQL or Redis")
	assert.Contains(t, c.Networks, "edge")
	var onEdge []string
	for n, s := range c.Services {
		for _, net := range s.Networks {
			if net == "edge" {
				onEdge = append(onEdge, n)
			}
		}
	}
	sort.Strings(onEdge)
	assert.Equal(t, []string{"api", "proxy"}, onEdge, "the edge network holds the proxy and its backend only")
	assert.Contains(t, c.Services["api"].Networks, "backend", "the API still reaches PostgreSQL and Redis")
	for _, n := range []string{"postgres-db", "redis-db"} {
		assert.NotContains(t, c.Services[n].Networks, "edge", n)
	}
	_, err := os.Stat(filepath.Join(repoRoot(t), "docker", "proxy", "Caddyfile"))
	require.NoError(t, err, "the mounted config folder holds the Caddyfile")
}

// TestServerCompose_InterpolatedNamesMatchOps: ops refuses to run compose while one of the names the compose file
// interpolates from env/.env is set in the shell (compose would prefer the shell's value for the database while the
// app reads the file). Its list is exactly the compose file's ${NAME...} names, OPS_TAG aside (ops sets it on
// purpose).
func TestServerCompose_InterpolatedNamesMatchOps(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	b, err := os.ReadFile(filepath.Join(root, "docker", "docker-compose.yml"))
	require.NoError(t, err)
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?:^|[^$])\$\{([A-Z_][A-Z0-9_]*)`).FindAllStringSubmatch(string(b), -1) {
		if m[1] != "OPS_TAG" {
			seen[m[1]] = true
		}
	}
	var inCompose []string
	for k := range seen {
		inCompose = append(inCompose, k)
	}
	sort.Strings(inCompose)
	ops, err := os.ReadFile(filepath.Join(root, "ops"))
	require.NoError(t, err)
	var inOps []string
	for _, m := range regexp.MustCompile(`(?m)^SERVER_INTERPOLATED="([$A-Z0-9_ ]+)"$`).FindAllStringSubmatch(string(ops), -1) {
		for _, w := range strings.Fields(m[1]) {
			if w != "$SERVER_INTERPOLATED" {
				inOps = append(inOps, w)
			}
		}
	}
	sort.Strings(inOps)
	require.NotEmpty(t, inOps)
	assert.Equal(t, inCompose, inOps)
}

// TestServerCompose_ModuleBlocksArePaired: every "# >>> module: <name>" block of the compose file closes, in order
// (MODULARITY.md: removing the module deletes its blocks; tests/modularity validates the file without them).
func TestServerCompose_ModuleBlocksArePaired(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "docker", "docker-compose.yml"))
	require.NoError(t, err)
	open := ""
	for i, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "# >>> module: "):
			require.Empty(t, open, "line %d: a block inside block %s", i+1, open)
			open = strings.TrimPrefix(l, "# >>> module: ")
		case strings.HasPrefix(l, "# <<< module: "):
			require.Equal(t, open, strings.TrimPrefix(l, "# <<< module: "), "line %d", i+1)
			open = ""
		}
	}
	require.Empty(t, open, "an unclosed block")
}

// TestServerImage_Dockerfile: the image carries the app, the migrator and the migrations, and no secret; the
// build context is an allow-list.
func TestServerImage_Dockerfile(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	b, err := os.ReadFile(filepath.Join(root, "docker", "Dockerfile"))
	require.NoError(t, err)
	df := string(b)
	for _, bad := range []string{"./env", "env", "firebase", ".env", "secrets"} {
		assert.NotContains(t, df, "COPY "+bad, "the image holds no secret")
	}
	assert.NotRegexp(t, `(?m)^COPY\s+\.\s`, df, "never the whole folder")
	assert.Contains(t, df, "go build -trimpath -o /out/migrator ./cmd/migrator")
	assert.Contains(t, df, "COPY --from=builder /out/app /out/migrator ./")
	assert.Contains(t, df, "COPY migrations ./migrations")
	assert.Contains(t, df, "USER app", "a non-root user")

	ig, err := os.ReadFile(filepath.Join(root, ".dockerignore"))
	require.NoError(t, err)
	var rules []string
	for _, l := range strings.Split(string(ig), "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !strings.HasPrefix(l, "#") {
			rules = append(rules, l)
		}
	}
	assert.Equal(t, []string{"*", "!go.mod", "!go.sum", "!cmd", "!internal", "!docs", "!migrations"}, rules)
}

// TestServerFolder_GitIgnores: docker/.env (the image tag ./ops server-update writes) and its temporary file are
// never committed and never block git pull on the server; the env files are ignored except their examples.
func TestServerFolder_GitIgnores(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), ".gitignore"))
	require.NoError(t, err)
	lines := strings.Split(string(b), "\n")
	for _, want := range []string{"docker/.env", "docker/.env.ops-new", "env/*", "!env/.env.example", ".volumes"} {
		assert.Contains(t, lines, want)
	}
}

// TestOps_IsExecutable: ./ops is committed executable (a sparse server folder runs it as it is checked out).
func TestOps_IsExecutable(t *testing.T) {
	t.Parallel()
	info, err := os.Stat(filepath.Join(repoRoot(t), "ops"))
	require.NoError(t, err)
	assert.NotZero(t, info.Mode().Perm()&0o111, "ops is executable")
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func toStrings(t *testing.T, v any) []string {
	t.Helper()
	list, ok := v.([]any)
	require.True(t, ok, "%T", v)
	out := make([]string, len(list))
	for i, x := range list {
		out[i], ok = x.(string)
		require.True(t, ok)
	}
	return out
}
