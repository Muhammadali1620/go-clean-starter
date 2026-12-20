package ops_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	localCompose = "docker/docker-compose.local.yml"
	srvCompose   = "docker/docker-compose.yml"
	psqlShell    = `psql -U "$POSTGRES_USER" -d "$POSTGRES_DB"`
	readOnlyOpt  = "PGOPTIONS=-c default_transaction_read_only=on"
)

// Optional modules add their cases and server parts here (backups_test.go), so the module's tests go with it.
var (
	moduleSafeCases   []func() []cmdCase
	moduleDangerCases []func() []dangerCase
	moduleServerParts []string
)

// serverParts is the list ops offers for server-logs and server-restart.
func serverParts() string {
	return strings.Join(append([]string{"api", "worker", "scheduler", "bot", "postgres-db", "redis-db", "proxy"}, moduleServerParts...), " ")
}

// folderKind says where a command runs.
type folderKind int

const (
	codeFolder folderKind = iota
	serverFolder
)

// cmdCase is one command line and what it must call. want's entries may use {DIR} (the folder of ops), {SHA}
// (the fixture's commit, 12 characters), {DB} (POSTGRES_DB) and {PORT} (PORT).
type cmdCase struct {
	name    string // the command (first argument)
	args    []string
	folder  folderKind
	env     []string
	prepare func(f *fixture)
	want    []string
	// pre: the read-only calls a dangerous command makes BEFORE its confirmation (the remote dump list, the
	// empty-database check); a wrong word leaves exactly these. want includes them too.
	pre   []string
	after func(t *testing.T, f *fixture)
}

func (c cmdCase) label() string { return strings.Join(append([]string{c.name}, c.args...), " ") }

func (c cmdCase) fixture(t *testing.T) *fixture {
	t.Helper()
	var f *fixture
	if c.folder == serverFolder {
		f = newServerFolder(t)
	} else {
		f = newCodeFolder(t)
	}
	if c.prepare != nil {
		c.prepare(f)
	}
	return f
}

func (f *fixture) expand(lines []string) []string {
	f.t.Helper()
	if len(lines) == 0 {
		return nil
	}
	out := make([]string, len(lines))
	r := strings.NewReplacer("{DIR}", f.dir, "{DB}", f.dbName, "{PORT}", f.port, "{SHA}", f.sha())
	for i, l := range lines {
		out[i] = r.Replace(l)
	}
	return out
}

func (f *fixture) sha() string {
	f.t.Helper()
	if _, err := os.Stat(filepath.Join(f.dir, "go.mod")); err != nil {
		return "nosha"
	}
	return f.git(f.dir, "rev-parse", "--short=12", "HEAD")
}

func touch(f *fixture, rel string) {
	f.t.Helper()
	writeFile(f.t, filepath.Join(f.dir, rel), "x", 0o644)
}

// dc is a server compose call before docker/.env (OPS_TAG) exists.
func dc(args ...string) string {
	return stub("docker", append([]string{"compose", "--env-file", "env/.env", "-f", srvCompose}, args...)...)
}

// dcTagged is a server compose call once docker/.env (OPS_TAG) exists: compose reads it after env/.env.
func dcTagged(args ...string) string {
	return stub("docker", append([]string{"compose", "--env-file", "env/.env", "--env-file", "docker/.env", "-f", srvCompose}, args...)...)
}

func lc(args ...string) string {
	return stub("docker", append([]string{"compose", "-f", localCompose}, args...)...)
}

// server-update applies a pulled Caddyfile with a graceful reload inside the running proxy (never a restart): it
// first waits for the proxy's admin endpoint, then reloads.
var (
	proxyAdminProbe = dcTagged("exec", "-T", "proxy", "wget", "-q", "-T", "2", "-O", "/dev/null", "http://127.0.0.1:2019/config/")
	proxyReload     = dcTagged("exec", "-T", "proxy", "timeout", "60", "caddy", "reload", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile")
)

// proxyValidate is the check of the pulled Caddyfile before anything restarts.
func proxyValidate(call func(...string) string) string {
	return call("run", "--rm", "--no-deps", "-T", "proxy", "timeout", "60", "caddy", "validate", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile")
}

// safeCases run without a terminal: no value is missing and nothing needs a confirmation.
func safeCases() []cmdCase {
	out := []cmdCase{
		{name: "status", want: []string{stub("docker", "ps"), stub("curl", "-s", "--max-time", "3", "localhost:{PORT}/health")}},
		{name: "db-up", want: []string{lc("up", "-d")}},
		{name: "testdb-up", want: []string{lc("up", "-d", "postgres-test")}},
		{name: "logs", args: []string{fixtureProject + "_redis_local"}, want: []string{stub("docker", "logs", "-f", "--tail", "200", fixtureProject+"_redis_local")}},
		{name: "dev", want: []string{stub("air", "--", "-mode=http")}},
		{name: "dev", args: []string{"http"}, want: []string{stub("air", "--", "-mode=http")}},
		{name: "dev", args: []string{"bot,http"}, want: []string{stub("air", "--", "-mode=bot,http")}},
		{name: "dev", args: []string{"hybrid"}, want: []string{stub("air", "--", "-mode=hybrid")}},
		{name: "run", args: []string{"http"}, want: []string{stub("go", "run", "./cmd/app", "-mode", "http")}},
		{name: "run", args: []string{"http,bot"}, want: []string{stub("go", "run", "./cmd/app", "-mode", "http,bot")}},
		{name: "run", args: []string{"hybrid"}, want: []string{stub("go", "run", "./cmd/app", "-mode", "hybrid")}},
		{name: "run", args: []string{"bot"}, want: []string{stub("go", "run", "./cmd/app", "-mode", "bot")}},
		{name: "db-shell", want: []string{stub("docker", "exec", "-i", "-e", readOnlyOpt, fixtureProject+"_db_local", "sh", "-c", psqlShell)}},
		{name: "migrate-status", want: []string{stub("go", "run", "./cmd/migrator", "status")}},
		{name: "digen", want: []string{stub("go", "run", "./cmd/tools/digen")}},
		{name: "swagger", want: []string{stub("swagger.sh")}},
		{name: "check", want: []string{stub("go", "build", "./..."), stub("go", "vet", "./..."), stub("gofmt", "-l", "x.go")}},
		{name: "test", want: []string{stub("test.sh")}},
		{name: "test-quick", want: []string{stub("test.sh", "quick")}},
		{name: "test-quick", args: []string{"main"}, want: []string{stub("test.sh", "quick", "main")}},
		{name: "test-only", args: []string{"./tests/api"}, want: []string{stub("test.sh", "--", "./tests/api", "-timeout", "10m")}},
		{name: "test-only", args: []string{"./tests/api", "^TestX$"}, want: []string{stub("test.sh", "--", "./tests/api", "-run", "^TestX$", "-timeout", "10m")}},
		{name: "test-guards", want: []string{stub("test.sh", "--", "./tests", "-run", "Guard", "-timeout", "5m")}},
		{name: "test-image", want: []string{stub("test.sh", "--", "-tags", "dockerimage", "./tests/deploy", "-run", "^TestDockerImage", "-timeout", "20m")}},
		{name: "image-build", args: []string{"1.2.3"}, want: []string{stub("docker", "build", "-f", "docker/Dockerfile",
			"-t", fixtureImage+":1.2.3", "-t", fixtureImage+":{SHA}", "-t", fixtureImage+":latest", ".")}},
		{name: "server-setup"},
		{name: "server-status", folder: serverFolder, want: []string{dc("ps")}},
		{name: "server-logs", args: []string{"api"}, folder: serverFolder, want: []string{dc("logs", "-f", "--tail", "200", "api")}},
		{name: "server-migrate-status", folder: serverFolder, want: []string{dc("run", "--rm", "migrator", "status")}},
		{name: "server-db-cert", folder: serverFolder, prepare: func(f *fixture) {
			require.NoError(f.t, os.RemoveAll(filepath.Join(f.dir, "docker", ".volumes")))
		}, want: []string{stub("docker", "run", "--rm", "-v", "{DIR}/docker/.volumes/pg_tls:/tls", "alpine:3", "sh", "-c",
			"set -e; apk add --no-cache openssl >/dev/null; openssl req -new -x509 -nodes -days 3650 -subj /CN=postgres-db -keyout /tls/server.key -out /tls/server.crt 2>/dev/null; chown 70:70 /tls/server.key /tls/server.crt; chmod 600 /tls/server.key; chmod 644 /tls/server.crt")}},
	}
	for _, m := range moduleSafeCases {
		out = append(out, m()...)
	}
	return out
}

// dangerCase is a command that shows a box and needs a typed word.
type dangerCase struct {
	cmdCase
	red  bool
	word string // "{DB}" = POSTGRES_DB
}

func dangerCases() []dangerCase {
	out := []dangerCase{
		{cmdCase{name: "testdb-reset", want: []string{lc("up", "-d", "--force-recreate", "postgres-test")}}, false, "yes"},
		{cmdCase{name: "db-down", want: []string{lc("down")}}, false, "yes"},
		{cmdCase{name: "run", args: []string{"task-worker"}, want: []string{stub("go", "run", "./cmd/app", "-mode", "task-worker")}}, false, "yes"},
		{cmdCase{name: "run", args: []string{"http,task-worker,scheduler"}, want: []string{stub("go", "run", "./cmd/app", "-mode", "http,task-worker,scheduler")}}, false, "yes"},
		{cmdCase{name: "dev", args: []string{"task-worker"}, want: []string{stub("air", "--", "-mode=task-worker")}}, false, "yes"},
		{cmdCase{name: "dev", args: []string{"all"}, want: []string{stub("air", "--", "-mode=all")}}, false, "yes"},
		{cmdCase{name: "run", args: []string{"scheduler"}, want: []string{stub("go", "run", "./cmd/app", "-mode", "scheduler")}}, false, "yes"},
		{cmdCase{name: "db-shell-write", want: []string{stub("docker", "exec", "-it", fixtureProject+"_db_local", "sh", "-c", psqlShell)}}, true, "{DB}"},
		{cmdCase{name: "migrate", want: []string{stub("go", "run", "./cmd/migrator", "up")}}, true, "yes"},
		{cmdCase{name: "migrate-down", want: []string{stub("go", "run", "./cmd/migrator", "down")}}, true, "{DB}"},
		// Only after the freeze (migrations/migrations.sum); before it, it refuses (TestOps_CreateMigration_*).
		{cmdCase{name: "create-migration", args: []string{"add_notes"}, prepare: freeze,
			want: []string{stub("go", "run", "./cmd/migrator", "create", "add_notes")}}, false, "yes"},
		{cmdCase{name: "image-push", args: []string{"1.2.3"}, want: []string{
			stub("docker", "build", "-f", "docker/Dockerfile", "-t", fixtureImage+":1.2.3", "-t", fixtureImage+":{SHA}", "-t", fixtureImage+":latest", "."),
			stub("docker", "push", fixtureImage+":1.2.3"), stub("docker", "push", fixtureImage+":{SHA}"), stub("docker", "push", fixtureImage+":latest"),
		}}, false, "yes"},
		{cmdCase{name: "server-update", args: []string{"1.2.3"}, folder: serverFolder, want: []string{
			proxyValidate(dc), dc("pull") + " {OPS_TAG=1.2.3}", dc("run", "--rm", "migrator", "up") + " {OPS_TAG=1.2.3}", dcTagged("up", "-d"),
			proxyAdminProbe, proxyReload, dcTagged("ps"),
		}, after: func(t *testing.T, f *fixture) {
			b, err := os.ReadFile(filepath.Join(f.dir, "docker", ".env"))
			require.NoError(t, err)
			assert.Equal(t, "OPS_TAG=1.2.3\n", string(b))
		}}, true, "yes"},
		{cmdCase{name: "server-migrate", folder: serverFolder, want: []string{dc("run", "--rm", "migrator", "up")}}, true, "yes"},
		// The phase is read from the image before the box (the server folder has no migrations/).
		{cmdCase{name: "server-migrate-down", folder: serverFolder, env: []string{"ALLOW_SCHEMA_DOWN=true", "STUB_PRINT_MATCH=" + phaseMatch, "STUB_PRINT=open"},
			pre:  []string{dc(serverPhaseArgs...)},
			want: []string{dc(serverPhaseArgs...), dc("run", "--rm", "-e", "ALLOW_SCHEMA_DOWN", "migrator", "down")}}, true, "{DB}"},
		{cmdCase{name: "server-restart", args: []string{"api"}, folder: serverFolder, want: []string{dc("restart", "api")}}, true, "server"},
		{cmdCase{name: "server-restart", args: []string{"all"}, folder: serverFolder, want: []string{dc("restart")}}, true, "server"},
		{cmdCase{name: "server-down", folder: serverFolder, want: []string{dc("down")}}, true, "server"},
		{cmdCase{name: "server-db-shell", folder: serverFolder, want: []string{dc("exec", "-e", readOnlyOpt, "postgres-db", "sh", "-c", psqlShell)}}, false, "yes"},
		{cmdCase{name: "server-db-shell-write", folder: serverFolder, want: []string{dc("exec", "postgres-db", "sh", "-c", psqlShell)}}, true, "{DB}"},
		{cmdCase{name: "server-prune", folder: serverFolder, want: []string{stub("docker", "image", "prune", "-f")}}, false, "yes"},
	}
	for _, m := range moduleDangerCases {
		out = append(out, m()...)
	}
	return out
}

func assertCalls(t *testing.T, f *fixture, c cmdCase, got []string) {
	t.Helper()
	assert.Equal(t, f.expand(c.want), got, "the real commands of ./ops %s", c.label())
}

// TestOps_CommandsCallTheRealTools: every command that needs no confirmation runs exactly the project's real
// command line (the stubs record it), and prints it first.
func TestOps_CommandsCallTheRealTools(t *testing.T) {
	t.Parallel()
	for _, c := range safeCases() {
		t.Run(c.label(), func(t *testing.T) {
			t.Parallel()
			f := c.fixture(t)
			r := f.run(c.env, "", append([]string{c.name}, c.args...)...)
			require.Equal(t, 0, r.code, r.out)
			got := f.calls()
			assertCalls(t, f, c, got)
			if len(got) > 0 {
				assert.Contains(t, r.out, "-> ", "the real command is printed before it runs")
			}
			if c.after != nil {
				c.after(t, f)
			}
		})
	}
}

// TestOps_DangerousNeverWithoutTerminal: every command with a box refuses without a terminal (exit 3), even with
// every value on the line, and calls nothing.
func TestOps_DangerousNeverWithoutTerminal(t *testing.T) {
	t.Parallel()
	for _, d := range dangerCases() {
		t.Run(d.label(), func(t *testing.T) {
			t.Parallel()
			f := d.fixture(t)
			r := f.run(d.env, "", append([]string{d.name}, d.args...)...)
			assert.Equal(t, 3, r.code, r.out)
			assert.Contains(t, r.out, "needs a person at a terminal")
			assert.Empty(t, f.calls())
			// Piped input is not a terminal either: the word in a pipe never confirms.
			word := strings.NewReplacer("{DB}", f.dbName).Replace(d.word)
			r = f.run(d.env, word+"\n", append([]string{d.name}, d.args...)...)
			assert.Equal(t, 3, r.code, r.out)
			assert.Empty(t, f.calls())
		})
	}
}

// opsFunctions maps each shell function of ops to its body.
func opsFunctions(t *testing.T) map[string]string {
	t.Helper()
	src := readOps(t)
	re := regexp.MustCompile(`(?m)^([a-z_]+)\(\) \{`)
	idx := re.FindAllStringSubmatchIndex(src, -1)
	out := map[string]string{}
	for i, m := range idx {
		end := len(src)
		if i+1 < len(idx) {
			end = idx[i+1][0]
		}
		out[src[m[2]:m[3]]] = src[m[1]:end]
	}
	return out
}

// opsDispatch maps each command of the dispatch to its function.
func opsDispatch(t *testing.T) map[string]string {
	t.Helper()
	src := readOps(t)
	i := strings.Index(src, "# --- Dispatch")
	require.Positive(t, i)
	re := regexp.MustCompile(`(?m)^([a-z][a-z0-9-]*)\) (cmd_[a-z_]+) "\$@" ;;$`)
	out := map[string]string{}
	for _, m := range re.FindAllStringSubmatch(src[i:], -1) {
		out[m[1]] = m[2]
	}
	require.NotEmpty(t, out)
	return out
}

// TestOps_EveryConfirmationIsCovered: the commands whose function asks for a confirmation are exactly the ones
// of dangerCases (a new dangerous command cannot go untested), and every one is marked in the help.
func TestOps_EveryConfirmationIsCovered(t *testing.T) {
	t.Parallel()
	fns := opsFunctions(t)
	confirming := map[string]bool{}
	for cmd, fn := range opsDispatch(t) {
		// dev and run confirm through prepare_modes (one box for every careful mode of the choice).
		if regexp.MustCompile(`(?m)^\s*(confirm (red|yellow) |prepare_modes )`).MatchString(fns[fn]) {
			confirming[cmd] = true
		}
	}
	tested := map[string]bool{}
	for _, d := range dangerCases() {
		tested[d.name] = true
	}
	assert.Equal(t, confirming, tested)
	marks := helpMarks(t)
	for cmd := range confirming {
		assert.NotEmpty(t, marks[cmd], "%s asks for a confirmation but has no danger mark in the help", cmd)
	}
	for cmd, m := range marks {
		if m != "" {
			assert.True(t, confirming[cmd], "%s has the mark %q but never asks", cmd, m)
		}
	}
	for _, d := range dangerCases() {
		want := "!"
		if d.red {
			want = "!!"
		}
		if d.name == "run" || d.name == "dev" { // only some of their values ask; the help marks the command
			continue
		}
		assert.Equal(t, want, marks[d.name], "the help mark of %s", d.name)
	}
}

// TestOps_MissingValueWithoutTerminal: a missing value is an error that names it; nothing is asked or run.
func TestOps_MissingValueWithoutTerminal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args   []string
		folder folderKind
		value  string
	}{
		{[]string{"test-only"}, codeFolder, "<package>"},
		{[]string{"registry-login"}, codeFolder, "<user>"},
		{[]string{"image-build"}, codeFolder, "<version>"},
		{[]string{"image-push"}, codeFolder, "<version>"},
		{[]string{"server-update"}, serverFolder, "<version>"},
		{[]string{"logs"}, codeFolder, "<container>"},
		{[]string{"run"}, codeFolder, "<modes>"},
		{[]string{"server-logs"}, serverFolder, "<part>"},
		{[]string{"server-restart"}, serverFolder, "<part>"},
	}
	for _, c := range cases {
		t.Run(strings.Join(c.args, " "), func(t *testing.T) {
			t.Parallel()
			f := cmdCase{folder: c.folder}.fixture(t)
			r := f.run(nil, "", c.args...)
			assert.Equal(t, 2, r.code, r.out)
			assert.Contains(t, r.out, "missing value: "+c.value)
			assert.Empty(t, f.calls())
		})
	}
}

// TestOps_ValueOutsideTheList: a value that must come from a list is refused with the list.
func TestOps_ValueOutsideTheList(t *testing.T) {
	t.Parallel()
	containers := fixtureProject + "_db_local " + fixtureProject + "_db_test " + fixtureProject + "_redis_local"
	cases := []struct {
		args   []string
		folder folderKind
		list   string
	}{
		{[]string{"logs", fixtureProject + "_api"}, codeFolder, containers},
		{[]string{"run", "worker"}, codeFolder, "http task-worker scheduler bot hybrid"},
		{[]string{"run", "HTTP"}, codeFolder, "http task-worker scheduler bot hybrid"},
		{[]string{"dev", "nope"}, codeFolder, "http task-worker scheduler bot hybrid"},
		{[]string{"server-logs", "migrator"}, serverFolder, serverParts()},
		{[]string{"server-restart", "1"}, serverFolder, "all " + serverParts()},
	}
	for _, c := range cases {
		t.Run(strings.Join(c.args, " "), func(t *testing.T) {
			t.Parallel()
			f := cmdCase{folder: c.folder}.fixture(t)
			r := f.run(nil, "", c.args...)
			assert.Equal(t, 2, r.code, r.out)
			assert.Contains(t, r.out, "must be one of: "+c.list)
			assert.Empty(t, f.calls())
		})
	}
}

// TestOps_BadValues: free values with a shape are checked before anything runs.
func TestOps_BadValues(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args   []string
		folder folderKind
		msg    string
	}{
		{[]string{"image-build", "1.2"}, codeFolder, "<version> must look like 1.3.0"},
		{[]string{"image-build", "1.2.3.4"}, codeFolder, "<version> must look like 1.3.0"},
		{[]string{"image-build", "v1.2.3"}, codeFolder, "<version> must look like 1.3.0"},
		{[]string{"image-build", "1..3"}, codeFolder, "<version> must look like 1.3.0"},
		{[]string{"image-push", "1.2.3-rc1"}, codeFolder, "<version> must look like 1.3.0"},
		{[]string{"server-update", "1.2"}, serverFolder, "<version> must look like 1.3.0"},
		{[]string{"test-only", "tests/api"}, codeFolder, "<package> starts with ./"},
		{[]string{"db-up", "extra"}, codeFolder, "this command takes no value"},
		{[]string{"server-down", "now"}, serverFolder, "this command takes no value"},
		{[]string{"logs", fixtureProject + "_redis_local", "more"}, codeFolder, "too many values"},
		{[]string{"nope"}, codeFolder, "unknown command: nope"},
	}
	for _, c := range cases {
		t.Run(strings.Join(c.args, " "), func(t *testing.T) {
			t.Parallel()
			f := cmdCase{folder: c.folder}.fixture(t)
			r := f.run(nil, "", c.args...)
			assert.Equal(t, 2, r.code, r.out)
			assert.Contains(t, r.out, c.msg)
			assert.Empty(t, f.calls())
		})
	}
}

// TestOps_Refusals: preconditions refuse with a plain reason and call nothing.
func TestOps_Refusals(t *testing.T) {
	t.Parallel()
	setEnv := func(key, value string) func(f *fixture) {
		return func(f *fixture) {
			p := filepath.Join(f.dir, "env", ".env")
			b, err := os.ReadFile(p)
			require.NoError(f.t, err)
			var kept []string
			for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
				if !strings.HasPrefix(l, key+"=") {
					kept = append(kept, l)
				}
			}
			if value != "-" {
				kept = append(kept, key+"="+value)
			}
			writeFile(f.t, p, strings.Join(kept, "\n")+"\n", 0o600)
		}
	}
	cases := []struct {
		name    string
		args    []string
		folder  folderKind
		env     []string
		prepare func(f *fixture)
		msg     string
	}{
		{name: "image push with changes", args: []string{"image-push", "1.2.3"}, prepare: func(f *fixture) { touch(f, "new.txt") }, msg: "commit first"},
		{name: "image build without OPS_IMAGE", args: []string{"image-build", "1.2.3"}, prepare: setEnv("OPS_IMAGE", "-"), msg: "OPS_IMAGE is not set"},
		{name: "image build with a tag in OPS_IMAGE", args: []string{"image-build", "1.2.3"}, prepare: setEnv("OPS_IMAGE", "example.com/a/b:1"), msg: "OPS_IMAGE must not carry a tag"},
		{name: "image build with an odd OPS_IMAGE", args: []string{"image-build", "1.2.3"}, prepare: setEnv("OPS_IMAGE", "Example.com/A"), msg: "OPS_IMAGE must be a plain image path"},
		{name: "dev while the port is taken", args: []string{"dev"}, prepare: func(f *fixture) { f.extra = append(f.extra, "PORT="+listen(f.t)) }, msg: "ops never stops it"},
		{name: "server update without env", args: []string{"server-update", "1.2.3"}, folder: serverFolder,
			prepare: func(f *fixture) { require.NoError(f.t, os.Remove(filepath.Join(f.dir, "env", ".env"))) }, msg: "env/.env is missing"},
		{name: "server update without the secrets folder", args: []string{"server-update", "1.2.3"}, folder: serverFolder,
			prepare: func(f *fixture) { require.NoError(f.t, os.Remove(filepath.Join(f.dir, "secrets"))) }, msg: "the secrets folder is missing"},
		{name: "server update without the database certificate", args: []string{"server-update", "1.2.3"}, folder: serverFolder,
			prepare: func(f *fixture) {
				require.NoError(f.t, os.Remove(filepath.Join(f.dir, "docker", ".volumes", "pg_tls", "server.key")))
			}, msg: "run ./ops server-db-cert first"},
		{name: "server update in a development env", args: []string{"server-update", "1.2.3"}, folder: serverFolder,
			prepare: setEnv("APP_ENV", "development"), msg: "APP_ENV in env/.env is a development value"},
		{name: "server status in a testing env", args: []string{"server-status"}, folder: serverFolder,
			prepare: setEnv("APP_ENV", "'testing'"), msg: "APP_ENV in env/.env is a development value"},
		{name: "server status with another API port", args: []string{"server-status"}, folder: serverFolder,
			prepare: setEnv("PORT", "9000"), msg: "PORT in env/.env must be 8080"},
		{name: "server migrate down without ALLOW_SCHEMA_DOWN", args: []string{"server-migrate-down"}, folder: serverFolder,
			msg: "Run: ALLOW_SCHEMA_DOWN=true ./ops server-migrate-down"},
		{name: "server migrate down with ALLOW_SCHEMA_DOWN=false", args: []string{"server-migrate-down"}, folder: serverFolder,
			env: []string{"ALLOW_SCHEMA_DOWN=false"}, msg: "Run: ALLOW_SCHEMA_DOWN=true ./ops server-migrate-down"},
		{name: "db cert over an existing one", args: []string{"server-db-cert"}, folder: serverFolder,
			prepare: func(f *fixture) { touch(f, "docker/.volumes/pg_tls/server.key") }, msg: "ops never overwrites it"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := cmdCase{folder: c.folder, prepare: c.prepare}.fixture(t)
			r := f.run(c.env, "", c.args...)
			assert.Equal(t, 1, r.code, r.out)
			assert.Contains(t, r.out, c.msg)
			assert.Empty(t, f.calls())
		})
	}
	// Production and an unset APP_ENV (production-like, as in the app) pass.
	for _, v := range []string{"production", "-", "staging"} {
		f := newServerFolder(t)
		setEnv("APP_ENV", v)(f)
		r := f.run(nil, "", "server-status")
		assert.Equal(t, 0, r.code, "APP_ENV %s: %s", v, r.out)
		f.calls()
	}
}
