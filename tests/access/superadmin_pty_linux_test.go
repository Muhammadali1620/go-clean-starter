//go:build linux

package access_test

import (
	"bytes"
	"context"
	"io"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"new_project/internal/modules/access/superadmin"
)

// The first-super-admin command's terminal on a REAL terminal, a pseudo-terminal from /dev/ptmx (the
// pattern of tests/ops/pty_linux_test.go): the password is never echoed, Ctrl-C cancels, and the
// terminal is left as it was.

const saTermWait = 30 * time.Second

func saOpenPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() }) // test cleanup
	fd := int(m.Fd())
	require.NoError(t, unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0), "unlock the slave")
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	require.NoError(t, err)
	s, err := os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|unix.O_NOCTTY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() }) // test cleanup
	return m, s
}

// ptyOutput collects everything the terminal shows (the master side).
type ptyOutput struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (p *ptyOutput) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.b.Write(b)
}

func (p *ptyOutput) String() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.b.String()
}

func (p *ptyOutput) waitFor(t *testing.T, text string) {
	t.Helper()
	deadline := time.Now().Add(saTermWait)
	for !strings.Contains(p.String(), text) {
		require.True(t, time.Now().Before(deadline), "%q never shown; the terminal shows %q", text, p.String())
		time.Sleep(5 * time.Millisecond)
	}
}

func termios(t *testing.T, f *os.File) *unix.Termios {
	t.Helper()
	tio, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	require.NoError(t, err)
	return tio
}

type secretResult struct {
	value string
	err   error
}

// readSecretOnPTY starts ReadSecret on the slave and returns the master's output and the result channel.
func readSecretOnPTY(t *testing.T) (master *os.File, slave *os.File, out *ptyOutput, done chan secretResult) {
	t.Helper()
	master, slave = saOpenPTY(t)
	out = &ptyOutput{}
	go func() { _, _ = io.Copy(out, master) }() // ends when the master closes (test cleanup)
	term, err := superadmin.NewTerminal(slave, slave)
	require.NoError(t, err)
	done = make(chan secretResult, 1)
	go func() {
		v, err := term.ReadSecret("Password (not shown): ")
		done <- secretResult{v, err}
	}()
	out.waitFor(t, "Password (not shown): ")
	return master, slave, out, done
}

func awaitSecret(t *testing.T, done chan secretResult) secretResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(saTermWait):
		t.Fatalf("ReadSecret did not return within %s", saTermWait)
		return secretResult{}
	}
}

// TestSuperAdminTerminal_RefusesANonTerminal: a pipe (or a file) is never a terminal: NewTerminal
// refuses it, and the mode's entry point refuses with one line before it touches the database.
func TestSuperAdminTerminal_RefusesANonTerminal(t *testing.T) {
	t.Parallel()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() }) // test cleanup

	_, err = superadmin.NewTerminal(r, w)
	require.ErrorIs(t, err, superadmin.ErrNotATerminal)

	var buf bytes.Buffer
	// No database: the terminal check comes first, so it is never touched.
	err = superadmin.Main(context.Background(), nil, r, w, log.New(&buf, "", 0))
	require.Error(t, err)
	assert.Equal(t, "create-super-admin refused (not_a_terminal): run it at a terminal: ./ops create-super-admin or ./ops server-create-super-admin\n", buf.String())
}

// TestSuperAdminTerminal_SecretIsNotEchoed: the typed password comes back, never shows on the
// terminal, and the terminal's echo is on again afterwards (its settings are restored).
func TestSuperAdminTerminal_SecretIsNotEchoed(t *testing.T) {
	t.Parallel()
	master, slave, out, done := readSecretOnPTY(t)
	before := termios(t, slave) // read while the prompt waits: raw mode is on
	assert.Zero(t, before.Lflag&unix.ECHO, "echo is off while the password is typed")

	const secret = "SaEchoMarker9"
	// Typed with a mistake fixed by Backspace, then Enter (raw mode: Enter arrives as \r).
	_, err := master.Write([]byte(secret + "Q\x7f\r"))
	require.NoError(t, err)
	r := awaitSecret(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, secret, r.value)

	out.waitFor(t, "Password (not shown): \r\n")
	assert.NotContains(t, out.String(), secret, "the password is never echoed")
	assert.NotContains(t, out.String(), "SaE", "not even its first characters")
	after := termios(t, slave)
	assert.NotZero(t, after.Lflag&unix.ECHO, "echo is on again")
	assert.NotZero(t, after.Lflag&unix.ICANON, "line mode is on again")
	assert.NotZero(t, after.Lflag&unix.ISIG, "Ctrl-C is a signal again")
}

// TestSuperAdminTerminal_CtrlCCancelsAndRestores: Ctrl-C (and Ctrl-D) at the password prompt
// cancel without a value, and the terminal settings are restored.
func TestSuperAdminTerminal_CtrlCCancelsAndRestores(t *testing.T) {
	t.Parallel()
	for _, key := range []struct {
		name  string
		input string
	}{{"Ctrl-C", "partial\x03"}, {"Ctrl-D", "\x04"}} {
		t.Run(key.name, func(t *testing.T) {
			t.Parallel()
			master, slave, out, done := readSecretOnPTY(t)
			_, err := master.Write([]byte(key.input))
			require.NoError(t, err)
			r := awaitSecret(t, done)
			require.ErrorIs(t, r.err, superadmin.ErrCancelled)
			assert.Empty(t, r.value)
			assert.NotContains(t, out.String(), "partial")
			after := termios(t, slave)
			assert.NotZero(t, after.Lflag&unix.ECHO, "echo is on again")
			assert.NotZero(t, after.Lflag&unix.ISIG, "Ctrl-C is a signal again")
		})
	}
}

// TestSuperAdminTerminal_LineThenSecret: a typed line is read without its line ending and echoed as
// usual; the secret prompt that follows on the same terminal gets its own answer (nothing typed is
// buffered away from it), and an over-long line is refused.
func TestSuperAdminTerminal_LineThenSecret(t *testing.T) {
	t.Parallel()
	master, slave := saOpenPTY(t)
	out := &ptyOutput{}
	go func() { _, _ = io.Copy(out, master) }() // ends when the master closes (test cleanup)
	term, err := superadmin.NewTerminal(slave, slave)
	require.NoError(t, err)

	type answer struct {
		line, secret, long string
		errLine, errSec    error
		errLong            error
	}
	done := make(chan answer, 1)
	go func() {
		var a answer
		a.line, a.errLine = term.ReadLine("Login: ")
		a.secret, a.errSec = term.ReadSecret("Password (not shown): ")
		a.long, a.errLong = term.ReadLine("Next: ")
		done <- a
	}()
	out.waitFor(t, "Login: ")
	_, err = master.Write([]byte("+998 90 123-45-67\n"))
	require.NoError(t, err)
	out.waitFor(t, "Password (not shown): ")
	_, err = master.Write([]byte("SaLineMarker\r"))
	require.NoError(t, err)
	out.waitFor(t, "Next: ")
	// Longer than the bound, in pieces under the terminal's own line limit (4096 bytes).
	for i := 0; i < 3; i++ {
		_, err = master.Write([]byte(strings.Repeat("a", 500)))
		require.NoError(t, err)
	}
	_, err = master.Write([]byte("\n"))
	require.NoError(t, err)

	var a answer
	select {
	case a = <-done:
	case <-time.After(saTermWait):
		t.Fatalf("the prompts did not return within %s", saTermWait)
	}
	require.NoError(t, a.errLine)
	assert.Equal(t, "+998 90 123-45-67", a.line)
	require.NoError(t, a.errSec)
	assert.Equal(t, "SaLineMarker", a.secret)
	require.ErrorIs(t, a.errLong, superadmin.ErrAnswerTooLong)
	assert.Contains(t, out.String(), "+998 90 123-45-67", "a line is echoed")
	assert.NotContains(t, out.String(), "SaLineMarker", "the secret is not")
}

// TestSuperAdminTerminal_OverLongSecretIsDrained: a password longer than the bound is refused, and
// the rest of its line is read away: nothing of it is left for the next prompt (or, after the
// command exits, for the shell that started it).
func TestSuperAdminTerminal_OverLongSecretIsDrained(t *testing.T) {
	t.Parallel()
	master, slave := saOpenPTY(t)
	out := &ptyOutput{}
	go func() { _, _ = io.Copy(out, master) }() // ends when the master closes (test cleanup)
	term, err := superadmin.NewTerminal(slave, slave)
	require.NoError(t, err)

	type answer struct {
		errSec error
		next   string
		errNxt error
	}
	done := make(chan answer, 1)
	go func() {
		var a answer
		_, a.errSec = term.ReadSecret("Password (not shown): ")
		a.next, a.errNxt = term.ReadLine("Login: ")
		done <- a
	}()
	out.waitFor(t, "Password (not shown): ")
	_, err = master.Write([]byte(strings.Repeat("p", superadmin.MaxAnswerBytes+200) + "\r"))
	require.NoError(t, err)
	out.waitFor(t, "Login: ")
	_, err = master.Write([]byte("901234567\n"))
	require.NoError(t, err)

	var a answer
	select {
	case a = <-done:
	case <-time.After(saTermWait):
		t.Fatalf("the prompts did not return within %s", saTermWait)
	}
	require.ErrorIs(t, a.errSec, superadmin.ErrAnswerTooLong)
	require.NoError(t, a.errNxt)
	assert.Equal(t, "901234567", a.next, "the next prompt gets only its own answer")
	assert.NotContains(t, out.String(), "ppp", "the over-long password is not echoed either")
	assert.NotZero(t, termios(t, slave).Lflag&unix.ECHO, "echo is on again")
}
