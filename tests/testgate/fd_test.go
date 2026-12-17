package testgate_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The gate's lock descriptor (fd 9) is never inherited: every command and subshell scripts/test.sh starts after it
// takes the lock closes it (9>&-), so no test process, nor a detached child of one, nor tee, can hold the shared
// gate after the script ends.

// fdCheck (sourced with the command's name and arguments) reports, as "FD9 <name> <args>", a process that holds
// the gate's lock file open, and as "FD9 subshell-of <name> <args>" one of the gate's own subshells between it and
// the gate (a command or process substitution, a pipeline part: forks of the gate, with its command line; the
// topmost one is the gate itself) that does: a subshell that only waits for its command holds the lock as long.
// It runs only real binaries (never a wrapper) and bash builtins.
const fdCheck = `fdcheck_name=$1
shift
fd9_held() {
	local f
	for f in /proc/$1/fd/*; do
		[ "$(REAL_READLINK "$f" 2>/dev/null)" = "$GATE_LOCK" ] && return 0
	done
	return 1
}
ppid_of() {
	local k v
	while read -r k v; do
		[ "$k" = PPid: ] && echo "$v" && return
	done <"/proc/$1/status"
}
if fd9_held $$; then echo "FD9 $fdcheck_name $*" >>"$STUB_LOG"; fi
fdcheck_p=$(ppid_of $$)
while [ -n "$fdcheck_p" ] && [ "$fdcheck_p" -gt 1 ]; do
	fdcheck_pp=$(ppid_of "$fdcheck_p")
	[ -n "$fdcheck_pp" ] && REAL_CMP -s "/proc/$fdcheck_p/cmdline" "/proc/$fdcheck_pp/cmdline" || break
	if fd9_held "$fdcheck_p"; then echo "FD9 subshell-of $fdcheck_name $*" >>"$STUB_LOG"; fi
	fdcheck_p=$fdcheck_pp
done
`

// syncBuffer collects a running script's output (written by exec's copier, read by the test).
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (g *gate) exitCode(err error, out string) int {
	g.t.Helper()
	if err == nil {
		return 0
	}
	exitErr, ok := err.(*exec.ExitError)
	require.True(g.t, ok, "%v\n%s", err, out)
	return exitErr.ExitCode()
}

func (g *gate) stubLog() string {
	g.t.Helper()
	log, err := os.ReadFile(g.log)
	if os.IsNotExist(err) {
		return ""
	}
	require.NoError(g.t, err)
	return string(log)
}

const otherProjectHolder = "pid 4242 (project other_project, worktree /home/u/other_project, full gate, since 2026-12-16 18:00:00)"

// runWhileHeld starts the script while another project's gate holds the shared lock, waits until it says it
// waits for that holder (and has run nothing), releases the lock, and returns what the run did.
func (g *gate) runWhileHeld(args ...string) (string, int, string) {
	g.t.Helper()
	require.NoError(g.t, os.MkdirAll(filepath.Dir(g.lock), 0o755))
	require.NoError(g.t, os.WriteFile(g.lock+".holder", []byte(otherProjectHolder+"\n"), 0o644))
	f, err := os.OpenFile(g.lock, os.O_WRONLY|os.O_CREATE, 0o644)
	require.NoError(g.t, err)
	require.NoError(g.t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX))
	released := false
	release := func() {
		if !released {
			released = true
			require.NoError(g.t, f.Close())
		}
	}
	g.t.Cleanup(release)
	cmd := exec.Command("bash", append([]string{filepath.Join(g.root, "scripts", "test.sh")}, args...)...)
	cmd.Dir = g.root
	cmd.Env = g.env
	var out syncBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	require.NoError(g.t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(out.String(), "waiting for the test gate held by "+otherProjectHolder) {
		select {
		case err := <-done:
			release()
			g.t.Fatalf("the gate ended without waiting (%v):\n%s", err, out.String())
		default:
		}
		require.True(g.t, time.Now().Before(deadline), "the gate never said it waits:\n%s", out.String())
		time.Sleep(20 * time.Millisecond) // polling the script's output
	}
	assert.NotContains(g.t, g.stubLog(), "TEST ", "nothing runs while another project's gate holds the lock")
	release()
	select {
	case err := <-done:
		return out.String(), g.exitCode(err, out.String()), g.stubLog()
	case <-time.After(2 * time.Minute):
		require.NoError(g.t, cmd.Process.Kill()) // the gate hung after the release
		g.t.Fatalf("the gate did not run after the lock was released:\n%s", out.String())
		return "", 0, ""
	}
}

// wrapped are the external commands scripts/test.sh starts; each gets a wrapper that reports the lock's open
// descriptor. (go, systemd-run and docker are stubs that check themselves; id runs only for defaults the tests
// set, see TestGate_LockFdNotInherited.)
var wrapped = []string{"bash", "cat", "date", "rm", "realpath", "id", "tr", "mkdir", "flock", "git", "sort", "dirname",
	"mktemp", "tee", "grep", "sed", "awk", "journalctl", "cut", "nice", "ionice", "head"}

// wrapCommands puts a wrapper before every wrapped command (it logs RAN <name>, checks the descriptors, then runs
// the real command) and stubs docker; passThroughScope makes systemd-run work (the ceiling path), running its
// command after "--".
func (g *gate) wrapCommands(passThroughScope bool) {
	g.t.Helper()
	wrap := filepath.Join(filepath.Dir(g.bin), "wrap")
	require.NoError(g.t, os.MkdirAll(wrap, 0o755))
	realBash, err := exec.LookPath("bash")
	require.NoError(g.t, err)
	for _, name := range wrapped {
		real, err := exec.LookPath(name)
		if err != nil {
			continue // not on this machine: the script does not run it either (ionice, journalctl)
		}
		s := "#!" + realBash + "\necho \"RAN " + name + "\" >>\"$STUB_LOG\"\n. \"$FD_CHECK\" " + name + " \"$@\"\n" +
			"exec " + real + " \"$@\"\n"
		require.NoError(g.t, os.WriteFile(filepath.Join(wrap, name), []byte(s), 0o755))
	}
	docker := "#!" + realBash + "\necho \"RAN docker\" >>\"$STUB_LOG\"\n. \"$FD_CHECK\" docker \"$@\"\nexit 0\n"
	require.NoError(g.t, os.WriteFile(filepath.Join(g.bin, "docker"), []byte(docker), 0o755))
	if passThroughScope {
		scope := "#!" + realBash + "\necho \"RAN systemd-run\" >>\"$STUB_LOG\"\n. \"$FD_CHECK\" systemd-run \"$@\"\n" +
			"while [ $# -gt 0 ] && [ \"$1\" != -- ]; do shift; done\n[ $# -gt 0 ] || exit 0 # the probe\nshift\nexec \"$@\"\n"
		require.NoError(g.t, os.WriteFile(filepath.Join(g.bin, "systemd-run"), []byte(scope), 0o755))
	}
	g.env = append(g.env, "PATH="+wrap+string(os.PathListSeparator)+g.bin+string(os.PathListSeparator)+g.path)
}

// fdLeaks returns the FD9 lines other than the lock holder's own flock calls, and whether those were seen (the
// check's positive control: it does see the descriptor where it must be).
func fdLeaks(log string) ([]string, bool) {
	var leaks []string
	holderSeen := false
	for _, l := range strings.Split(log, "\n") {
		switch {
		case l == "FD9 flock -n 9" || l == "FD9 flock -w 30 9":
			holderSeen = true
		case strings.HasPrefix(l, "FD9 "):
			leaks = append(leaks, l)
		}
	}
	return leaks, holderSeen
}

// TestGate_LockFdNotInherited: no process the gate starts holds the gate's lock open: every command after the lock
// closes fd 9 (9>&-), the lock holder's own flock calls only excepted. Otherwise a test process, or a detached
// child of one, or tee, could keep the shared gate held after the script ends. Every path of the script runs:
// without and with the memory ceiling, the test server check, quick mode's package listing, a failing run (the
// journal check), the wait for another gate, and the Go cache trim.
func TestGate_LockFdNotInherited(t *testing.T) {
	t.Parallel()
	ran := map[string]bool{}
	var mu sync.Mutex
	for _, c := range []struct {
		name  string
		scope bool
		setup func(g *gate) []string
		wait  bool
	}{
		{name: "full, no ceiling"},
		{name: "full, ceiling", scope: true},
		{name: "test server check", setup: func(g *gate) []string {
			g.env = append(g.env, "APP_TEST_DB_HOST=", "APP_TEST_DB_PORT=")
			return nil
		}},
		{name: "quick, package listing", setup: func(g *gate) []string {
			g.git("init", "-q", "-b", "main")
			g.git("add", "-A")
			g.git("commit", "-q", "-m", "base")
			// quick mode matches packages by this module's path (gatecopy)
			for rel, src := range map[string]string{"pkg/a.go": "package pkg\n",
				"tests/t/t_test.go": "package t_test\n\nimport _ \"gatecopy/pkg\"\n"} {
				require.NoError(g.t, os.MkdirAll(filepath.Join(g.root, filepath.Dir(rel)), 0o755))
				require.NoError(g.t, os.WriteFile(filepath.Join(g.root, rel), []byte(src), 0o644))
			}
			return []string{"quick"}
		}},
		{name: "failing run", setup: func(g *gate) []string {
			g.env = append(g.env, "STUB_TEST_EXIT=1")
			return nil
		}},
		{name: "waiting for another gate", wait: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t, 25*time.Hour) // the trim runs too
			var args []string
			if c.setup != nil {
				args = c.setup(g)
			}
			g.wrapCommands(c.scope)
			var out, log string
			var code int
			if c.wait {
				out, _, log = g.runWhileHeld(args...)
			} else {
				out, code, log = g.run(args...)
				if c.name == "failing run" {
					assert.Equal(t, 1, code, out)
				} else {
					require.Equal(t, 0, code, out)
				}
			}
			assert.Contains(t, log, "TEST ", out)
			assert.Equal(t, "yes", logValue(t, log, "LOCKED"), "the lock is held while go test runs")
			leaks, holderSeen := fdLeaks(log)
			assert.Empty(t, leaks, "a process the gate started holds the gate's lock open")
			assert.True(t, holderSeen, "the check sees the lock holder's own descriptor")
			mu.Lock()
			defer mu.Unlock()
			for _, l := range strings.Split(log, "\n") {
				if name, ok := strings.CutPrefix(l, "RAN "); ok {
					ran[name] = true
				}
			}
			switch c.name {
			case "full, ceiling":
				assert.Contains(t, log, "RAN systemd-run")
			case "test server check":
				assert.Contains(t, log, "RAN docker")
			case "quick, package listing":
				assert.Contains(t, log, "CALL list", "go list ran")
			}
		})
	}
	t.Cleanup(func() {
		// Every wrapped command ran in some path (id only for defaults these runs set: APP_TEST_RUN_BASE,
		// XDG_RUNTIME_DIR), so the check covered it.
		var missing []string
		for _, name := range wrapped {
			if _, err := exec.LookPath(name); err != nil || name == "id" {
				continue
			}
			if !ran[name] {
				missing = append(missing, name)
			}
		}
		sort.Strings(missing)
		assert.Empty(t, missing, "wrapped commands no path ran")
	})
}
