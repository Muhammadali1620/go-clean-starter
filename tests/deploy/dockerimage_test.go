//go:build dockerimage && linux

package deploy_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"new_project/tests/internal/testutil"
)

// The docker suites (./ops test-image; never in the gate: a docker build runs outside the gate's memory ceiling).
// One image is built from the working tree; every container, network, volume and folder has its own random
// new_project_dt_* name and is removed at the end. Nothing touches the dev server or the test server except the
// harness's own temporary databases on the test server. Without the tag this package needs no database; with it,
// the harness runs (TestMain below).

func TestMain(m *testing.M) { testutil.Main(m) }

// dockerWait bounds a wait for a container to be ready (initdb on a loaded machine).
const dockerWait = 2 * time.Minute

// dtPrefix names every docker object of these tests (renamed with the project by scripts/new-project.sh).
const dtPrefix = "new_project_dt_"

func hexID(t *testing.T) string {
	t.Helper()
	b := make([]byte, 6)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return hex.EncodeToString(b)
}

// docker runs docker with extra environment (values for -e NAME without a value) and returns its output.
func docker(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func mustDocker(t *testing.T, env []string, args ...string) string {
	t.Helper()
	out, err := docker(t, env, args...)
	require.NoError(t, err, "docker %v: %s", args, out)
	return out
}

// cleanupDocker runs docker in a cleanup: a failure is reported, never fatal.
func cleanupDocker(t *testing.T, args ...string) {
	if out, err := docker(t, nil, args...); err != nil && !strings.Contains(out, "No such") {
		t.Logf("cleanup docker %v: %v %s", args, err, out)
	}
}

func serverCompose(t *testing.T) serverComposeFile {
	t.Helper()
	return readServerCompose(t, "docker-compose.yml")
}

// dbEnv returns -e flags and the matching values (the values stay out of the argument list).
func dbEnv(pairs map[string]string) (flags, env []string) {
	for k, v := range pairs {
		flags = append(flags, "-e", k)
		env = append(env, k+"="+v)
	}
	return flags, env
}

// Optional modules add their image subtests (backup_docker_test.go): name -> test (the image tag).
var moduleImageTests []struct {
	name string
	run  func(t *testing.T, tag string)
}

// TestDockerImage builds the server image once and checks it, step by step.
func TestDockerImage(t *testing.T) {
	tag := dtPrefix + "img:" + hexID(t)
	start := time.Now()
	// The classic builder on two CPUs: other test runs on this machine keep their timing (BuildKit has no CPU
	// limit). The Dockerfile and the context are the ones ./ops image-build uses.
	mustDocker(t, []string{"DOCKER_BUILDKIT=0"}, "build", "--cpuset-cpus", "0,1", "--cpu-shares", "128",
		"-f", filepath.Join(repoRoot(t), "docker", "Dockerfile"), "-t", tag, repoRoot(t))
	t.Logf("image built in %s", time.Since(start).Round(time.Second))
	t.Cleanup(func() { cleanupDocker(t, "rmi", "-f", tag) })

	t.Run("FilesAndNoSecrets", func(t *testing.T) { testImageFiles(t, tag) })
	t.Run("MigratorOnTheTestServer", func(t *testing.T) { testMigratorOnTestServer(t, tag) })
	t.Run("TLSEndToEnd", func(t *testing.T) { testTLSEndToEnd(t, tag) })
	t.Run("RedisNeedsItsPassword", func(t *testing.T) { testRedisPassword(t) })
	t.Run("Bash32", func(t *testing.T) { testBash32(t) })
	t.Run("ComposeEnvRoundTrip", func(t *testing.T) { testComposeEnvRoundTrip(t, tag) })
	for _, m := range moduleImageTests {
		t.Run(m.name, func(t *testing.T) { m.run(t, tag) })
	}
}

// testImageFiles: the image has the app, the migrator and the migrations, and no secret anywhere.
func testImageFiles(t *testing.T, tag string) {
	name := dtPrefix + "list_" + hexID(t)
	mustDocker(t, nil, "create", "--name", name, tag)
	t.Cleanup(func() { cleanupDocker(t, "rm", "-f", name) })
	cmd := exec.Command("docker", "export", name)
	var tarList bytes.Buffer
	list := exec.Command("tar", "-t")
	pipe, err := cmd.StdoutPipe()
	require.NoError(t, err)
	list.Stdin = pipe
	list.Stdout = &tarList
	require.NoError(t, list.Start())
	require.NoError(t, cmd.Run())
	require.NoError(t, list.Wait())
	files := strings.Split(strings.TrimSpace(tarList.String()), "\n")
	require.Greater(t, len(files), 100)
	set := map[string]bool{}
	secret := regexp.MustCompile(`(^|/)(env/|\.env|firebase-adminsdk\.json|backup\.env)`)
	for _, f := range files {
		set[strings.TrimSuffix(f, "/")] = true
		assert.False(t, secret.MatchString(f), "a secret-like file in the image: %s", f)
	}
	migrations, err := filepath.Glob(filepath.Join(repoRoot(t), "migrations", "*.sql"))
	require.NoError(t, err)
	require.NotEmpty(t, migrations)
	for _, m := range migrations {
		assert.True(t, set["app/migrations/"+filepath.Base(m)], "the image lacks %s", filepath.Base(m))
	}
	for _, want := range []string{"app/app", "app/migrator", "app/uploads", "app/secrets"} {
		assert.True(t, set[want], "the image lacks %s", want)
	}
	for f := range set {
		if strings.HasPrefix(f, "app/") {
			// Numbered files (.tx. or not), the sum after the freeze, and the repeatable seed in its folder.
			assert.Regexp(t, `^app/(app|migrator|uploads|secrets|migrations(/[0-9]{14}_[0-9a-z_]+(\.tx)?\.(up|down)\.sql|/migrations\.sum|/repeatable(/permissions_seed\.sql)?)?)$`,
				f, "only the app, the migrator, the migrations and the empty uploads and secrets folders in /app")
		}
	}
	user := mustDocker(t, nil, "image", "inspect", "--format", "{{.Config.User}}", tag)
	assert.Equal(t, "app", strings.TrimSpace(user), "a non-root user")
}

// testMigratorOnTestServer: the image's migrator runs up, then status, against an empty temporary database on the
// test server (env as variables, never the dev server).
func testMigratorOnTestServer(t *testing.T, tag string) {
	db := testutil.NewEmptyDB(t)
	c := db.Config.Database
	require.NotEqual(t, "5443", c.Port, "never the dev server")
	flags, env := dbEnv(map[string]string{
		"APP_ENV": "testing", "DB_HOST": c.Host, "DB_PORT": c.Port, "POSTGRES_USER": c.User,
		"POSTGRES_PASSWORD": c.Password, "POSTGRES_DB": db.Name, "DB_SSLMODE": "disable",
	})
	outs := map[string]string{}
	for _, sub := range []string{"up", "status", "up"} {
		args := append(append([]string{"run", "--rm", "--network", "host"}, flags...), "--entrypoint", "./migrator", tag, sub)
		out := mustDocker(t, env, args...)
		assert.NotContains(t, out, c.Password)
		outs[sub] += out
	}
	assert.Contains(t, outs["up"], "migrated 1 files")
	assert.Contains(t, outs["up"], "the database is up to date", "the second up changes nothing")
	var n int
	require.NoError(t, db.DB.NewRaw("SELECT count(*) FROM bun_migrations").Scan(context.Background(), &n))
	assert.Equal(t, 1, n, "the init migration")
	require.NoError(t, db.DB.NewRaw("SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename = 'users'").Scan(context.Background(), &n))
	assert.Equal(t, 1, n, "the schema is there")
}

// testTLSEndToEnd: the database certificate made by ./ops server-db-cert, a throwaway PostgreSQL started with the
// server compose command, and the image's migrator with DB_SSLMODE=require in a production-like environment.
func testTLSEndToEnd(t *testing.T, tag string) {
	id := hexID(t)
	// A server folder (no go.mod, a git repository) with ops: the certificate comes from ops itself.
	dir := t.TempDir()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "ops"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ops"), b, 0o755))
	gitIn(t, dir, dir, "init", "-q")
	tls := filepath.Join(dir, "docker", ".volumes", "pg_tls")
	// The files belong to the container users (root, postgres 70): removed through docker, before TempDir's cleanup.
	t.Cleanup(func() {
		cleanupDocker(t, "run", "--rm", "-v", dir+"/docker:/d", "alpine:3", "rm", "-rf", "/d/.volumes")
	})
	cmd := exec.Command(filepath.Join(dir, "ops"), "server-db-cert")
	cmd.Dir = dir
	cmd.Env = gitEnv(dir)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	// A second run never overwrites it.
	cmd = exec.Command(filepath.Join(dir, "ops"), "server-db-cert")
	cmd.Dir = dir
	cmd.Env = gitEnv(dir)
	out, err = cmd.CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "ops never overwrites it")
	perms := mustDocker(t, nil, "run", "--rm", "-v", tls+":/tls:ro", "alpine:3", "stat", "-c", "%n %u %g %a", "/tls/server.key", "/tls/server.crt")
	assert.Equal(t, "/tls/server.key 70 70 600\n/tls/server.crt 70 70 644\n", perms)

	network := dtPrefix + "net_" + id
	mustDocker(t, nil, "network", "create", network)
	t.Cleanup(func() { cleanupDocker(t, "network", "rm", network) })
	pgName := dtPrefix + "tls_" + id
	password := "pw-" + hexID(t) + hexID(t)
	pg := serverCompose(t).Services["postgres-db"]
	var volumes []string
	for _, v := range pg.Volumes {
		if strings.HasPrefix(v, "./.volumes/pg_tls:") {
			volumes = append(volumes, "-v", tls+strings.TrimPrefix(v, "./.volumes/pg_tls"))
		}
	}
	require.Len(t, volumes, 2, "the compose file mounts pg_tls")
	pgFlags, pgEnv := dbEnv(map[string]string{"POSTGRES_USER": "appu", "POSTGRES_PASSWORD": password, "POSTGRES_DB": "appdb"})
	args := append(append(append([]string{"run", "-d", "--name", pgName, "--network", network}, pgFlags...), volumes...), pg.Image)
	args = append(args, toStrings(t, pg.Command)...)
	mustDocker(t, pgEnv, args...)
	t.Cleanup(func() { cleanupDocker(t, "rm", "-f", "-v", pgName) })
	deadline := time.Now().Add(dockerWait)
	for {
		// Over TCP: the entrypoint's temporary init server listens on the socket only.
		if _, err := docker(t, nil, "exec", pgName, "pg_isready", "-h", "127.0.0.1", "-U", "appu", "-d", "appdb"); err == nil {
			break
		}
		logs, _ := docker(t, nil, "logs", pgName)
		require.True(t, time.Now().Before(deadline), "PostgreSQL with TLS did not start: %s", logs)
		time.Sleep(200 * time.Millisecond) // polling a container's readiness
	}

	migrate := func(sslmode, sub string) (string, error) {
		flags, env := dbEnv(map[string]string{
			"DB_HOST": pgName, "DB_PORT": "5432", "POSTGRES_USER": "appu", "POSTGRES_PASSWORD": password,
			"POSTGRES_DB": "appdb", "DB_SSLMODE": sslmode,
		})
		// APP_ENV unset: production-like, as on the server.
		a := append(append([]string{"run", "--rm", "--network", network}, flags...), "--entrypoint", "./migrator", tag, sub)
		return docker(t, env, a...)
	}
	out2, err := migrate("disable", "status")
	require.Error(t, err, "production refuses an unencrypted database: %s", out2)
	assert.Contains(t, out2, "DB_SSLMODE must be require")
	for _, sub := range []string{"up", "status"} {
		o, err := migrate("require", sub)
		require.NoError(t, err, "migrator %s over TLS: %s", sub, o)
		assert.NotContains(t, o, password)
	}
	count := mustDocker(t, nil, "exec", pgName, "psql", "-U", "appu", "-d", "appdb", "-Atc", "SELECT count(*) FROM bun_migrations")
	assert.Equal(t, "1", strings.TrimSpace(count))
	// A client over the network gets an encrypted session.
	ssl := mustDocker(t, []string{"PGPASSWORD=" + password}, "run", "--rm", "--network", network, "-e", "PGPASSWORD", pg.Image,
		"psql", "host="+pgName+" user=appu dbname=appdb sslmode=require", "-Atc", "SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()")
	assert.Equal(t, "t", strings.TrimSpace(ssl))
}

// testRedisPassword: the compose Redis refuses to start without REDIS_PASSWORD, refuses commands without it,
// answers with it, keeps it off every command line, and runs as the redis user.
func testRedisPassword(t *testing.T) {
	r := serverCompose(t).Services["redis-db"]
	command := toStrings(t, r.Command)
	require.Len(t, command, 3)
	// Compose turns $$ into $ before the container sees it.
	command[2] = strings.ReplaceAll(command[2], "$$", "$")
	require.Len(t, r.Tmpfs, 1)

	out, err := docker(t, []string{"REDIS_PASSWORD="}, append([]string{"run", "--rm", "-e", "REDIS_PASSWORD", "--tmpfs", r.Tmpfs[0], r.Image}, command...)...)
	require.Error(t, err)
	assert.Contains(t, out, "REDIS_PASSWORD is not set")

	name := dtPrefix + "redis_" + hexID(t)
	// Any character works: a space, both quotes, a backslash, a dollar sign.
	password := `rp "a\b' $x ` + hexID(t)
	mustDocker(t, []string{"REDIS_PASSWORD=" + password}, append([]string{"run", "-d", "--name", name, "-e", "REDIS_PASSWORD", "--tmpfs", r.Tmpfs[0], r.Image}, command...)...)
	t.Cleanup(func() { cleanupDocker(t, "rm", "-f", "-v", name) })
	deadline := time.Now().Add(dockerWait)
	for {
		o, _ := docker(t, []string{"REDISCLI_AUTH=" + password}, "exec", "-e", "REDISCLI_AUTH", name, "redis-cli", "ping")
		if strings.TrimSpace(o) == "PONG" {
			break
		}
		require.True(t, time.Now().Before(deadline), "Redis did not answer: %s", o)
		time.Sleep(200 * time.Millisecond) // polling a container's readiness
	}
	noAuth, _ := docker(t, nil, "exec", name, "redis-cli", "ping")
	assert.Contains(t, noAuth, "NOAUTH")
	ps := mustDocker(t, nil, "exec", name, "ps", "-o", "user,args")
	assert.NotContains(t, ps, password[len(password)-12:], "the password (its random end) is on no command line")
	assert.Regexp(t, `(?m)^redis\s+redis-server`, ps, "redis-server runs as the redis user")
}

// testBash32: ops under a real bash 3.2 (the macOS bash): the help, the env file reader, the guards, the values,
// and a menu plus a confirmation on a terminal.
func testBash32(t *testing.T) {
	dir := t.TempDir()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "ops"))
	require.NoError(t, err)
	write := func(rel, content string, mode os.FileMode) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, rel), []byte(content), mode))
	}
	write("ops", string(b), 0o755)
	write("go.mod", "module x\n", 0o644)
	write("docker/docker-compose.local.yml", "name: demo\nservices:\n  postgres-db:\n    ports:\n      - \"127.0.0.1:5443:5432\"\n"+
		"  redis-db:\n    ports:\n      - \"127.0.0.1:6389:6379\"\n", 0o644)
	write("env/.env", "POSTGRES_DB=x\nOPS_IMAGE=registry.example.com/acme/demo_app\n", 0o644)
	write("env/.env.local", "export DB_HOST = \"localhost\" # dev\r\nDB_PORT='5443'\nREDIS_HOST=localhost\nREDIS_PORT=6389\n", 0o644)
	write("stubs/go", "#!/usr/bin/env bash\necho \"STUB go $*\"\n", 0o755)
	write("stubs/docker", "#!/usr/bin/env bash\necho \"STUB docker $*\"\n", 0o755)
	write("scripts/test.sh", "#!/usr/bin/env bash\necho \"STUB test.sh $*\"\n", 0o755)
	mustDocker(t, nil, "pull", "-q", "bash:3.2") // the pull's progress lines stay out of the outputs below
	user := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	base := []string{"run", "--rm", "--user", user, "-v", dir + ":/w", "-w", "/w", "-e", "PATH=/w/stubs:/usr/local/bin:/usr/bin:/bin", "bash:3.2"}
	bash := func(script string) (string, error) {
		return docker(t, nil, append(append([]string{}, base...), "bash", "-c", script)...)
	}
	version, err := bash(`echo "$BASH_VERSION"`)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(version, "3.2"), "bash %s", version)

	help, err := bash("./ops help")
	require.NoError(t, err)
	assert.Contains(t, help, "ops - one file for every command of this project.")
	assert.Contains(t, help, "server-db-cert")
	assert.NotContains(t, help, "END OF HELP")
	assert.NotContains(t, help, "module:")

	out, err := bash("./ops migrate-status; ./ops run hybrid; ./ops test-only ./tests/api 'Test X'; " +
		"./ops run nope; echo \"code=$?\"; ./ops dev http,http; echo \"code=$?\"; ./ops run hybrid,bot; echo \"code=$?\"; ./ops image-build; echo \"code=$?\"; ./ops migrate; echo \"code=$?\"; " +
		"DB_PORT=5440 ./ops migrate-status; echo \"code=$?\"; " +
		"./ops test-only \"./tests/a'b\"")
	require.NoError(t, err, out)
	for _, want := range []string{
		"STUB go run ./cmd/migrator status",
		"STUB go run ./cmd/app -mode hybrid",
		"STUB test.sh -- ./tests/api -run Test X -timeout 10m",
		"<modes> must be one of: http task-worker scheduler bot hybrid", "code=2",
		"<modes> http,http names http twice",
		"<modes>: hybrid is http,bot: use http,bot",
		"missing value: <version>",
		"needs a person at a terminal to confirm", "code=3",
		"refused: DB_HOST (from env/.env.local) and DB_PORT (from the environment)", "code=1",
		`-> scripts/test.sh -- './tests/a'\''b' -timeout 10m`,
	} {
		assert.Contains(t, out, want)
	}

	// On a terminal (docker -it on our pseudo-terminal): the numbered modes, then ONE yellow box and the word.
	p := startPTYCommand(t, "docker", append(append([]string{base[0], base[1], "-it"}, base[2:]...), "bash", "./ops", "run")...)
	p.waitFor("Modes: ")
	p.send("1 3")
	p.waitFor("Type yes to go on")
	p.send("yes")
	require.Equal(t, 0, p.wait(), p.out.String())
	assert.Contains(t, p.out.String(), "STUB go run ./cmd/app -mode http,scheduler")
	assert.Contains(t, p.out.String(), "\x1b[1;33m| CAREFUL")
}

// roundTripCase is one value that must reach one compose service byte for byte.
type roundTripCase struct{ service, variable, want string }

// Optional modules add their services' cases and env files (backup_docker_test.go).
var (
	moduleRoundTrip      func(id, pgPass string) (cases []roundTripCase, files map[string]string)
	moduleRoundTripCheck func(t *testing.T, run func(service, script string) (string, error))
)

// testComposeEnvRoundTrip: with ops's compose flags (--env-file env/.env), the values reach every part byte for
// byte: PostgreSQL and Redis through ${...} interpolation, the app (OUR image) through env/.env, the proxy only its
// own names. A password with a $, both quotes, a space and a backslash is written in single quotes (ops refuses a $
// outside them).
func testComposeEnvRoundTrip(t *testing.T, tag string) {
	id := hexID(t)
	dir := t.TempDir()
	for _, f := range []string{"docker-compose.yml", filepath.Join("backup", "backup.sh"), filepath.Join("proxy", "Caddyfile")} {
		b, err := os.ReadFile(filepath.Join(repoRoot(t), "docker", f))
		if os.IsNotExist(err) {
			continue // a removed module's file
		}
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, "docker", f)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "docker", f), b, 0o644))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "secrets"), 0o755))
	pgPass := `pa$x "q\ sp` + id   // single-quoted in the file: every character kept
	redisPass := `re"d'i s\t` + id // no $: unquoted keeps it too
	domain := "rt-" + id + ".localhost"
	repo, imgTag, ok := strings.Cut(tag, ":")
	require.True(t, ok)
	env := "POSTGRES_USER=appu\nPOSTGRES_DB=appdb\nPOSTGRES_PASSWORD='" + pgPass + "'\nREDIS_PASSWORD=" + redisPass + "\n" +
		"JWT_SECRET=jwt-" + id + "\nOPS_IMAGE=" + repo + "\nOPS_DOMAIN=" + domain + "\nOPS_ACME_EMAIL=\n"
	files := map[string]string{"env/.env": env}
	cases := []roundTripCase{
		{"postgres-db", "POSTGRES_PASSWORD", pgPass},
		{"redis-db", "REDIS_PASSWORD", redisPass},
		{"api", "POSTGRES_PASSWORD", pgPass},
		{"api", "REDIS_PASSWORD", redisPass},
		{"migrator", "POSTGRES_PASSWORD", pgPass},
		{"proxy", "OPS_DOMAIN", domain},
		{"proxy", "OPS_ACME_EMAIL", ""},
	}
	if moduleRoundTrip != nil {
		more, moreFiles := moduleRoundTrip(id, pgPass)
		cases = append(cases, more...)
		for k, v := range moreFiles {
			files[k] = v
		}
	}
	for rel, content := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o600))
	}
	project := dtPrefix + "rt_" + id
	compose := func(args ...string) (string, error) {
		cmd := exec.Command("docker", append([]string{"compose", "-p", project, "--env-file", "env/.env", "-f", "docker/docker-compose.yml"}, args...)...)
		cmd.Dir = dir
		// A clean environment, as ops runs compose (ops refuses an interpolated name set in its shell): this test
		// process has the harness's settings in its environment, and compose prefers them over env/.env.
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "OPS_TAG=" + imgTag}
		for _, k := range []string{"DOCKER_HOST", "DOCKER_CONFIG", "DOCKER_CONTEXT", "XDG_RUNTIME_DIR"} {
			if v, ok := os.LookupEnv(k); ok {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			err = fmt.Errorf("%w: %s", err, stderr.String())
		}
		return string(out), err
	}
	t.Cleanup(func() {
		if out, err := compose("down"); err != nil { // never -v: the test's own named volume goes by name below
			t.Logf("cleanup compose down: %v %s", err, out)
		}
		cleanupDocker(t, "volume", "rm", project+"_uploads")
		cleanupDocker(t, "run", "--rm", "-v", dir+":/d", "alpine:3", "rm", "-rf", "/d/docker/.volumes") // root-owned bind folders
	})
	run := func(service, script string) (string, error) {
		return compose("run", "--rm", "--no-deps", "-T", "--entrypoint", "sh", service, "-c", script)
	}
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	for _, c := range cases {
		out, err := run(c.service, `printf %s "$`+c.variable+`" | sha256sum`)
		require.NoError(t, err, "%s: %s", c.service, out)
		assert.Equal(t, sum(c.want), strings.Fields(out)[0], "%s receives %s byte for byte", c.service, c.variable)
	}
	// The internet-facing proxy sees only its own names, no secret of env/.env.
	out, err := run("proxy", "env | cut -d= -f1 | sort")
	require.NoError(t, err)
	assert.Contains(t, strings.Fields(out), "OPS_DOMAIN")
	for _, name := range strings.Fields(out) {
		assert.False(t, strings.HasPrefix(name, "POSTGRES_") || strings.HasPrefix(name, "REDIS_") || strings.HasPrefix(name, "PG") ||
			strings.HasPrefix(name, "RCLONE_") || strings.HasPrefix(name, "BACKUP_") || name == "JWT_SECRET" || name == "CONTAINER_MODE",
			"proxy sees %s", name)
	}
	// PostgreSQL and Redis never see the app's secrets.
	for _, svc := range []string{"postgres-db", "redis-db"} {
		out, err := run(svc, "env | cut -d= -f1 | sort")
		require.NoError(t, err)
		assert.NotContains(t, strings.Fields(out), "JWT_SECRET", svc)
		assert.NotContains(t, strings.Fields(out), "OPS_DOMAIN", svc)
	}
	if moduleRoundTripCheck != nil {
		moduleRoundTripCheck(t, run)
	}
}

// --- a small pseudo-terminal runner (the pattern of tests/ops) -------------------------------------------------

type ptySync struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *ptySync) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *ptySync) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

type ptyCmd struct {
	t      *testing.T
	master *os.File
	out    *ptySync
	done   chan struct{}
	code   int
}

func startPTYCommand(t *testing.T, name string, args ...string) *ptyCmd {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() }) // test cleanup: the copier may have closed it already
	require.NoError(t, unix.IoctlSetPointerInt(int(m.Fd()), unix.TIOCSPTLCK, 0))
	n, err := unix.IoctlGetInt(int(m.Fd()), unix.TIOCGPTN)
	require.NoError(t, err)
	s, err := os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|unix.O_NOCTTY, 0)
	require.NoError(t, err)
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "TERM=xterm")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s, s, s
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	require.NoError(t, cmd.Start())
	require.NoError(t, s.Close())
	p := &ptyCmd{t: t, master: m, out: &ptySync{}, done: make(chan struct{})}
	copied := make(chan struct{})
	go func() { defer close(copied); _, _ = io.Copy(p.out, m) }() // ends with EIO when the terminal closes
	go func() {
		err := cmd.Wait()
		<-copied
		var ee *exec.ExitError
		switch {
		case err == nil:
		case errors.As(err, &ee):
			p.code = ee.ExitCode()
		default:
			p.code = -1
		}
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = cmd.Process.Kill() // test cleanup: a stuck run
			<-p.done
		}
	})
	return p
}

func (p *ptyCmd) waitFor(text string) {
	p.t.Helper()
	deadline := time.Now().Add(dockerWait)
	for !strings.Contains(p.out.String(), text) {
		select {
		case <-p.done:
			require.Contains(p.t, p.out.String(), text)
			return
		case <-time.After(10 * time.Millisecond):
		}
		require.True(p.t, time.Now().Before(deadline), "waiting for %q:\n%s", text, p.out.String())
	}
}

func (p *ptyCmd) send(line string) {
	p.t.Helper()
	_, err := p.master.Write([]byte(line + "\r"))
	require.NoError(p.t, err)
}

func (p *ptyCmd) wait() int {
	p.t.Helper()
	select {
	case <-p.done:
	case <-time.After(dockerWait):
		p.t.Fatalf("did not end:\n%s", p.out.String())
	}
	return p.code
}
