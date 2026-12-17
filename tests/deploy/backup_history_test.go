package deploy_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/modules/backups"
)

// The backups module: status() of docker/backup/backup.sh is called by both backup services (the dump and the
// copy), and two writers of one kind can meet (a manual "now" beside the loop). Every status file goes through a
// temp file of the writer's own; the history's append and trim run under $STATE/history.lock with a bounded wait.
// These host tests run the real script under dash through a harness that sources it (its redact mode with no
// input does nothing), so the script has no test switch; the docker tests (tag dockerimage) run the same harness in
// the real images, whose busybox flock has no -w. This file goes with the module (MODULARITY.md).

// historyHarness writes HIST_N status lines of kind HIST_KIND, each marked by its writer's file name HIST_FILE
// and its number (try=<i>/<HIST_N>), into $HIST_DATA/status, the history lock in $HIST_DATA/state. With
// HIST_READY set, it first marks itself ready ($HIST_DATA/$HIST_READY) and waits for $HIST_DATA/go, so writers
// started one after the other (a container takes a while to start) write at the same time.
const historyHarness = `set -- redact
. "$HIST_SCRIPT" </dev/null
STATE=$HIST_DATA/state
STATUS=$HIST_DATA/status
[ -n "${HIST_NO_STATE-}" ] || mkdir -p "$STATE"
if [ -n "${HIST_READY-}" ]; then
	: >"$HIST_DATA/$HIST_READY"
	while [ ! -e "$HIST_DATA/go" ]; do sleep 0.01; done
fi
i=1
while [ "$i" -le "$HIST_N" ]; do
	status "$HIST_KIND" "OK step=check class=- try=$i/$HIST_N file=$HIST_FILE"
	i=$((i + 1))
done
`

// historyWritersN: lines per writer. Two writers write 600 lines, so the trim runs on about 500 calls while both
// write (at 150 each, a check without the lock still passed one run in ten).
const historyWritersN = 300

// historyWriter is one concurrent caller of status(): its kind and its marker (a dump name of its own).
type historyWriter struct {
	kind backups.Kind
	file string
}

func (w historyWriter) env(n int) []string {
	return []string{"HIST_KIND=" + string(w.kind), "HIST_FILE=" + w.file, "HIST_N=" + strconv.Itoa(n)}
}

func (w historyWriter) finalLineSuffix(n int) string {
	return fmt.Sprintf(" %s OK step=check class=- try=%d/%d file=%s", w.kind, n, n, w.file)
}

// historyWriterCases: the two services at once, and two writers of one kind.
var historyWriterCases = []struct {
	name    string
	writers []historyWriter
}{
	{"two kinds", []historyWriter{{backups.KindDump, "db-20261216T000001Z.dump"}, {backups.KindCopy, "db-20261216T000002Z.dump"}}},
	{"same kind", []historyWriter{{backups.KindDump, "db-20261216T000001Z.dump"}, {backups.KindDump, "db-20261216T000002Z.dump"}}},
}

// historyRun is what one writer process left: its exit code, stdout and stderr.
type historyRun struct {
	code           int
	stdout, stderr string
}

// hostHistoryRig runs the harness on the host under dash, with a PATH wrapper around mv that records every
// rename's source (the temp file names).
type hostHistoryRig struct {
	t       *testing.T
	data    string // HIST_DATA
	harness string
	bin     string
	mvLog   string
}

func newHostHistoryRig(t *testing.T) *hostHistoryRig {
	t.Helper()
	base := t.TempDir()
	r := &hostHistoryRig{t: t, data: filepath.Join(base, "backups"), harness: filepath.Join(base, "history.sh"),
		bin: filepath.Join(base, "bin"), mvLog: filepath.Join(base, "mv.log")}
	require.NoError(t, os.MkdirAll(r.data, 0o755))
	require.NoError(t, os.MkdirAll(r.bin, 0o755))
	require.NoError(t, os.WriteFile(r.harness, []byte(historyHarness), 0o644))
	realMv, err := exec.LookPath("mv")
	require.NoError(t, err)
	wrapper := "#!/bin/sh\nprintf '%s\\n' \"$1\" >>\"$HIST_MV_LOG\"\nexec " + realMv + " \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(r.bin, "mv"), []byte(wrapper), 0o755))
	return r
}

func (r *hostHistoryRig) command(env []string) *exec.Cmd {
	cmd := exec.Command("dash", r.harness)
	cmd.Env = append([]string{"PATH=" + r.bin + string(os.PathListSeparator) + os.Getenv("PATH"), "LANG=C",
		"HIST_SCRIPT=" + backupScript(r.t), "HIST_DATA=" + r.data, "HIST_MV_LOG=" + r.mvLog}, env...)
	return cmd
}

func finishHistoryRun(t *testing.T, err error, stdout, stderr *bytes.Buffer) historyRun {
	t.Helper()
	run := historyRun{stdout: stdout.String(), stderr: stderr.String()}
	if err != nil {
		var ee *exec.ExitError
		require.ErrorAs(t, err, &ee, "%s", stderr)
		run.code = ee.ExitCode()
	}
	return run
}

// run runs one writer to its end.
func (r *hostHistoryRig) run(env ...string) historyRun {
	r.t.Helper()
	cmd := r.command(env)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	return finishHistoryRun(r.t, cmd.Run(), &stdout, &stderr)
}

// runWritersConcurrently starts every writer (start gets its index and environment), lets them all go at once
// when each is ready, and waits for all; meanwhile it polls the kind files (see pollKindFiles). data is the
// host side of HIST_DATA.
func runWritersConcurrently(t *testing.T, data string, writers []historyWriter, start func(i int, env []string) (wait func() historyRun)) ([]historyRun, []string) {
	t.Helper()
	// Whatever happens below, the writers already started end (none waits for go forever).
	t.Cleanup(func() { _ = os.WriteFile(filepath.Join(data, "go"), nil, 0o644) }) // test cleanup
	waits := make([]func() historyRun, len(writers))
	ready := make([]string, len(writers))
	for i, w := range writers {
		ready[i] = fmt.Sprintf("ready-%d", i)
		waits[i] = start(i, append(w.env(historyWritersN), "HIST_READY="+ready[i]))
	}
	deadline := time.Now().Add(2 * time.Minute) // a container start on a loaded machine
	allReady := false
	for !allReady && time.Now().Before(deadline) {
		allReady = true
		for _, f := range ready {
			if _, err := os.Stat(filepath.Join(data, f)); err != nil {
				allReady = false
			}
		}
		if !allReady {
			time.Sleep(10 * time.Millisecond) // polling the writers' ready files
		}
	}
	// Let them go even when one never got ready: the others then end instead of waiting forever.
	require.NoError(t, os.WriteFile(filepath.Join(data, "go"), nil, 0o644))
	stop := make(chan struct{})
	pollDone := make(chan []string)
	go func() { pollDone <- pollKindFiles(filepath.Join(data, "status"), writers, stop) }()
	runs := make([]historyRun, len(writers))
	for i, wait := range waits {
		runs[i] = wait()
	}
	close(stop)
	bad := <-pollDone
	require.True(t, allReady, "every writer got ready")
	return runs, bad
}

// pollKindFiles reads the kind files until stop and returns every read that was not exactly one well-formed
// status line of the kind (a file not written yet is fine): a reader must never see a half-written or doubled
// kind file.
func pollKindFiles(statusDir string, writers []historyWriter, stop <-chan struct{}) []string {
	kinds := map[backups.Kind]bool{}
	for _, w := range writers {
		kinds[w.kind] = true
	}
	var bad []string
	for {
		select {
		case <-stop:
			return bad
		default:
		}
		for k := range kinds {
			b, err := os.ReadFile(filepath.Join(statusDir, string(k)))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				bad = append(bad, fmt.Sprintf("%s: %v", k, err))
				continue
			}
			if msg := checkKindFile(k, string(b)); msg != "" && len(bad) < 20 {
				bad = append(bad, msg)
			}
		}
		time.Sleep(time.Millisecond) // polling another process's renames
	}
}

// checkKindFile returns "" when s is exactly one status line of kind k (with its newline) that the app's parser
// (internal/modules/backups) accepts.
func checkKindFile(k backups.Kind, s string) string {
	line, ok := strings.CutSuffix(s, "\n")
	if !ok || strings.Contains(line, "\n") {
		return fmt.Sprintf("%s: not exactly one line: %q", k, s)
	}
	parsed, err := backups.ParseStatusLine(line)
	if err != nil || parsed.Kind != k {
		return fmt.Sprintf("%s: not a %s status line (%v): %q", k, k, err, line)
	}
	return ""
}

var historyTestLineRe = regexp.MustCompile(`^\S+ (dump|copy) OK step=check class=- try=([0-9]+)/([0-9]+) file=(\S+)$`)

// assertHistoryAfterWriters checks the status folder after the writers ended: history holds
// exactly the newest 200 lines, each one parses, and each writer's lines in it are its newest ones without a
// gap, every line belonging to a writer (no line lost among the newest 200); each kind file is one well-formed line, the final line of one of its
// writers; only the kind files and history are left in the status folder (no temp file) and only the lock in
// the state folder.
func assertHistoryAfterWriters(t *testing.T, data string, writers []historyWriter, n int, runs []historyRun, pollBad []string) {
	t.Helper()
	for i, run := range runs {
		assert.Equal(t, 0, run.code, "writer %d: %s", i, run.stderr)
		assert.Empty(t, run.stderr, "writer %d wrote errors", i)
		assert.Len(t, lines(run.stdout), n, "writer %d: status prints every line", i)
	}
	assert.Empty(t, pollBad, "a reader saw a kind file that is not one well-formed line")

	b, err := os.ReadFile(filepath.Join(data, "status", "history"))
	require.NoError(t, err)
	hist := lines(string(b))
	require.Len(t, hist, 200, "history keeps the newest 200 lines")
	seqs := map[string][]int{}
	for i, l := range hist {
		_, err := backups.ParseStatusLine(l)
		require.NoError(t, err, "history line %d: %q", i+1, l)
		m := historyTestLineRe.FindStringSubmatch(l)
		require.NotNil(t, m, "history line %d: %q", i+1, l)
		require.Equal(t, strconv.Itoa(n), m[3], l)
		seq, err := strconv.Atoi(m[2])
		require.NoError(t, err)
		key := m[1] + " " + m[4]
		seqs[key] = append(seqs[key], seq)
	}
	// A writer that finished more than 200 lines before the others legitimately has no line left (the history
	// lock is not fair: busybox's calls are so short that one writer can run ahead while the other sleeps between
	// its flock -n tries); a present writer has its newest lines, ending at its last one, without a gap.
	total := 0
	for _, w := range writers {
		got := seqs[string(w.kind)+" "+w.file]
		if len(got) == 0 {
			continue
		}
		want := make([]int, 0, len(got))
		for s := n - len(got) + 1; s <= n; s++ {
			want = append(want, s)
		}
		assert.Equal(t, want, got, "%+v: its newest lines, in order, none lost", w)
		total += len(got)
	}
	assert.Equal(t, 200, total, "every history line belongs to a writer")

	finals := map[backups.Kind][]string{}
	for _, w := range writers {
		finals[w.kind] = append(finals[w.kind], w.finalLineSuffix(n))
	}
	want := []string{"history"}
	for k, suffixes := range finals {
		want = append(want, string(k))
		b, err := os.ReadFile(filepath.Join(data, "status", string(k)))
		require.NoError(t, err)
		assert.Empty(t, checkKindFile(k, string(b)))
		line := strings.TrimSuffix(string(b), "\n")
		matched := false
		for _, s := range suffixes {
			matched = matched || strings.HasSuffix(line, s)
		}
		assert.True(t, matched, "%s holds the final line of one of its writers: %q", k, line)
	}
	sort.Strings(want)
	assert.Equal(t, want, dirNames(t, filepath.Join(data, "status")), "no temp file is left in the status folder")
	assert.Equal(t, []string{"history.lock"}, dirNames(t, filepath.Join(data, "state")), "the lock lives in the state folder")
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

var historyTempNameRe = regexp.MustCompile(`^\.(history|dump|copy)\.[A-Za-z0-9]{6}$`)

// TestBackupScript_HistoryConcurrentWriters: two writers at once, of two kinds and of one
// kind, 300 lines each. Every status file is replaced through a temp file of the writer's own (mktemp, never the
// old shared .history.new / .<kind>.new, which only these recorded names show once the history lock serializes
// the trims), and the history loses no line among its newest 200.
func TestBackupScript_HistoryConcurrentWriters(t *testing.T) {
	t.Parallel()
	for _, c := range historyWriterCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newHostHistoryRig(t)
			runs, pollBad := runWritersConcurrently(t, r.data, c.writers, func(_ int, env []string) func() historyRun {
				cmd := r.command(env)
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				require.NoError(t, cmd.Start())
				return func() historyRun { return finishHistoryRun(t, cmd.Wait(), &stdout, &stderr) }
			})
			assertHistoryAfterWriters(t, r.data, c.writers, historyWritersN, runs, pollBad)

			b, err := os.ReadFile(r.mvLog)
			require.NoError(t, err)
			seen := map[string]bool{}
			kindRenames := 0
			for _, src := range lines(string(b)) {
				assert.Equal(t, filepath.Join(r.data, "status"), filepath.Dir(src), "a temp file outside the status folder: %s", src)
				name := filepath.Base(src)
				assert.Regexp(t, historyTempNameRe, name, "a rename not from a temp file of the writer's own")
				assert.False(t, seen[src], "a temp name used twice: %s", src)
				seen[src] = true
				if !strings.HasPrefix(name, ".history.") {
					kindRenames++
				}
			}
			assert.Equal(t, len(c.writers)*historyWritersN, kindRenames, "one kind file rename per call")
			assert.Greater(t, len(seen)-kindRenames, 50, "the trim ran many times while both wrote")
		})
	}
}

// TestBackupScript_HistoryLockBound: a held history lock never blocks a backup. status returns after the bounded
// wait (100 tries of flock -n, 0.1 s apart), exit 0, the kind file holds the new line, the history is unchanged,
// and stderr has exactly one line saying so (no value): the line of the bounded wait's end (exit 3), so the test
// needs no clock. Once the lock is free the next line goes in. Without the state
// folder (the lock cannot be opened) the kind file is still written and the line says the history could not be
// written.
func TestBackupScript_HistoryLockBound(t *testing.T) {
	t.Parallel()
	r := newHostHistoryRig(t)
	first := historyWriter{backups.KindDump, "db-20261216T000001Z.dump"}
	run := r.run(first.env(3)...)
	require.Equal(t, 0, run.code, run.stderr)
	histPath := filepath.Join(r.data, "status", "history")
	before, err := os.ReadFile(histPath)
	require.NoError(t, err)
	require.Len(t, lines(string(before)), 3)

	f, err := os.OpenFile(filepath.Join(r.data, "state", "history.lock"), os.O_RDWR|os.O_CREATE, 0o644)
	require.NoError(t, err)
	require.NoError(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX)) // another writer holds the history
	blocked := historyWriter{backups.KindDump, "db-20261216T000009Z.dump"}
	run = r.run(blocked.env(1)...)
	assert.Equal(t, 0, run.code, "the exit code is unchanged for the callers")
	assert.Equal(t, "backup: the status history stayed locked for 10 s: this dump line is only in status/dump\n", run.stderr)
	require.Len(t, lines(run.stdout), 1)
	assert.True(t, strings.HasSuffix(lines(run.stdout)[0], blocked.finalLineSuffix(1)), run.stdout)
	kind, err := os.ReadFile(filepath.Join(r.data, "status", "dump"))
	require.NoError(t, err)
	assert.Equal(t, run.stdout, string(kind), "the kind file holds the new line")
	after, err := os.ReadFile(histPath)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "the history is unchanged")
	require.NoError(t, f.Close()) // the lock is free again

	next := historyWriter{backups.KindCopy, "db-20261216T000010Z.dump"}
	run = r.run(next.env(1)...)
	require.Equal(t, 0, run.code, run.stderr)
	assert.Empty(t, run.stderr)
	after, err = os.ReadFile(histPath)
	require.NoError(t, err)
	assert.Equal(t, string(before)+run.stdout, string(after), "the next line goes in")

	// No state folder: the lock file cannot be opened.
	r2 := newHostHistoryRig(t)
	run = r2.run(append(first.env(1), "HIST_NO_STATE=1")...)
	assert.Equal(t, 0, run.code)
	assert.Contains(t, run.stderr, "backup: the status history could not be written: this dump line is only in status/dump\n")
	kind, err = os.ReadFile(filepath.Join(r2.data, "status", "dump"))
	require.NoError(t, err)
	assert.Equal(t, run.stdout, string(kind))
	_, err = os.Stat(filepath.Join(r2.data, "status", "history"))
	assert.True(t, os.IsNotExist(err), "nothing went into the history")
}

// TestBackupScript_FlockBusyboxOptions: the backup services run busybox's flock (BusyBox 1.38 in both pinned
// images), which knows only -s, -x, -u and -n: no -w (a bounded wait is a flock -n loop). Every flock of the
// script uses only those.
func TestBackupScript_FlockBusyboxOptions(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(backupScript(t))
	require.NoError(t, err)
	optRe := regexp.MustCompile(`\bflock((?:\s+-\S+)*)`)
	n := 0
	for i, l := range strings.Split(string(b), "\n") {
		code := strings.TrimSpace(l)
		if strings.HasPrefix(code, "#") {
			continue
		}
		for _, m := range optRe.FindAllStringSubmatch(code, -1) {
			n++
			for _, opt := range strings.Fields(m[1]) {
				assert.Contains(t, []string{"-n", "-u", "-s", "-x"}, opt, "line %d: %s", i+1, code)
			}
		}
	}
	assert.GreaterOrEqual(t, n, 3, "the /backup lock, copy.lock and the history lock")
}
