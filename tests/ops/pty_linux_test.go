//go:build linux

package ops_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The prompts, menus and confirmations of ops on a REAL terminal: a pseudo-terminal from /dev/ptmx. ops decides
// "terminal" with [ -t 0 ] and [ -t 2 ]; it has no switch a test could set instead.

// loadSafeWait bounds every wait for a fact (a prompt, the exit); never a fixed sleep.
const loadSafeWait = 30 * time.Second

func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() }) // test cleanup: the copier may have closed it already
	fd := int(m.Fd())
	require.NoError(t, unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0), "unlock the slave")
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	require.NoError(t, err)
	s, err := os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|unix.O_NOCTTY, 0)
	require.NoError(t, err)
	return m, s
}

type syncBytes struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBytes) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBytes) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// ptyRun is ops running on a terminal.
type ptyRun struct {
	t      *testing.T
	master *os.File
	out    *syncBytes
	done   chan struct{}
	code   int
}

// startPTY runs ./ops with stdin, stdout and stderr on a new terminal (its controlling terminal).
func (f *fixture) startPTY(t *testing.T, env []string, args ...string) *ptyRun {
	t.Helper()
	m, s := openPTY(t)
	cmd := exec.Command(filepath.Join(f.dir, "ops"), args...)
	cmd.Dir = f.dir
	cmd.Env = append(append(append(f.baseEnv(), "TERM=xterm"), f.extra...), env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s, s, s
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	require.NoError(t, cmd.Start())
	require.NoError(t, s.Close()) // the child has its own copy: the master sees EOF/EIO when it ends
	p := &ptyRun{t: t, master: m, out: &syncBytes{}, done: make(chan struct{})}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		_, _ = io.Copy(p.out, m) // ends with EIO when the terminal's last user exits
	}()
	go func() {
		err := cmd.Wait()
		<-copied
		var ee *exec.ExitError
		switch {
		case err == nil:
			p.code = 0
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

// waitFor waits until the output contains text.
func (p *ptyRun) waitFor(text string) {
	p.t.Helper()
	deadline := time.Now().Add(loadSafeWait)
	for !strings.Contains(p.out.String(), text) {
		select {
		case <-p.done:
			require.Contains(p.t, p.out.String(), text, "ops ended before it showed it")
			return
		case <-time.After(10 * time.Millisecond):
		}
		require.True(p.t, time.Now().Before(deadline), "waiting for %q; output so far:\n%s", text, p.out.String())
	}
}

// send types a line.
func (p *ptyRun) send(line string) {
	p.t.Helper()
	_, err := p.master.Write([]byte(line + "\r"))
	require.NoError(p.t, err)
}

// wait waits for the exit and returns the code.
func (p *ptyRun) wait() int {
	p.t.Helper()
	return p.waitWithin(loadSafeWait)
}

// waitWithin is wait with its own bound, for a command whose own bounded wait is longer than loadSafeWait.
func (p *ptyRun) waitWithin(d time.Duration) int {
	p.t.Helper()
	select {
	case <-p.done:
	case <-time.After(d):
		p.t.Fatalf("ops did not end; output:\n%s", p.out.String())
	}
	return p.code
}

const (
	escRed    = "\x1b[1;31m"
	escYellow = "\x1b[1;33m"
)

// TestOpsPTY_Confirmations: each dangerous command shows its box (red DANGER / yellow CAREFUL) and runs only after
// the exact word: a wrong word and an empty line cancel (exit 4) and call nothing.
func TestOpsPTY_Confirmations(t *testing.T) {
	t.Parallel()
	for _, d := range dangerCases() {
		t.Run(d.label(), func(t *testing.T) {
			t.Parallel()
			args := append([]string{d.name}, d.args...)
			for _, wrong := range []string{"", "no", "YES", "yes please"} {
				f := d.fixture(t)
				word := strings.NewReplacer("{DB}", f.dbName).Replace(d.word)
				if wrong == word {
					continue
				}
				p := f.startPTY(t, d.env, args...)
				p.waitFor("Type " + word + " to go on")
				p.send(wrong)
				require.Equal(t, 4, p.wait(), p.out.String())
				assert.Contains(t, p.out.String(), "Cancelled. Nothing was done.")
				assert.Equal(t, f.expand(d.pre), f.calls(), "answer %q: only the reads before the box", wrong)
			}

			f := d.fixture(t)
			word := strings.NewReplacer("{DB}", f.dbName).Replace(d.word)
			p := f.startPTY(t, d.env, args...)
			p.waitFor("Type " + word + " to go on")
			out := p.out.String()
			if d.red {
				assert.Contains(t, out, escRed+"| DANGER")
			} else {
				assert.Contains(t, out, escYellow+"| CAREFUL")
			}
			p.send(word)
			require.Equal(t, 0, p.wait(), p.out.String())
			assertCalls(t, f, d.cmdCase, f.calls())
			if d.after != nil {
				d.after(t, f)
			}
			// Nothing from the env files shows, except the database name when it is the word to type.
			for _, s := range f.secrets {
				if s == f.dbName && d.word == "{DB}" {
					continue
				}
				assert.NotContains(t, p.out.String(), s)
			}
		})
	}
}

// TestOpsPTY_NoColor: NO_COLOR turns the colours off; the box and the question stay.
func TestOpsPTY_NoColor(t *testing.T) {
	t.Parallel()
	f := newCodeFolder(t)
	p := f.startPTY(t, []string{"NO_COLOR=1"}, "migrate")
	p.waitFor("Type yes to go on")
	p.send("")
	require.Equal(t, 4, p.wait())
	assert.Contains(t, p.out.String(), "| DANGER")
	assert.NotContains(t, p.out.String(), "\x1b[")
	// Without a terminal there is no colour either.
	r := f.run(nil, "", "migrate-status")
	assert.NotContains(t, r.out, "\x1b[")
}

// TestOpsPTY_AskValue: a missing free value is asked; the answer is used, and an empty answer cancels.
func TestOpsPTY_AskValue(t *testing.T) {
	t.Parallel()
	f := newCodeFolder(t)
	build := func(v string) []string {
		return []string{stub("docker", "build", "-f", "docker/Dockerfile", "-t", fixtureImage+":"+v, "-t", fixtureImage+":"+f.sha(), "-t", fixtureImage+":latest", ".")}
	}
	p := f.startPTY(t, nil, "image-build")
	p.waitFor("Version (like 1.3.0): ")
	p.send("2.0.1")
	require.Equal(t, 0, p.wait(), p.out.String())
	assert.Equal(t, build("2.0.1"), f.calls())

	p = f.startPTY(t, nil, "image-build")
	p.waitFor("Version (like 1.3.0): ")
	p.send("")
	require.Equal(t, 4, p.wait())
	assert.Empty(t, f.calls())

	// An asked value is checked like one on the line.
	p = f.startPTY(t, nil, "image-build")
	p.waitFor("Version (like 1.3.0): ")
	p.send("2.0")
	require.Equal(t, 2, p.wait())
	assert.Contains(t, p.out.String(), "<version> must look like 1.3.0")
	assert.Empty(t, f.calls())

	// Two values: the second asked after the first on the line.
	p = f.startPTY(t, nil, "test-only")
	p.waitFor("Test package (like ./tests/api): ")
	p.send("./tests/x")
	require.Equal(t, 0, p.wait(), p.out.String())
	assert.Equal(t, []string{stub("test.sh", "--", "./tests/x", "-timeout", "10m")}, f.calls())
}

// TestOpsPTY_Choice: a missing value from a list shows a numbered menu; a number or the name picks, anything else
// is refused with the list, Enter cancels.
func TestOpsPTY_Choice(t *testing.T) {
	t.Parallel()
	f := newCodeFolder(t)
	mode := func(m string) []string { return []string{stub("go", "run", "./cmd/app", "-mode", m)} }
	cases := []struct {
		answer string
		code   int
		want   []string
	}{
		{"1", 0, mode("http")},
		{"2", 0, mode("hybrid")},
		{"bot", 0, mode("bot")},
		{"6", 2, nil},
		{"0", 2, nil},
		{"web", 2, nil},
		{"", 4, nil},
	}
	for _, c := range cases {
		p := f.startPTY(t, nil, "run")
		p.waitFor("Choose the mode:")
		p.waitFor("  5) scheduler")
		p.waitFor("Number (Enter cancels): ")
		p.send(c.answer)
		require.Equal(t, c.code, p.wait(), "answer %q: %s", c.answer, p.out.String())
		if c.code == 2 {
			assert.Contains(t, p.out.String(), "<mode> must be one of: http hybrid bot task-worker scheduler")
		}
		assert.Equal(t, c.want, f.calls(), "answer %q", c.answer)
	}
	// A choice that leads to a confirmation (the task-worker note).
	p := f.startPTY(t, nil, "run")
	p.waitFor("Number (Enter cancels): ")
	p.send("4")
	p.waitFor("Ask first.")
	p.waitFor("Type yes to go on")
	p.send("yes")
	require.Equal(t, 0, p.wait(), p.out.String())
	assert.Equal(t, mode("task-worker"), f.calls())

	// The server parts.
	s := newServerFolder(t)
	p = s.startPTY(t, nil, "server-restart")
	p.waitFor("  1) all")
	p.waitFor("Number (Enter cancels): ")
	p.send("1")
	p.waitFor("Type server to go on")
	p.send("server")
	require.Equal(t, 0, p.wait(), p.out.String())
	assert.Equal(t, []string{dc("restart")}, s.calls())
}

// TestOpsPTY_ServerUpdateMigratesBeforeItStarts: a new image never starts on an old schema. When the migrator
// fails, nothing is restarted and docker/.env keeps the running tag.
func TestOpsPTY_ServerUpdateMigratesBeforeItStarts(t *testing.T) {
	t.Parallel()
	f := newServerFolder(t)
	writeFile(t, filepath.Join(f.dir, "docker", ".env"), "# kept\nOPS_TAG=1.0.0\n", 0o644)

	p := f.startPTY(t, []string{"STUB_FAIL_MATCH=migrator up"}, "server-update", "1.1.0")
	p.waitFor("The server now runs image tag: 1.0.0")
	p.waitFor("Type yes to go on")
	p.send("yes")
	require.Equal(t, 1, p.wait(), p.out.String())
	assert.Contains(t, p.out.String(), "the database update failed. Nothing was restarted: the server still runs 1.0.0.")
	assert.Equal(t, []string{proxyValidate(dcTagged), dcTagged("pull") + " {OPS_TAG=1.1.0}", dcTagged("run", "--rm", "migrator", "up") + " {OPS_TAG=1.1.0}"}, f.calls())
	b, err := os.ReadFile(filepath.Join(f.dir, "docker", ".env"))
	require.NoError(t, err)
	assert.Equal(t, "# kept\nOPS_TAG=1.0.0\n", string(b))

	// A failed download stops before the migrator.
	p = f.startPTY(t, []string{"STUB_FAIL_MATCH=pull"}, "server-update", "1.1.0")
	p.waitFor("Type yes to go on")
	p.send("yes")
	require.Equal(t, 1, p.wait(), p.out.String())
	assert.Equal(t, []string{proxyValidate(dcTagged), dcTagged("pull") + " {OPS_TAG=1.1.0}"}, f.calls())

	// A broken Caddyfile stops before the download.
	p = f.startPTY(t, []string{"STUB_FAIL_MATCH=caddy validate"}, "server-update", "1.1.0")
	p.waitFor("Type yes to go on")
	p.send("yes")
	require.Equal(t, 1, p.wait(), p.out.String())
	assert.Contains(t, p.out.String(), "docker/proxy/Caddyfile is not valid")
	assert.Equal(t, []string{proxyValidate(dcTagged)}, f.calls())

	// Success: the migration, then the tag, then the start, then the proxy's graceful reload. The other lines of
	// docker/.env stay.
	p = f.startPTY(t, nil, "server-update")
	p.waitFor("Version to run (like 1.3.0, or latest): ")
	p.send("latest")
	p.waitFor("Type yes to go on")
	p.send("yes")
	require.Equal(t, 0, p.wait(), p.out.String())
	assert.Equal(t, []string{proxyValidate(dcTagged), dcTagged("pull") + " {OPS_TAG=latest}", dcTagged("run", "--rm", "migrator", "up") + " {OPS_TAG=latest}", dcTagged("up", "-d"),
		proxyAdminProbe, proxyReload, dcTagged("ps")}, f.calls())
	b, err = os.ReadFile(filepath.Join(f.dir, "docker", ".env"))
	require.NoError(t, err)
	assert.Equal(t, "# kept\nOPS_TAG=latest\n", string(b))
	out := p.out.String()
	pull := "-> OPS_TAG=latest docker compose --env-file env/.env --env-file docker/.env -f docker/docker-compose.yml pull"
	migrate := "-> OPS_TAG=latest docker compose --env-file env/.env --env-file docker/.env -f docker/docker-compose.yml run --rm migrator up"
	assert.Less(t, strings.Index(out, "-> git pull --ff-only"), strings.Index(out, pull))
	assert.Less(t, strings.Index(out, migrate), strings.Index(out, "-> set OPS_TAG=latest in docker/.env"))
	assert.Less(t, strings.Index(out, "-> set OPS_TAG=latest in docker/.env"), strings.Index(out, "-> docker compose --env-file env/.env --env-file docker/.env -f docker/docker-compose.yml up -d"))
}

// TestOpsPTY_ServerUpdateProxyReload: server-update applies the pulled Caddyfile with a graceful "caddy reload" in
// the running proxy. A refused reload (a broken file: the proxy keeps the previous one) shows the proxy's own error
// and fails; a proxy whose admin endpoint never answers fails after the bounded wait, without a reload. Neither goes
// on to "ps" as if the update had ended well.
func TestOpsPTY_ServerUpdateProxyReload(t *testing.T) {
	t.Parallel()
	const marker = "Error: adapting config using caddyfile: OPS-MARKER"
	cases := []struct {
		name   string
		env    []string
		msg    []string
		probes int
		reload bool
	}{
		{"a refused reload", []string{"STUB_PRINT_MATCH=caddy reload", "STUB_PRINT=" + marker, "STUB_FAIL_MATCH=caddy reload"},
			[]string{marker, "the proxy refused docker/proxy/Caddyfile (its error is above). It still serves the previous file."}, 1, true},
		{"the proxy never answers", []string{"STUB_FAIL_MATCH=127.0.0.1:2019"},
			[]string{"the proxy did not start in 30 s", "./ops server-logs proxy"}, 30, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newServerFolder(t)
			p := f.startPTY(t, c.env, "server-update", "1.2.3")
			p.waitFor("Type yes to go on")
			p.send("yes")
			// ops's own wait for the proxy is bounded: 30 polls, each at most wget's 2 s plus a 1 s pause (90 s).
			require.Equal(t, 1, p.waitWithin(90*time.Second+loadSafeWait), p.out.String())
			for _, m := range c.msg {
				assert.Contains(t, p.out.String(), m)
			}
			calls := f.calls()
			probes, reloads := 0, 0
			for _, call := range calls {
				switch call {
				case proxyAdminProbe:
					probes++
				case proxyReload:
					reloads++
				}
				assert.NotEqual(t, dcTagged("ps"), call, "a failed reload never ends like a good update")
				assert.NotContains(t, call, "restart", "the proxy is reloaded, never restarted")
			}
			assert.Contains(t, calls, dcTagged("up", "-d"), "the other parts were updated first")
			assert.Equal(t, c.probes, probes, "the admin endpoint is polled until it answers, at most 30 times")
			assert.Equal(t, map[bool]int{true: 1, false: 0}[c.reload], reloads)
		})
	}
}

// TestOpsPTY_RegistryLogin: the token is typed hidden (no echo) and goes to docker on stdin, never as an argument
// and never on the screen; the registry is the one OPS_IMAGE names.
func TestOpsPTY_RegistryLogin(t *testing.T) {
	t.Parallel()
	f := newCodeFolder(t)
	token := "tok_" + randomHex(t)
	login := stub("docker", "login", "registry.example.com", "-u", "someone", "--password-stdin") + " <stdin " + strconv.Itoa(len(token)) + " bytes>"
	p := f.startPTY(t, nil, "registry-login", "someone")
	p.waitFor("Token (hidden): ")
	p.send(token)
	require.Equal(t, 0, p.wait(), p.out.String())
	assert.NotContains(t, p.out.String(), token)
	assert.Equal(t, []string{login}, f.calls())

	p = f.startPTY(t, nil, "registry-login", "someone")
	p.waitFor("Token (hidden): ")
	p.send("")
	require.Equal(t, 4, p.wait())
	assert.Empty(t, f.calls())

	r := f.run(nil, token+"\n", "registry-login", "someone")
	assert.Equal(t, 3, r.code, "a token from a pipe is refused")
	assert.Empty(t, f.calls())

	// On the server the image comes from env/.env too.
	s := newServerFolder(t)
	p = s.startPTY(t, nil, "registry-login", "someone")
	p.waitFor("Token (hidden): ")
	p.send(token)
	require.Equal(t, 0, p.wait(), p.out.String())
	assert.Equal(t, []string{login}, s.calls())
}

// TestOpsPTY_DatabaseNameIsTheWord: a command that can delete a database's data asks for its name; "yes" does not
// do.
func TestOpsPTY_DatabaseNameIsTheWord(t *testing.T) {
	t.Parallel()
	f := newCodeFolder(t)
	p := f.startPTY(t, nil, "migrate-down")
	p.waitFor("DELETES ALL TABLES")
	p.waitFor("Type " + f.dbName + " to go on")
	p.send("yes")
	require.Equal(t, 4, p.wait())
	assert.Empty(t, f.calls())
}
