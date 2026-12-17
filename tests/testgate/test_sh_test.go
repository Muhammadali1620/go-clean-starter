package testgate_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests of scripts/test.sh run a copy of the real script with bash in a throwaway root. The Go build
// cache is a temporary GOCACHE (never the user's); systemd-run fails (the run takes the no-ceiling path) and go
// is a stub: `go test` records what the run would start (its arguments, and trim.txt and the cache entries at
// that moment) and does nothing; every other go command (go env, go build -n) is the real go on the
// temporary cache, so the trim is Go's own. The script's lock folder and run folders are temporary too, so a
// test never waits for (or blocks) the real gate it runs in. Every call of the go stub reports (FD9) when it
// holds the gate's lock file open (fd_test.go): no process the gate starts may inherit the lock's descriptor.

// envScript overrides the script under test (a break check runs a changed copy); default scripts/test.sh.
const envScript = "APP_TESTGATE_SCRIPT"

const goStub = `#!/usr/bin/env bash
. "$FD_CHECK" go "$@"
if [ "$1" = test ]; then
	{
		printf 'TEST GOCACHE=%s\n' "$GOCACHE"
		printf 'TRIM=%s\n' "$(cat "$GOCACHE/trim.txt" 2>/dev/null)"
		for e in ab/abcd-d cd/cdef-d; do
			if [ -e "$GOCACHE/$e" ]; then echo "ENTRY $e present"; else echo "ENTRY $e gone"; fi
		done
		printf 'ARGS='
		printf '[%s]' "$@"
		echo
		printf 'HOLDER=%s\n' "$(cat "$GATE_LOCK.holder" 2>/dev/null)"
		if flock -n "$GATE_LOCK" true; then echo LOCKED=no; else echo LOCKED=yes; fi
	} >>"$STUB_LOG"
	exit "${STUB_TEST_EXIT:-0}"
fi
printf 'CALL %s GOCACHE=%s\n' "$1" "$GOCACHE" >>"$STUB_LOG"
exec "$STUB_REAL_GO" "$@"
`

type gate struct {
	t     *testing.T
	root  string
	cache string
	log   string
	env   []string
	bin   string // the stubs (go, systemd-run), first on PATH
	lock  string // the shared lock file (symlinks resolved, as /proc/PID/fd shows it)
	path  string // the real PATH
}

// newGate builds the throwaway root: the script, a go.mod, the stubs, and a cache whose trim.txt is trimAge
// old with one entry unused for 7 days (Go's trim removes it) and one used now (kept).
func newGate(t *testing.T, trimAge time.Duration) *gate {
	t.Helper()
	src := os.Getenv(envScript)
	if src == "" {
		src = filepath.Join("..", "..", "scripts", "test.sh")
	}
	script, err := os.ReadFile(src)
	require.NoError(t, err)
	realGo, err := exec.LookPath("go")
	require.NoError(t, err)

	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	g := &gate{t: t, root: filepath.Join(base, "root"), cache: filepath.Join(base, "gocache"),
		log: filepath.Join(base, "stub.log"), bin: filepath.Join(base, "bin"), path: os.Getenv("PATH"),
		lock: filepath.Join(base, "xdg", "go-test-gate.lock")}
	bin := g.bin
	for _, d := range []string{filepath.Join(g.root, "scripts"), bin, filepath.Join(g.cache, "ab"),
		filepath.Join(g.cache, "cd"), filepath.Join(base, "xdg"), filepath.Join(base, "runs")} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	write := func(p, s string, mode os.FileMode) { require.NoError(t, os.WriteFile(p, []byte(s), mode)) }
	write(filepath.Join(g.root, "scripts", "test.sh"), string(script), 0o755)
	write(filepath.Join(g.root, "go.mod"), "module gatecopy\n\ngo 1.26\n", 0o644)
	require.NoError(t, os.MkdirAll(filepath.Join(g.root, "docker"), 0o755))
	write(filepath.Join(g.root, "docker", "docker-compose.local.yml"), "name: gatecopy\nservices: {}\n", 0o644)
	write(filepath.Join(bin, "go"), goStub, 0o755)
	realReadlink, err := exec.LookPath("readlink")
	require.NoError(t, err)
	realCmp, err := exec.LookPath("cmp")
	require.NoError(t, err)
	fdCheckFile := filepath.Join(base, "fdcheck.sh")
	write(fdCheckFile, strings.NewReplacer("REAL_READLINK", realReadlink, "REAL_CMP", realCmp).Replace(fdCheck), 0o644)
	write(filepath.Join(bin, "systemd-run"), "#!/usr/bin/env bash\nexit 1\n", 0o755)

	write(filepath.Join(g.cache, "trim.txt"), strconv.FormatInt(time.Now().Add(-trimAge).Unix(), 10), 0o644)
	old := filepath.Join(g.cache, "ab", "abcd-d")
	write(old, "old", 0o644)
	week := time.Now().Add(-7 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(old, week, week))
	write(filepath.Join(g.cache, "cd", "cdef-d"), "fresh", 0o644)

	g.env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GOCACHE="+g.cache,
		"XDG_RUNTIME_DIR="+filepath.Join(base, "xdg"),
		"APP_TEST_GATE_DIR=",
		"APP_TEST_RUN_BASE="+filepath.Join(base, "runs"),
		"APP_TEST_DB_HOST=localhost", // the script skips its check of the docker test server
		"APP_TEST_DRY_RUN=",
		"STUB_LOG="+g.log,
		"STUB_REAL_GO="+realGo,
		"GATE_LOCK="+g.lock,
		"FD_CHECK="+fdCheckFile,
	)
	return g
}

// git makes the root a repository on main with one commit (quick mode needs a base).
func (g *gate) git(args ...string) {
	g.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
	cmd.Dir = g.root
	out, err := cmd.CombinedOutput()
	require.NoError(g.t, err, "%s", out)
}

// run runs the script and returns its output, exit code and the stub's log.
func (g *gate) run(args ...string) (string, int, string) {
	g.t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(g.root, "scripts", "test.sh")}, args...)...)
	cmd.Dir = g.root
	cmd.Env = g.env
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		require.True(g.t, ok, "%v\n%s", err, out)
		code = exitErr.ExitCode()
	}
	log, err := os.ReadFile(g.log)
	if os.IsNotExist(err) {
		return string(out), code, ""
	}
	require.NoError(g.t, err)
	return string(out), code, string(log)
}

// logValue returns the value of the first "KEY=" line of the stub's log.
func logValue(t *testing.T, log, key string) string {
	t.Helper()
	for _, l := range strings.Split(log, "\n") {
		if v, ok := strings.CutPrefix(l, key+"="); ok {
			return v
		}
	}
	t.Fatalf("no %s in the stub's log:\n%s", key, log)
	return ""
}

// Every go command of the run used the temporary cache, never the user's.
func assertOnlyTempCache(t *testing.T, g *gate, log string) {
	t.Helper()
	n := 0
	for _, l := range strings.Split(log, "\n") {
		if strings.HasPrefix(l, "CALL ") || strings.HasPrefix(l, "TEST ") {
			n++
			assert.True(t, strings.HasSuffix(l, " GOCACHE="+g.cache), "a go command outside the temporary cache: %s", l)
		}
	}
	assert.Positive(t, n)
}

// A trim that would come due within 12 h runs before the run's go test, in every mode: at go test time
// trim.txt is fresh and Go's own trim has removed the entry unused for 7 days (the fresh one stays).
func TestGate_TrimRunsBeforeThePackages(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		age  time.Duration
		mode string
	}{
		{"full, a day old", 25 * time.Hour, "full"},
		{"full, 13 h old", 13 * time.Hour, "full"},
		{"quick, a day old", 25 * time.Hour, "quick"},
		{"subset, a day old", 25 * time.Hour, "subset"},
		{"full, in the future", -3 * time.Hour, "full"},
		{"full, a leading zero", 0, "leading zero"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t, c.age)
			var args []string
			switch c.mode {
			case "quick":
				g.git("init", "-q", "-b", "main")
				g.git("add", "-A")
				g.git("commit", "-q", "-m", "base")
				require.NoError(t, os.MkdirAll(filepath.Join(g.root, "tests", "internal"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(g.root, "tests", "internal", "x.go"), []byte("package x\n"),
					0o644)) // a harness change: quick runs every test package
				args = []string{"quick"}
			case "subset":
				args = []string{"--", "./tests/api", "-run", "X", "-timeout", "10m"}
			}
			if c.mode == "leading zero" { // "089" is 89 for Go: long due; bash must not read it as octal
				require.NoError(t, os.WriteFile(filepath.Join(g.cache, "trim.txt"), []byte("089"), 0o644))
			}
			start := time.Now().Unix()
			out, code, log := g.run(args...)
			require.Equal(t, 0, code, out)
			assert.Contains(t, out, "test gate: ran Go's build cache trim before the run")
			trim, err := strconv.ParseInt(logValue(t, log, "TRIM"), 10, 64)
			require.NoError(t, err, log)
			assert.GreaterOrEqual(t, trim, start, "trim.txt is fresh when go test starts")
			assert.LessOrEqual(t, trim, time.Now().Unix())
			assert.Contains(t, log, "ENTRY ab/abcd-d gone", "Go's trim ran before go test")
			assert.Contains(t, log, "ENTRY cd/cdef-d present", "the trim removes only entries unused for 5 days")
			build, test := strings.Index(log, "CALL build"), strings.Index(log, "TEST ")
			require.GreaterOrEqual(t, build, 0, log)
			assert.Less(t, build, test, "the trim's go build -n runs first")
			assertOnlyTempCache(t, g, log)
		})
	}
}

// A trim done less than 12 h ago is far enough from the next one: nothing is changed or removed.
func TestGate_RecentTrimIsLeftAlone(t *testing.T) {
	t.Parallel()
	g := newGate(t, time.Hour)
	before, err := os.ReadFile(filepath.Join(g.cache, "trim.txt"))
	require.NoError(t, err)
	out, code, log := g.run()
	require.Equal(t, 0, code, out)
	assert.NotContains(t, out, "build cache trim")
	assert.Equal(t, string(before), logValue(t, log, "TRIM"))
	assert.Contains(t, log, "ENTRY ab/abcd-d present")
	assert.NotContains(t, log, "CALL build")
	assertOnlyTempCache(t, g, log)
}

// The timeouts: cmd/go gets the test timeout + 60 min (its kill counts the lane wait), the binaries keep
// their own alarm through -args -test.timeout=T, after every other flag. The default T is 45m.
func TestGate_TimeoutSplit(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "[test][./...][-race][-count=1][-timeout][105m][-args][-test.timeout=45m]"}, // the default
		{[]string{"--", "./tests/api", "-run", "X", "-timeout", "10m"},
			"[test][./tests/api][-race][-count=1][-timeout][70m][-run][X][-args][-test.timeout=10m]"},
		{[]string{"--", "-timeout=90s", "-v"}, "[test][./...][-race][-count=1][-timeout][3690s][-v][-args][-test.timeout=90s]"},
		{[]string{"--", "-timeout", "0"}, "[test][./...][-race][-count=1][-timeout][0]"},
		{[]string{"--", "-timeout", "0s"}, "[test][./...][-race][-count=1][-timeout][0]"},
		{[]string{"--", "-test.timeout=5m"}, "[test][./...][-race][-count=1][-timeout][65m][-args][-test.timeout=5m]"},
		{[]string{"--", "--test.timeout", "2m", "-v"}, "[test][./...][-race][-count=1][-timeout][62m][-v][-args][-test.timeout=2m]"},
	} {
		t.Run(strings.Join(c.args, " "), func(t *testing.T) {
			t.Parallel()
			g := newGate(t, time.Hour)
			out, code, log := g.run(c.args...)
			require.Equal(t, 0, code, out)
			assert.Equal(t, c.want, logValue(t, log, "ARGS"))
		})
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--", "-args"}, "scripts/test.sh passes -args itself"},
		{[]string{"--", "-timeout", "500ms"}, "-timeout must be a duration in h/m/s units"},
		{[]string{"--", "-timeout"}, "-timeout must be a duration in h/m/s units"},
	} {
		t.Run(strings.Join(c.args, " "), func(t *testing.T) {
			t.Parallel()
			g := newGate(t, time.Hour)
			out, code, log := g.run(c.args...)
			assert.Equal(t, 2, code, out)
			assert.Contains(t, out, c.want)
			assert.NotContains(t, log, "TEST ", "nothing runs")
		})
	}
}

// A failed trim command puts the previous trim.txt back (a 0 left behind would make the next go command
// anywhere trim at once) and stops the run before go test.
func TestGate_FailedTrimRestoresTrimTxt(t *testing.T) {
	t.Parallel()
	g := newGate(t, 25*time.Hour)
	before, err := os.ReadFile(filepath.Join(g.cache, "trim.txt"))
	require.NoError(t, err)
	g.env = append(g.env, "GOFLAGS=-app-no-such-flag") // the real go build -n fails on it; go env does not
	out, code, log := g.run()
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "go build -n errors failed")
	assert.NotContains(t, log, "TEST ", "nothing runs")
	after, err := os.ReadFile(filepath.Join(g.cache, "trim.txt"))
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
}

// The gate lock is shared by every project built from the template: its path is
// $XDG_RUNTIME_DIR/go-test-gate.lock (no project name in it), and a run waits while another holds it.
func TestGate_SharedLockAcrossProjects(t *testing.T) {
	g := newGate(t, time.Hour)
	xdg := ""
	for _, kv := range g.env {
		if v, ok := strings.CutPrefix(kv, "XDG_RUNTIME_DIR="); ok {
			xdg = v
		}
	}
	require.NotEmpty(t, xdg)
	lock := filepath.Join(xdg, "go-test-gate.lock")

	// Another project's gate holds the lock for a moment (flock(1) on the same file).
	// The marker is written while the lock is held, so the run below starts behind a held lock.
	marker := filepath.Join(t.TempDir(), "held")
	holder := exec.Command("flock", lock, "sh", "-c", `echo held >"$1"; sleep 2`, "holder", marker)
	require.NoError(t, holder.Start())
	t.Cleanup(func() { _ = holder.Wait() })
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		require.True(t, time.Now().Before(deadline), "the holder never took the lock")
		time.Sleep(20 * time.Millisecond)
	}

	out, code, _ := g.run()
	require.Equal(t, 0, code, out)
	assert.Contains(t, out, "waiting for the test gate", "the run must wait for the other project's gate")
	_, err := os.Stat(lock)
	assert.NoError(t, err, "the gate lock is %s", lock)
}
