package ops_test

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// listen keeps a port taken for the whole test and returns it.
func listen(t testing.TB) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, l.Close()) })
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
}

// isModuleMarker reports whether a line opens or closes an optional module's block.
func isModuleMarker(l string) bool {
	return strings.HasPrefix(l, "# >>> module:") || strings.HasPrefix(l, "# <<< module:")
}

// helpBlock is what ./ops help must print: lines 2 up to "# END OF HELP", without the leading "# " and without the
// module markers.
func helpBlock(t *testing.T) string {
	t.Helper()
	lines := strings.Split(readOps(t), "\n")
	var b strings.Builder
	for _, l := range lines[1:] {
		if l == "# END OF HELP" {
			return b.String()
		}
		switch {
		case isModuleMarker(l):
		case l == "#":
			b.WriteString("\n")
		case strings.HasPrefix(l, "# "):
			b.WriteString(strings.TrimPrefix(l, "# ") + "\n")
		default:
			t.Fatalf("a help line that is not a comment: %q", l)
		}
	}
	t.Fatal("no END OF HELP line")
	return ""
}

var helpRow = regexp.MustCompile(`^#   ([a-z][a-z0-9-]*)\s`)

// helpMarks maps every command of the help's table to its danger mark ("", "!" or "!!").
func helpMarks(t *testing.T) map[string]string {
	t.Helper()
	src := readOps(t)
	start := strings.Index(src, "#   COMMAND ")
	end := strings.Index(src, "# ops NEVER DOES THESE")
	require.True(t, start > 0 && end > start)
	out := map[string]string{}
	for _, l := range strings.Split(src[start:end], "\n") {
		m := helpRow.FindStringSubmatch(l)
		if m == nil || m[1] == "COMMAND" {
			continue
		}
		_, dup := out[m[1]]
		require.False(t, dup, "the help lists %s twice", m[1])
		// Columns: "#   " (4), the name (23), the value (18), the mark (4), the text.
		mark := ""
		if len(l) > 45 {
			mark = strings.TrimSpace(l[45:min(49, len(l))])
		}
		require.Contains(t, []string{"", "!", "!!"}, mark, "the mark column of %s", m[1])
		out[m[1]] = mark
	}
	return out
}

// TestOps_HelpIsTheHeader: ./ops, ./ops help, -h and --help print exactly the top of the file.
func TestOps_HelpIsTheHeader(t *testing.T) {
	t.Parallel()
	want := helpBlock(t)
	assert.Contains(t, want, "./ops help")
	assert.NotContains(t, want, "module:", "the module markers are not printed")
	f := newCodeFolder(t)
	for _, args := range [][]string{nil, {"help"}, {"-h"}, {"--help"}} {
		r := f.run(nil, "", args...)
		require.Equal(t, 0, r.code, r.out)
		assert.Equal(t, want, r.out, "./ops %v", args)
	}
	// It works from any folder, and in the server folder.
	cmd := exec.Command(filepath.Join(f.dir, "ops"), "help")
	cmd.Dir = f.root
	cmd.Env = f.baseEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err)
	assert.Equal(t, want, string(out))
	s := newServerFolder(t)
	r := s.run(nil, "")
	assert.Equal(t, want, r.out)
	assert.Empty(t, f.calls())
}

// TestOps_HelpAndDispatchListTheSameCommands: no command without a line in the help, no help line without a
// command. A server- command is under a server heading and nowhere else.
func TestOps_HelpAndDispatchListTheSameCommands(t *testing.T) {
	t.Parallel()
	var inHelp, inDispatch []string
	for c := range helpMarks(t) {
		inHelp = append(inHelp, c)
	}
	for c := range opsDispatch(t) {
		inDispatch = append(inDispatch, c)
	}
	sort.Strings(inHelp)
	sort.Strings(inDispatch)
	assert.Equal(t, inDispatch, inHelp)
	src := readOps(t)
	server := src[strings.Index(src, "# SERVER (run these on the server)"):strings.Index(src, "# ops NEVER DOES THESE")]
	for _, c := range inHelp {
		assert.Equal(t, strings.HasPrefix(c, "server-"), strings.Contains(server, "#   "+c+" "), "%s and the server headings", c)
	}
	// The help is short enough for any terminal.
	for _, l := range strings.Split(helpBlock(t), "\n") {
		assert.LessOrEqual(t, len(l), 78, "help line too long: %q", l)
	}
}

// TestOps_ModuleBlocksArePaired: every module block opens and closes once, in order, and the file still parses
// and dispatches without it (MODULARITY.md: removing the module deletes its blocks).
func TestOps_ModuleBlocksArePaired(t *testing.T) {
	t.Parallel()
	open := ""
	blocks := 0
	for i, l := range strings.Split(readOps(t), "\n") {
		trimmed := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(trimmed, "# >>> module: "):
			require.Empty(t, open, "line %d: a block inside block %s", i+1, open)
			open = strings.TrimPrefix(trimmed, "# >>> module: ")
			blocks++
		case strings.HasPrefix(trimmed, "# <<< module: "):
			require.Equal(t, open, strings.TrimPrefix(trimmed, "# <<< module: "), "line %d", i+1)
			open = ""
		}
	}
	require.Empty(t, open, "an unclosed block")
	require.Positive(t, blocks)
}

// TestOps_NeverOffered: the commands that lose data are not in ops at all.
func TestOps_NeverOffered(t *testing.T) {
	t.Parallel()
	code := opsCode(t)
	for _, bad := range []string{"down -v", "--volumes", "rm -rf", "rm -f", "DROP ", "TRUNCATE", "pkill", "killall", "kill "} {
		assert.NotContains(t, code, bad)
	}
}

// TestOps_Bash32: the file parses, and no bash-4 construct is used (macOS has bash 3.2). The real bash 3.2 run is in
// tests/deploy (tag dockerimage).
func TestOps_Bash32(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("bash", "-n", opsSource(t)).CombinedOutput()
	require.NoError(t, err, "%s", out)
	code := opsCode(t)
	forbidden := map[string]string{
		`\b(declare|local|typeset)\s+-[a-zA-Z]*[An]`:          "associative arrays / namerefs (bash 4)",
		`\$\{[A-Za-z_][A-Za-z0-9_]*(\[[^]]*\])?(,,?|\^\^?)\}`: "case conversion ${x,,} / ${x^^} (bash 4)",
		`\b(mapfile|readarray|coproc)\b`:                      "mapfile / readarray / coproc (bash 4)",
		`\|&`:                                                 "|& (bash 4)",
		`&>>`:                                                 "&>> (bash 4)",
		`;;&|;&\s*$`:                                          "case fall-through ;& / ;;& (bash 4)",
		`\$\{[A-Za-z_][A-Za-z0-9_]*@[QEPAaKkUuL]\}`: "${x@Q} (bash 4.4)",
		`\[\[\s+-v\s`:                               "[[ -v ]] (bash 4.2)",
		`\bwait\s+-n\b`:                             "wait -n (bash 4.3)",
		`\bread\s+[^|;]*-i\b`:                       "read -i (bash 4)",
		`(^|[^"])\$\{[A-Za-z_]+\[@\]\}`:             "unquoted array expansion (set -u breaks empty arrays in bash 3.2)",
		`\bshopt\s+-s\s+(globstar|lastpipe|autocd)`: "bash 4 shell options",
		`\$EPOCHSECONDS|\$EPOCHREALTIME|\$BASHPID`:  "bash 4/5 variables",
	}
	for re, why := range forbidden {
		for i, line := range strings.Split(code, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			assert.False(t, regexp.MustCompile(re).MatchString(line), "%s at code line %d: %s", why, i+1, line)
		}
	}
	assert.NotRegexp(t, `"\$\{[a-z_]+\[@\]\}"`, code, "ops uses no arrays (bash 3.2 + set -u breaks empty ones)")
}

// TestOps_WorktreeRefusesCompose: in a git worktree every docker compose command refuses and calls nothing; the
// commands that do not use compose still work there.
func TestOps_WorktreeRefusesCompose(t *testing.T) {
	t.Parallel()
	f := newCodeFolder(t).worktree()
	for _, args := range [][]string{{"db-up"}, {"testdb-up"}, {"testdb-reset"}, {"db-down"}} {
		r := f.run(nil, "", args...)
		assert.Equal(t, 1, r.code, "%v: %s", args, r.out)
		assert.Contains(t, r.out, "this folder is a git worktree")
		assert.Empty(t, f.calls())
	}
	r := f.run(nil, "", "migrate-status")
	require.Equal(t, 0, r.code, r.out)
	assert.Equal(t, []string{stub("go", "run", "./cmd/migrator", "status")}, f.calls())

	// A server folder that is a worktree is refused too (server commands are compose commands).
	s := newServerFolder(t)
	s.git(s.dir, "worktree", "add", "-q", "-b", "wt", filepath.Join(s.root, "srvwt"))
	sw := *s
	sw.dir = filepath.Join(s.root, "srvwt")
	r = sw.run(nil, "", "server-status")
	assert.Equal(t, 1, r.code, r.out)
	assert.Contains(t, r.out, "this folder is a git worktree")
	assert.Empty(t, sw.calls())
}

// TestOps_ComposeNeedsGit: when git cannot tell (no git repository), compose commands refuse (fail closed).
func TestOps_ComposeNeedsGit(t *testing.T) {
	t.Parallel()
	f := newCodeFolder(t)
	require.NoError(t, os.RemoveAll(filepath.Join(f.dir, ".git")))
	r := f.run([]string{"GIT_CEILING_DIRECTORIES=" + f.root}, "", "db-up")
	assert.Equal(t, 1, r.code, r.out)
	assert.Contains(t, r.out, "cannot tell if this folder is a git worktree")
	assert.Empty(t, f.calls())
}

// TestOps_FolderKinds: server- commands only in the server folder (no go.mod), the code commands only in the code
// folder. Every command of the dispatch is checked.
func TestOps_FolderKinds(t *testing.T) {
	t.Parallel()
	code := newCodeFolder(t)
	server := newServerFolder(t)
	anywhere := map[string]bool{"help": true, "status": true, "server-setup": true, "registry-login": true}
	values := map[string][]string{
		"logs": {fixtureProject + "_redis_local"}, "run": {"http"}, "test-only": {"./tests"}, "create-migration": {"x"},
		"image-build": {"1.2.3"}, "image-push": {"1.2.3"},
		"server-logs": {"api"}, "server-update": {"1.2.3"}, "server-restart": {"api"}, "server-restore": {"local"},
	}
	for cmd := range opsDispatch(t) {
		if anywhere[cmd] {
			continue
		}
		args := append([]string{cmd}, values[cmd]...)
		if strings.HasPrefix(cmd, "server-") {
			r := code.run([]string{"ALLOW_SCHEMA_DOWN=true"}, "", args...)
			assert.Equal(t, 1, r.code, "%v in the code folder: %s", args, r.out)
			assert.Contains(t, r.out, "server- commands work only on the server", "%v", args)
		} else {
			r := server.run(nil, "", args...)
			assert.Equal(t, 1, r.code, "%v in the server folder: %s", args, r.out)
			assert.Contains(t, r.out, "needs the code", "%v", args)
		}
	}
	assert.Empty(t, code.calls())
	assert.Empty(t, server.calls())
}

// TestOps_SourceRefused: ops is a program, never sourced into the caller's shell (env/.env must not leak DB_HOST
// into it).
func TestOps_SourceRefused(t *testing.T) {
	t.Parallel()
	f := newCodeFolder(t)
	cmd := exec.Command("bash", "-c", `source ./ops help; echo "after=$?"; echo "DB_HOST=${DB_HOST-unset}"`)
	cmd.Dir = f.dir
	cmd.Env = f.baseEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err)
	assert.Contains(t, string(out), "do not source it")
	assert.Contains(t, string(out), "after=2")
	assert.Contains(t, string(out), "DB_HOST=unset")
}

// TestOps_EnvValuesNeverPrinted: every command, run with fake env files, never shows a value from them (stdout,
// stderr, or the arguments of the programs it starts). The code reads only a few keys.
func TestOps_EnvValuesNeverPrinted(t *testing.T) {
	t.Parallel()
	var cases []cmdCase
	cases = append(cases, safeCases()...)
	for _, d := range dangerCases() {
		cases = append(cases, d.cmdCase)
	}
	for _, c := range cases {
		t.Run(c.label(), func(t *testing.T) {
			t.Parallel()
			f := c.fixture(t)
			r := f.run(c.env, "", append([]string{c.name}, c.args...)...)
			calls := strings.Join(f.calls(), "\n")
			for _, s := range f.secrets {
				assert.NotContains(t, r.out, s)
				assert.NotContains(t, calls, s)
			}
		})
	}
	// A refused database host is named by file and variable, never by value.
	f := newCodeFolder(t)
	host := "opssecret-host-" + randomHex(t)
	writeFile(t, filepath.Join(f.dir, "env", ".env.local"), "DB_HOST="+host+"\nDB_PORT="+fixtureDevPort+"\n", 0o600)
	r := f.run(nil, "", "migrate-status")
	assert.Equal(t, 1, r.code)
	assert.NotContains(t, r.out, host)
	assert.Contains(t, r.out, "DB_HOST (from env/.env.local)")

	code := opsCode(t)
	for _, m := range regexp.MustCompile(`\benv_get ([A-Z_]+)\b`).FindAllStringSubmatch(code, -1) {
		if m[1] == "KEY" { // the comment that documents it
			continue
		}
		assert.Contains(t, []string{"DB_HOST", "DB_PORT", "POSTGRES_DB", "PORT", "REDIS_HOST", "REDIS_PORT", "OPS_IMAGE"}, m[1], "env_get may read only these keys")
	}
	for _, m := range regexp.MustCompile(`\bserver_env_value \S+ ([A-Z_]+)\b`).FindAllStringSubmatch(code, -1) {
		if m[1] == "KEY" {
			continue
		}
		assert.Contains(t, []string{"APP_ENV", "PORT", "OPS_DOMAIN", "OPS_ACME_EMAIL", "OPS_IMAGE"}, m[1], "server_env_value may read only these keys")
	}
	assert.NotRegexp(t, `(?m)^\s*(source|\.)\s+\S*env`, code, "env files are never sourced")
	assert.NotContains(t, code, "set -a")
}

// TestOps_LocalDatabaseGuard: a local command that connects to the database runs only against the local dev or test
// server. The values come from where the app reads them: the environment first, then env/.env.local, then env/.env.
func TestOps_LocalDatabaseGuard(t *testing.T) {
	t.Parallel()
	const unreadable = "cannot read line"
	dev, test := fixtureDevPort, fixtureTestPort
	cases := []struct {
		name  string
		local string // env/.env.local
		env   []string
		ok    bool
		msg   string // the refusal (default: the host / port one)
	}{
		{"dev server", "DB_HOST=localhost\nDB_PORT=" + dev + "\n", nil, true, ""},
		{"test server", "DB_HOST=127.0.0.1\nDB_PORT=" + test + "\n", nil, true, ""},
		{"quoted and commented", "export DB_HOST = \"localhost\" # dev\r\nDB_PORT='" + dev + "'\n", nil, true, ""},
		{"dev container", "DB_HOST=" + fixtureProject + "_db_local\nDB_PORT=5432\n", nil, true, ""},
		{"test container", "DB_HOST=" + fixtureProject + "_db_test\n", nil, true, ""},
		{"ipv6 loopback", "DB_HOST=::1\nDB_PORT=" + test + "\n", nil, true, ""},
		{"a server address", "DB_HOST=10.0.0.5\nDB_PORT=5432\n", nil, false, ""},
		{"a server name", "DB_HOST=db.example.com\nDB_PORT=" + dev + "\n", nil, false, ""},
		{"a tunnel to the server", "DB_HOST=localhost\nDB_PORT=5440\n", nil, false, ""},
		{"loopback on the default port", "DB_HOST=localhost\n", nil, false, ""},
		{"the server compose name", "DB_HOST=postgres-db\nDB_PORT=5432\n", nil, false, ""},
		{"another project's container", "DB_HOST=other_db_local\nDB_PORT=5432\n", nil, false, ""},
		{"the last line of a file wins", "DB_HOST=localhost\nDB_PORT=" + dev + "\nDB_HOST=10.0.0.5\n", nil, false, ""},
		{"the environment wins over the file", "DB_HOST=localhost\nDB_PORT=" + dev + "\n", []string{"DB_HOST=10.0.0.5"}, false, ""},
		{"an empty variable in the environment wins", "DB_HOST=10.0.0.5\nDB_PORT=" + dev + "\n", []string{"DB_HOST="}, true, ""},
		{"the environment rescues a bad file", "DB_HOST=10.0.0.5\n", []string{"DB_HOST=localhost", "DB_PORT=" + test}, true, ""},
		{"no .env.local: env/.env is used", "", nil, false, ""}, // its DB_HOST is a random docker name
		{"CONTAINER_MODE skips the files", "DB_HOST=10.0.0.5\n", []string{"CONTAINER_MODE=1", "DB_PORT=" + dev}, true, ""},
		// What godotenv reads differently, ops refuses (fail closed).
		{"tabs around =", "DB_HOST\t=\t10.0.0.5\nDB_PORT=" + dev + "\n", nil, false, ""},
		{"export with a tab", "export\tDB_HOST=10.0.0.5\nDB_PORT=" + dev + "\n", nil, false, ""},
		{"yaml style", "DB_HOST: 10.0.0.5\nDB_PORT=" + dev + "\n", nil, false, unreadable + " 1 of env/.env.local"},
		{"a byte order mark", "\ufeffDB_HOST=localhost\nDB_PORT=" + dev + "\n", nil, false, unreadable + " 1 of env/.env.local"},
		{"a stray word", "DB_HOST=localhost\nDB_PORT=" + dev + "\noops\n", nil, false, unreadable + " 3 of env/.env.local"},
		{"a dash in a key", "DB_HOST=localhost\nDB_PORT=" + dev + "\nMY-VAR=1\n", nil, false, unreadable + " 3 of env/.env.local"},
		{"a name that starts with 127.", "DB_HOST=127.prod.example.com\nDB_PORT=" + dev + "\n", nil, false, ""},
		{"a longer key is another key", "DB_HOSTNAME=10.0.0.5\nDB_HOST=localhost\nDB_PORT=" + dev + "\n", nil, true, ""},
		{"comments and blank lines", "# dev\n\n   \n  # x\nDB_HOST=localhost\nDB_PORT=" + dev + " # dev port\n", nil, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newCodeFolder(t)
			p := filepath.Join(f.dir, "env", ".env.local")
			if c.local == "" {
				require.NoError(t, os.Remove(p))
			} else {
				writeFile(t, p, c.local, 0o600)
			}
			for _, args := range [][]string{{"migrate-status"}, {"migrate"}, {"migrate-down"}, {"run", "http"}, {"dev"}} {
				r := f.run(c.env, "", args...)
				if c.ok {
					assert.NotContains(t, r.out, "refused: DB_HOST", "%v", args)
					f.calls()
					continue
				}
				assert.Equal(t, 1, r.code, "%v: %s", args, r.out)
				if c.msg != "" {
					assert.Contains(t, r.out, c.msg, "%v", args)
				} else {
					assert.Contains(t, r.out, "refused: DB_HOST", "%v", args)
					assert.Contains(t, r.out, "Never point env/.env.local at the server database")
				}
				assert.Empty(t, f.calls(), "%v", args)
			}
		})
	}
}

// TestOps_LocalNamesComeFromTheComposeFile: ops takes the project name and the published ports from the
// repository's own docker-compose.local.yml (renamed by scripts/new-project.sh): the containers it names exist
// there, and the guards accept exactly the ports it publishes.
func TestOps_LocalNamesComeFromTheComposeFile(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(repoFile(t, "docker", "docker-compose.local.yml"))
	require.NoError(t, err)
	var c struct {
		Name     string `yaml:"name"`
		Services map[string]struct {
			ContainerName string   `yaml:"container_name"`
			Ports         []string `yaml:"ports"`
		} `yaml:"services"`
	}
	require.NoError(t, yaml.Unmarshal(b, &c))
	require.NotEmpty(t, c.Name)
	port := func(svc string) string {
		require.Len(t, c.Services[svc].Ports, 1, svc)
		parts := strings.Split(c.Services[svc].Ports[0], ":")
		return parts[len(parts)-2]
	}
	assert.Equal(t, c.Name+"_db_local", c.Services["postgres-db"].ContainerName)
	assert.Equal(t, c.Name+"_db_test", c.Services["postgres-test"].ContainerName)
	assert.Equal(t, c.Name+"_redis_local", c.Services["redis-db"].ContainerName)

	// The real file in a fixture: the published ports pass, a neighbour does not.
	f := newCodeFolder(t)
	writeFile(t, filepath.Join(f.dir, "docker", "docker-compose.local.yml"), string(b), 0o644)
	for _, p := range []string{port("postgres-db"), port("postgres-test")} {
		writeFile(t, filepath.Join(f.dir, "env", ".env.local"), "DB_HOST=localhost\nDB_PORT="+p+"\nREDIS_HOST=localhost\nREDIS_PORT="+port("redis-db")+"\n", 0o600)
		r := f.run(nil, "", "run", "http")
		assert.Equal(t, 0, r.code, "port %s: %s", p, r.out)
		f.calls()
	}
	n, err := strconv.Atoi(port("postgres-test"))
	require.NoError(t, err)
	writeFile(t, filepath.Join(f.dir, "env", ".env.local"), "DB_HOST=localhost\nDB_PORT="+strconv.Itoa(n+1)+"\n", 0o600)
	r := f.run(nil, "", "migrate-status")
	assert.Equal(t, 1, r.code, r.out)
	r = f.run(nil, "", "logs", c.Name+"_db_test")
	assert.Equal(t, 0, r.code, r.out)
}

// TestOps_LocalRedisGuard: a local command that starts the app runs only against the local Redis (a loopback host on
// the published port, or the local Redis container), or without Redis (REDIS_HOST set empty).
func TestOps_LocalRedisGuard(t *testing.T) {
	t.Parallel()
	const db = "DB_HOST=localhost\nDB_PORT=" + fixtureDevPort + "\n"
	cases := []struct {
		name  string
		local string
		env   []string
		ok    bool
		msg   string
	}{
		{"local Redis", "REDIS_HOST=localhost\nREDIS_PORT=" + fixtureRedisPort + "\n", nil, true, ""},
		{"the container", "REDIS_HOST=" + fixtureProject + "_redis_local\nREDIS_PORT=6379\n", nil, true, ""},
		{"ipv6 loopback", "REDIS_HOST=::1\nREDIS_PORT=" + fixtureRedisPort + "\n", nil, true, ""},
		{"no Redis", "REDIS_HOST=\n", nil, true, ""},
		{"no Redis from the environment", "REDIS_HOST=10.0.0.5\n", []string{"REDIS_HOST="}, true, ""},
		{"the app's default port", "REDIS_HOST=localhost\n", nil, true, ""}, // localhost and the published port
		{"a server address", "REDIS_HOST=10.0.0.5\nREDIS_PORT=6379\n", nil, false, ""},
		{"the server compose name", "REDIS_HOST=redis-db\n", nil, false, ""},
		{"a tunnel on another port", "REDIS_HOST=localhost\nREDIS_PORT=6380\n", nil, false, ""},
		{"a name that starts with 127.", "REDIS_HOST=127.prod.example.com\n", nil, false, ""},
		{"the environment wins", "REDIS_HOST=localhost\n", []string{"REDIS_HOST=10.0.0.5"}, false, ""},
		{"the environment rescues", "REDIS_HOST=10.0.0.5\n", []string{"REDIS_HOST=localhost"}, true, ""},
		{"an unreadable line", "REDIS_HOST: 10.0.0.5\n", nil, false, "cannot read line 3 of env/.env.local"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newCodeFolder(t)
			writeFile(t, filepath.Join(f.dir, "env", ".env.local"), db+c.local, 0o600)
			for _, args := range [][]string{{"run", "http"}, {"run", "bot"}, {"dev"}} {
				r := f.run(c.env, "", args...)
				if c.ok {
					assert.NotContains(t, r.out, "refused", "%v", args)
					f.calls()
					continue
				}
				assert.Equal(t, 1, r.code, "%v: %s", args, r.out)
				if c.msg != "" {
					assert.Contains(t, r.out, c.msg)
				} else {
					assert.Contains(t, r.out, "refused: REDIS_HOST")
					assert.Contains(t, r.out, "a local worker would take the server's tasks")
				}
				assert.Empty(t, f.calls(), "%v", args)
			}
			// The refusal names the file, never the value.
			r := f.run(c.env, "", "run", "http")
			assert.NotContains(t, r.out, "10.0.0.5")
			f.calls()
		})
	}
}

// TestOps_ServerSetupText: the printed steps hold the sparse clone and every later step, in order.
func TestOps_ServerSetupText(t *testing.T) {
	t.Parallel()
	f := newCodeFolder(t)
	f.git(f.dir, "remote", "add", "origin", "git@git.example.com:acme/demo.git")
	r := f.run(nil, "", "server-setup")
	require.Equal(t, 0, r.code)
	order := []string{
		"ssh-keygen -t ed25519 -f ~/.ssh/" + fixtureProject + "_deploy",
		"git clone --filter=blob:none --no-checkout --sparse git@git.example.com:acme/demo.git " + fixtureProject,
		"git sparse-checkout set --no-cone '/ops' '/docker/' '/.gitignore'",
		"git checkout main",
		"APP_ENV=production",
		"DB_SSLMODE=require",
		"OPS_IMAGE=<the image path",
		"OPS_DOMAIN=<the domain",
		"env/backup.env",
		"BACKUP_ALERTS=telegram",
		"secrets/firebase-adminsdk.json",
		"./ops server-db-cert",
		"./ops registry-login",
		"an A record from OPS_DOMAIN to this server's IP",
		"No AAAA record",
		"The firewall opens only 22, 80 and 443",
		"./ops server-update <version>",
		"./ops server-logs proxy",
		"./ops server-status",
		"curl -I https://<the domain>/health",
		"./ops server-backup-remote-check",
		"./ops server-backup-now",
	}
	last := -1
	for _, s := range order {
		i := strings.Index(r.out, s)
		require.Greater(t, i, last, "%q in order", s)
		last = i
	}
	assert.NotContains(t, r.out, "server-migrate", "server-update runs the migrator itself")
	assert.Empty(t, f.calls())
	// Without a remote, a placeholder.
	s := newServerFolder(t)
	s.git(s.dir, "remote", "remove", "origin")
	r = s.run(nil, "", "server-setup")
	require.Equal(t, 0, r.code)
	assert.Contains(t, r.out, "<the repository URL")
}

// TestOps_ServerEnvFilesReadTheSameForCompose: docker compose reads $x in an unquoted or double-quoted value as a
// variable; ops refuses such a line in a server env file before any compose call and names the variable, never the
// value. Single quotes keep any character.
func TestOps_ServerEnvFilesReadTheSameForCompose(t *testing.T) {
	t.Parallel()
	value := "opssecret-dollar-" + randomHex(t)
	cases := []struct {
		name, file, line string
		ok               bool
	}{
		{"unquoted $ in env/.env", ".env", "POSTGRES_PASSWORD=pa$x" + value, false},
		{"braced $ in env/.env", ".env", "REDIS_PASSWORD=pa${x}" + value, false},
		{"double-quoted $ in env/.env", ".env", `POSTGRES_PASSWORD="pa$x` + value + `"`, false},
		{"single quotes keep it", ".env", `POSTGRES_PASSWORD='pa$x "q\ ` + value + `'`, true},
		{"no $ at all", ".env", `REDIS_PASSWORD=pa "q\ ` + value, true},
		{"an unreadable line", ".env", "oops " + value, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newServerFolder(t)
			p := filepath.Join(f.dir, "env", c.file)
			b, err := os.ReadFile(p)
			require.NoError(t, err)
			writeFile(t, p, string(b)+c.line+"\n", 0o600)
			r := f.run(nil, "", "server-status")
			assert.NotContains(t, r.out, value, "never the value")
			if c.ok {
				require.Equal(t, 0, r.code, r.out)
				assert.Len(t, f.calls(), 1)
				return
			}
			assert.Equal(t, 1, r.code, r.out)
			assert.Contains(t, r.out, "env/"+c.file)
			assert.Empty(t, f.calls(), "refused before any compose call")
		})
	}
	// A name compose interpolates, set in the shell (even empty), is refused and named; OPS_TAG is ops's own.
	for _, v := range []string{"POSTGRES_PASSWORD=" + value, "REDIS_PASSWORD=", "POSTGRES_DB=x", "OPS_IMAGE=example/app"} {
		f := newServerFolder(t)
		r := f.run([]string{v}, "", "server-status")
		assert.Equal(t, 1, r.code, "%s: %s", v, r.out)
		name := strings.SplitN(v, "=", 2)[0]
		assert.Contains(t, r.out, name+" is set in this shell")
		assert.NotContains(t, r.out, value)
		assert.Empty(t, f.calls())
	}
	f := newServerFolder(t)
	r := f.run([]string{"OPS_TAG=1.2.3"}, "", "server-status")
	assert.Equal(t, 0, r.code, r.out)
	f.calls()
}

// TestOps_ProxyEnvForm: Caddy reads {$OPS_DOMAIN} and {$OPS_ACME_EMAIL} into its config as text before it parses
// it, so ops refuses any server compose call unless OPS_DOMAIN is a plain lowercase domain and OPS_ACME_EMAIL is
// empty or a plain email: a scheme would serve the site without TLS, and a quote, a brace, a space or a newline
// would add config. The message names the variable, never the value.
func TestOps_ProxyEnvForm(t *testing.T) {
	t.Parallel()
	const plain = "OPS_DOMAIN in env/.env must be a plain lowercase domain"
	const email = "OPS_ACME_EMAIL in env/.env must be a plain email address"
	cases := []struct {
		name  string
		lines []string // replace the fixture's OPS_DOMAIN line
		msg   string   // "" = accepted
	}{
		{"the fixture's plain domain", []string{"OPS_DOMAIN=api.example.com"}, ""},
		{"single quotes", []string{"OPS_DOMAIN='api.example.com'"}, ""},
		{"an email", []string{"OPS_DOMAIN=api.example.org", "OPS_ACME_EMAIL=ops+tls@example.org"}, ""},
		{"an empty email", []string{"OPS_DOMAIN=api.example.org", "OPS_ACME_EMAIL="}, ""},
		{"missing", nil, "OPS_DOMAIN is not set in env/.env"},
		{"empty", []string{"OPS_DOMAIN="}, "OPS_DOMAIN is not set in env/.env"},
		{"a scheme", []string{"OPS_DOMAIN=https://api.example.com"}, plain},
		{"plain http", []string{"OPS_DOMAIN=http://api.example.com"}, plain},
		{"a path", []string{"OPS_DOMAIN=api.example.com/x"}, plain},
		{"a port", []string{"OPS_DOMAIN=api.example.com:8443"}, plain},
		{"upper case", []string{"OPS_DOMAIN=Api.Example.com"}, plain},
		{"no dot", []string{"OPS_DOMAIN=localhost"}, plain},
		{"two sites", []string{`OPS_DOMAIN="api.example.com, :80"`}, plain},
		{"a brace", []string{"OPS_DOMAIN=api.example.com{"}, plain},
		{"a wildcard", []string{"OPS_DOMAIN=*.example.com"}, plain},
		{"a quote in the email", []string{"OPS_DOMAIN=api.example.org", `OPS_ACME_EMAIL='a"b@example.org'`}, email},
		{"a brace in the email", []string{"OPS_DOMAIN=api.example.org", "OPS_ACME_EMAIL=a}b@example.org"}, email},
		{"not an email", []string{"OPS_DOMAIN=api.example.org", "OPS_ACME_EMAIL=nomail"}, email},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newServerFolder(t)
			p := filepath.Join(f.dir, "env", ".env")
			b, err := os.ReadFile(p)
			require.NoError(t, err)
			var kept []string
			for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
				if !strings.HasPrefix(l, "OPS_DOMAIN=") {
					kept = append(kept, l)
				}
			}
			writeFile(t, p, strings.Join(append(kept, c.lines...), "\n")+"\n", 0o600)
			r := f.run(nil, "", "server-status")
			if c.msg == "" {
				require.Equal(t, 0, r.code, r.out)
				assert.Len(t, f.calls(), 1)
				return
			}
			assert.Equal(t, 1, r.code, r.out)
			assert.Contains(t, r.out, c.msg)
			assert.Empty(t, f.calls(), "refused before any compose call")
			for _, l := range c.lines {
				if _, v, _ := strings.Cut(l, "="); strings.Trim(v, `'"`) != "" {
					assert.NotContains(t, r.out, strings.Trim(v, `'"`), "never the value")
				}
			}
		})
	}
	for _, v := range []string{"OPS_DOMAIN=evil.example", "OPS_ACME_EMAIL="} {
		f := newServerFolder(t)
		r := f.run([]string{v}, "", "server-status")
		assert.Equal(t, 1, r.code, "%s: %s", v, r.out)
		assert.Contains(t, r.out, strings.SplitN(v, "=", 2)[0]+" is set in this shell")
		assert.Empty(t, f.calls())
	}
}

// TestOps_PruneNeverAll: server-prune removes dangling images only: never -a, volumes, containers or the whole
// system.
func TestOps_PruneNeverAll(t *testing.T) {
	t.Parallel()
	body := opsFunctions(t)["cmd_server_prune"]
	require.NotEmpty(t, body)
	body = body[:strings.Index(body, "\n}\n")]
	var runs []string
	for _, l := range strings.Split(body, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "run ") || strings.HasPrefix(l, "docker ") {
			runs = append(runs, l)
		}
	}
	assert.Equal(t, []string{"run docker image prune -f"}, runs, "one command: dangling images only")
}

// TestOps_RegistryHost: registry-login logs in to the registry OPS_IMAGE names (Docker Hub for a short path).
func TestOps_RegistryHost(t *testing.T) {
	t.Parallel()
	body := opsFunctions(t)["registry_host"]
	require.NotEmpty(t, body)
	for img, want := range map[string]string{
		"ghcr.io/acme/app":           "ghcr.io",
		"registry.example.com/a/b/c": "registry.example.com",
		"localhost:5000/app":         "localhost:5000",
		"acme/app":                   "docker.io",
		"app":                        "docker.io",
	} {
		out, err := exec.Command("bash", "-c", "registry_host() {"+body+"\nregistry_host \"$1\"", "x", img).CombinedOutput()
		require.NoError(t, err, "%s", out)
		assert.Equal(t, want, string(out), img)
	}
}
