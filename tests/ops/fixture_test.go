package ops_test

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The tests of ./ops run the real script with bash in a throwaway folder. Every program a command would start
// (go, docker, air, curl, gofmt, scripts/test.sh, ...) is a stub that appends its name and arguments to a log;
// nothing real is built, started or written. ops itself has no test hook: the stubs read STUB_* variables, ops
// never does. Prompts are tested on a real pseudo-terminal (pty_linux_test.go).

// The fixture's local compose file: the project name and the ports ops reads from it.
const (
	fixtureProject   = "demo"
	fixtureDevPort   = "5443"
	fixtureTestPort  = "5445"
	fixtureRedisPort = "6389"
	fixtureLocalYML  = "name: " + fixtureProject + `
services:
  postgres-db:
    ports:
      - "127.0.0.1:` + fixtureDevPort + `:5432"
  postgres-test:
    ports:
      - "127.0.0.1:` + fixtureTestPort + `:5432"
  redis-db:
    ports:
      - "127.0.0.1:` + fixtureRedisPort + `:6379"
`
	// fixtureImage is OPS_IMAGE in the fixture's env/.env.
	fixtureImage = "registry.example.com/acme/demo_app"
)

// freePortString returns a port nothing listens on right now.
func freePortString(t testing.TB) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	return strconv.Itoa(port)
}

// repoFile is a path in the repository.
func repoFile(t testing.TB, rel ...string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join(append([]string{"..", ".."}, rel...)...))
	require.NoError(t, err)
	return p
}

// opsSource is the repository's ops.
func opsSource(t testing.TB) string { return repoFile(t, "ops") }

func readOps(t testing.TB) string {
	t.Helper()
	b, err := os.ReadFile(opsSource(t))
	require.NoError(t, err)
	return string(b)
}

// opsCode is the part of ops after its manual.
func opsCode(t testing.TB) string {
	t.Helper()
	src := readOps(t)
	i := strings.Index(src, "# END OF HELP")
	require.Positive(t, i)
	return src[i:]
}

// stubNames are the programs replaced by stubs in every fixture.
var stubNames = []string{"go", "docker", "air", "curl", "gofmt"}

// stubScript records "name [arg] [arg] ..." per call, plus OPS_TAG for docker and the byte count of a piped
// stdin. STUB_FAIL_MATCH makes a call whose joined arguments contain it fail (exit 7); STUB_PRINT_MATCH makes a
// matching call print STUB_PRINT (an answer ops reads, like a count of tables).
const stubScript = `#!/usr/bin/env bash
name=$(basename "$0")
line=$name
for a in "$@"; do line="$line [$a]"; done
if [ "$name" = docker ] && [ -n "${OPS_TAG+x}" ]; then
	line="$line {OPS_TAG=$OPS_TAG}"
fi
if [ -n "${STUB_STDIN:-}" ] && [ ! -t 0 ]; then
	n=$(wc -c | tr -d ' ')
	[ "$n" = 0 ] || line="$line <stdin $n bytes>"
fi
printf '%s\n' "$line" >>"$STUB_LOG"
if [ -n "${STUB_PRINT_MATCH:-}" ]; then
	case " $* " in *"$STUB_PRINT_MATCH"*) printf '%s\n' "${STUB_PRINT-}" ;; esac
fi
if [ -n "${STUB_FAIL_MATCH:-}" ]; then
	case " $* " in *"$STUB_FAIL_MATCH"*) exit 7 ;; esac
fi
exit 0
`

type fixture struct {
	t       testing.TB
	root    string // holds repo/, stubs/, home/ and the log
	dir     string // the folder with ops (code folder or server folder)
	stubs   string
	log     string
	secrets []string // fake env values that must never be printed
	dbName  string   // POSTGRES_DB (the only value ops shows: the word to type before a database is changed)
	port    string   // PORT (a free port: ./ops dev must not see it taken)
	extra   []string // extra environment for every run
}

func randomHex(t testing.TB) string {
	t.Helper()
	b := make([]byte, 8)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return hex.EncodeToString(b)
}

func writeFile(t testing.TB, path, content string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), mode))
}

func newFixtureRoot(t testing.TB) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{t: t, root: root, stubs: filepath.Join(root, "stubs"), log: filepath.Join(root, "stub.log")}
	for _, n := range stubNames {
		writeFile(t, filepath.Join(f.stubs, n), stubScript, 0o755)
	}
	writeFile(t, f.log, "", 0o644)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "home"), 0o755))
	return f
}

// git runs a real git command in dir.
func (f *fixture) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = f.baseEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(f.t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// writeEnvFiles writes env/.env, env/.env.local and env/backup.env with unique fake values. dbHost and dbPort go
// into .env.local (the app's host override); every other value is random and recorded as a secret.
func (f *fixture) writeEnvFiles(dir, dbHost, dbPort string) {
	f.t.Helper()
	sec := func(name string) string {
		v := "opssecret-" + name + "-" + randomHex(f.t)
		f.secrets = append(f.secrets, v)
		return v
	}
	f.dbName = sec("dbname")
	f.port = freePortString(f.t)
	env := strings.Join([]string{
		"APP_ENV=production",
		"POSTGRES_DB=" + f.dbName,
		"POSTGRES_USER=" + sec("dbuser"),
		"POSTGRES_PASSWORD=" + sec("dbpass"),
		"DB_HOST=" + sec("dockerhost"),
		"DB_PORT=5432",
		"REDIS_PASSWORD=" + sec("redis"),
		"JWT_SECRET=" + sec("jwt"),
		"ALERT_TELEGRAM_BOT_TOKEN=" + sec("alerttoken"),
		"PORT=" + f.port,
		"OPS_IMAGE=" + fixtureImage,
		"OPS_DOMAIN=api.example.com", // the proxy's domain (ops checks its form before any compose call)
		"",
	}, "\n")
	writeFile(f.t, filepath.Join(dir, "env", ".env"), env, 0o600)
	local := "DB_HOST=" + dbHost + "\nDB_PORT=" + dbPort + "\nREDIS_HOST=localhost\nREDIS_PORT=" + fixtureRedisPort +
		"\nREDIS_PASSWORD=" + sec("redislocal") + "\n"
	writeFile(f.t, filepath.Join(dir, "env", ".env.local"), local, 0o600)
	// The off-server copy's own file (only the backup-copy service reads it).
	backup := strings.Join([]string{
		"RCLONE_CONFIG_OFFSITE_TYPE=crypt",
		"RCLONE_CONFIG_OFFSITE_REMOTE=drive:" + sec("remotepath"),
		"RCLONE_CONFIG_OFFSITE_PASSWORD=" + sec("cryptpass"),
		"RCLONE_CONFIG_DRIVE_TOKEN='{\"refresh_token\":\"" + sec("token") + "\"}'",
		"",
	}, "\n")
	writeFile(f.t, filepath.Join(dir, "env", "backup.env"), backup, 0o600)
}

// newCodeFolder is a git repository like the project folder: ops, go.mod, env files, the compose files and stub
// test scripts, all committed (image-push refuses a dirty tree).
func newCodeFolder(t testing.TB) *fixture {
	t.Helper()
	f := newFixtureRoot(t)
	f.dir = filepath.Join(f.root, "repo")
	f.fillCommon(f.dir)
	writeFile(t, filepath.Join(f.dir, "go.mod"), "module example.com/demo\n", 0o644)
	writeFile(t, filepath.Join(f.dir, "x.go"), "package x\n", 0o644)
	for _, s := range []string{"test.sh", "swagger.sh"} {
		writeFile(t, filepath.Join(f.dir, "scripts", s), stubScript, 0o755)
	}
	writeFile(t, filepath.Join(f.dir, ".gitignore"), "env/*\ntmp\n", 0o644)
	f.writeEnvFiles(f.dir, "localhost", fixtureDevPort)
	f.git(f.dir, "init", "-q", "-b", "main")
	f.git(f.dir, "add", "-A")
	f.git(f.dir, "commit", "-q", "-m", "fixture")
	return f
}

// newServerFolder is the server folder: a clone (so git pull works) without go.mod, with env/, secrets/ and the
// database certificate.
func newServerFolder(t testing.TB) *fixture {
	t.Helper()
	f := newFixtureRoot(t)
	origin := filepath.Join(f.root, "origin")
	f.fillCommon(origin)
	writeFile(t, filepath.Join(origin, ".gitignore"), "env/*\nsecrets\ndocker/.env\ndocker/.volumes\n", 0o644)
	f.git(f.root, "init", "-q", "-b", "main", origin)
	f.git(origin, "add", "-A")
	f.git(origin, "commit", "-q", "-m", "fixture")
	f.dir = filepath.Join(f.root, "server")
	f.git(f.root, "clone", "-q", origin, f.dir)
	f.writeEnvFiles(f.dir, "localhost", fixtureDevPort)
	// On the server the API listens on 8080 (the proxy's target; ops refuses another PORT there).
	envPath := filepath.Join(f.dir, "env", ".env")
	b, err := os.ReadFile(envPath)
	require.NoError(t, err)
	writeFile(t, envPath, strings.Replace(string(b), "PORT="+f.port+"\n", "PORT=8080\n", 1), 0o600)
	f.port = "8080"
	writeFile(t, filepath.Join(f.dir, "docker", ".volumes", "pg_tls", "server.key"), "fake\n", 0o600)
	require.NoError(t, os.MkdirAll(filepath.Join(f.dir, "secrets"), 0o755))
	return f
}

// fillCommon copies ops and writes the docker folder (the content does not matter: docker is a stub; the local
// compose file names the project and its ports).
func (f *fixture) fillCommon(dir string) {
	f.t.Helper()
	b, err := os.ReadFile(opsSource(f.t))
	require.NoError(f.t, err)
	writeFile(f.t, filepath.Join(dir, "ops"), string(b), 0o755)
	writeFile(f.t, filepath.Join(dir, "docker", "docker-compose.yml"), "services: {}\n", 0o644)
	writeFile(f.t, filepath.Join(dir, "docker", "docker-compose.local.yml"), fixtureLocalYML, 0o644)
	// The backup script's folder (the backup service's lock: ops flocks it in server-update and friends).
	writeFile(f.t, filepath.Join(dir, "docker", "backup", "backup.sh"), "#!/bin/sh\n", 0o755)
}

// worktree adds a real git worktree of the code folder and returns a fixture for it (same stubs and log).
func (f *fixture) worktree() *fixture {
	f.t.Helper()
	wt := filepath.Join(f.root, "wt")
	f.git(f.dir, "worktree", "add", "-q", "-b", "wt", wt)
	f.writeEnvFiles(wt, "localhost", fixtureDevPort)
	c := *f
	c.dir = wt
	return &c
}

func (f *fixture) baseEnv() []string {
	return []string{
		"PATH=" + f.stubs + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + filepath.Join(f.root, "home"),
		"LANG=C",
		"STUB_LOG=" + f.log,
		"STUB_STDIN=1",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=ops test", "GIT_AUTHOR_EMAIL=ops@test.invalid",
		"GIT_COMMITTER_NAME=ops test", "GIT_COMMITTER_EMAIL=ops@test.invalid",
	}
}

type result struct {
	out  string // stdout and stderr together
	code int
}

// run runs ./ops without a terminal: stdin is /dev/null (or the given input), stdout and stderr are pipes.
func (f *fixture) run(env []string, stdin string, args ...string) result {
	f.t.Helper()
	cmd := exec.Command(filepath.Join(f.dir, "ops"), args...)
	cmd.Dir = f.dir
	cmd.Env = append(append(f.baseEnv(), f.extra...), env...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		require.ErrorAs(f.t, err, &ee, "ops %v: %s", args, out)
		code = ee.ExitCode()
	}
	return result{out: string(out), code: code}
}

// calls returns the stub calls so far and empties the log.
func (f *fixture) calls() []string {
	f.t.Helper()
	b, err := os.ReadFile(f.log)
	require.NoError(f.t, err)
	require.NoError(f.t, os.WriteFile(f.log, nil, 0o644))
	s := strings.TrimRight(string(b), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// stub formats an expected stub line: stub("go", "run", "./x") == "go [run] [./x]".
func stub(name string, args ...string) string {
	var b strings.Builder
	b.WriteString(name)
	for _, a := range args {
		b.WriteString(" [" + a + "]")
	}
	return b.String()
}
