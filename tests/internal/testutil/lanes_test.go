package testutil_test

import (
	"bufio"
	"bytes"
	"context"
	"flag"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"new_project/tests/internal/testutil"
)

// envLanesHelper names the directory TestLanesHelper_Busy records into; without it the helper does nothing.
const envLanesHelper = "APP_TEST_LANES_HELPER_DIR"

// TestLanesHelper_Busy is run as a separate process by the lane tests below. It records the -test.parallel
// it got, then runs 12 parallel tests that each record their start and end.
func TestLanesHelper_Busy(t *testing.T) {
	dir := os.Getenv(envLanesHelper)
	if dir == "" {
		return // only meaningful as the child process of a lane test
	}
	f, err := os.OpenFile(filepath.Join(dir, strconv.Itoa(os.Getpid())+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	defer f.Close()
	var mu sync.Mutex
	record := func(kind string, v int64) {
		mu.Lock()
		defer mu.Unlock()
		_, err := fmt.Fprintf(f, "%s %d\n", kind, v)
		require.NoError(t, err)
	}
	parallel, err := strconv.Atoi(flag.Lookup("test.parallel").Value.String())
	require.NoError(t, err)
	record("P", int64(parallel))

	t.Run("group", func(t *testing.T) {
		for i := range 12 {
			t.Run(strconv.Itoa(i), func(t *testing.T) {
				t.Parallel()
				record("S", time.Now().UnixNano())
				time.Sleep(150 * time.Millisecond)
				record("E", time.Now().UnixNano())
			})
		}
	})
}

type laneRun struct {
	parallel   int
	events     []laneEvent
	start, end int64
}

type laneEvent struct {
	at    int64
	delta int
}

// runLaneHelpers starts n helper processes of this test binary at once with the given lane environment and
// returns what each recorded.
func runLaneHelpers(t *testing.T, n int, env ...string) []laneRun {
	t.Helper()
	dir := t.TempDir()
	class := strconv.Itoa(10_000_000 + rand.IntN(2_000_000_000))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var wg sync.WaitGroup
	outs := make([][]byte, n)
	errs := make([]error, n)
	for i := range n {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLanesHelper_Busy$", "-test.count=1")
		cmd.Env = append(os.Environ(), append([]string{envLanesHelper + "=" + dir, "APP_TEST_LANES_CLASS=" + class}, env...)...)
		wg.Add(1)
		go func() {
			defer wg.Done()
			outs[i], errs[i] = cmd.CombinedOutput()
		}()
	}
	wg.Wait()
	for i := range n {
		require.NoError(t, errs[i], "helper %d:\n%s", i, outs[i])
	}

	files, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Len(t, files, n, "every helper ran")
	runs := make([]laneRun, 0, n)
	for _, name := range files {
		f, err := os.Open(name)
		require.NoError(t, err)
		var r laneRun
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			kind, val, ok := strings.Cut(sc.Text(), " ")
			require.True(t, ok)
			v, err := strconv.ParseInt(val, 10, 64)
			require.NoError(t, err)
			switch kind {
			case "P":
				r.parallel = int(v)
			case "S":
				r.events = append(r.events, laneEvent{v, +1})
				if r.start == 0 || v < r.start {
					r.start = v
				}
			case "E":
				r.events = append(r.events, laneEvent{v, -1})
				r.end = max(r.end, v)
			}
		}
		require.NoError(t, sc.Err())
		require.NoError(t, f.Close())
		require.Len(t, r.events, 24, "12 tests started and ended in %s", name)
		runs = append(runs, r)
	}
	return runs
}

// peakRunning is the most tests running at once over the given events.
func peakRunning(events []laneEvent) int {
	sorted := append([]laneEvent(nil), events...)
	// An end at the same instant as a start is counted first.
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].at != sorted[j].at {
			return sorted[i].at < sorted[j].at
		}
		return sorted[i].delta < sorted[j].delta
	})
	peak, cur := 0, 0
	for _, e := range sorted {
		cur += e.delta
		peak = max(peak, cur)
	}
	return peak
}

// Two test processes started together never run more tests at once than the machine-wide bound.
func TestLanes_TwoProcessesNeverExceedBound(t *testing.T) {
	t.Parallel()
	runs := runLaneHelpers(t, 2, "APP_TEST_LANES=4", "APP_TEST_LANES_SHARE=2")

	var all []laneEvent
	for _, r := range runs {
		assert.Equal(t, 2, r.parallel, "each process runs at most its share")
		assert.LessOrEqual(t, peakRunning(r.events), 2)
		all = append(all, r.events...)
	}
	assert.LessOrEqual(t, peakRunning(all), 4, "never more running tests than APP_TEST_LANES across both processes")
}

// A share is all or nothing: with 4 lanes and a share of 3 the second process waits for a whole share
// instead of starting with the one free lane.
func TestLanes_ShareIsAllOrNothing(t *testing.T) {
	t.Parallel()
	runs := runLaneHelpers(t, 2, "APP_TEST_LANES=4", "APP_TEST_LANES_SHARE=3")
	require.Len(t, runs, 2)
	for _, r := range runs {
		assert.Equal(t, 3, r.parallel, "never fewer lanes than the share")
	}
	first, second := runs[0], runs[1]
	if second.start < first.start {
		first, second = second, first
	}
	assert.GreaterOrEqual(t, second.start, first.end, "the second process starts only after the first freed its share")
}

// freePort returns a loopback port nothing listens on.
func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	require.NoError(t, l.Close())
	return port
}

// runHarnessOnly starts this test binary with no test selected, so only Main runs.
func runHarnessOnly(t *testing.T, env ...string) (string, int, time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), env...)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	code := 0
	if exitErr, ok := err.(*exec.ExitError); ok {
		code = exitErr.ExitCode()
	} else {
		require.NoError(t, err, "%s", out)
	}
	return string(out), code, time.Since(start)
}

// harnessLines returns the output lines the harness printed.
func harnessLines(out string) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "testutil:") {
			lines = append(lines, l)
		}
	}
	return lines
}

// A missing test server fails the process at once with one line that says how to start it; there is no
// fallback to another server.
func TestHarness_MissingServerFailsWithOneLine(t *testing.T) {
	t.Parallel()
	port := freePort(t)
	out, code, took := runHarnessOnly(t, "APP_TEST_DB_HOST=localhost", "APP_TEST_DB_PORT="+port)
	assert.Equal(t, 1, code, out)
	assert.Less(t, took, 30*time.Second)
	lines := harnessLines(out)
	require.Len(t, lines, 1, out)
	assert.Contains(t, lines[0], "the test PostgreSQL at localhost:"+port+" is not reachable")
	assert.Contains(t, lines[0], "docker compose -f docker/docker-compose.local.yml up -d postgres-test")
	assert.NotContains(t, out, "5443")
}

// The dev server's port is refused before any connection unless APP_TEST_ALLOW_DEV_SERVER=1.
func TestHarness_RefusesDevServer(t *testing.T) {
	t.Parallel()
	out, code, _ := runHarnessOnly(t, "APP_TEST_DB_HOST=localhost", "APP_TEST_DB_PORT=5443", "APP_TEST_ALLOW_DEV_SERVER=")
	assert.Equal(t, 1, code, out)
	lines := harnessLines(out)
	require.Len(t, lines, 1, out)
	assert.Contains(t, lines[0], "refusing to run tests against the dev server (port 5443)")
	assert.Contains(t, lines[0], "APP_TEST_ALLOW_DEV_SERVER=1")
}

// The lane wait: a waiter fails only when the queue makes no progress, or at the cap. The tests below run
// real holder and waiter processes of this test binary on a private lane class, with test-sized bounds through
// APP_TEST_LANES_STALL / APP_TEST_LANES_CAP. Each proves its reason by the message; time bounds only catch a hang.

// The environment of TestLanesHelper_Hold: the directory of its marker files, its name, and whether it keeps
// creating and dropping test databases while it holds its lanes.
const (
	envLanesHoldDir  = "APP_TEST_LANES_HOLD_DIR"
	envLanesHoldName = "APP_TEST_LANES_HOLD_NAME"
	envLanesHoldDBs  = "APP_TEST_LANES_HOLD_DBS"
)

// laneHangGuard is added to a wait's own bound to catch a hang; it never decides a result.
const laneHangGuard = 30 * time.Second

// TestLanesHelper_Hold is run as a separate process by the lane wait tests. Main has taken its share; it writes
// <name>.held and holds the share until <name>.release exists (at most 2 minutes). With APP_TEST_LANES_HOLD_DBS=1 it
// creates and drops one test database after another meanwhile, the first (with the template) before .held.
func TestLanesHelper_Hold(t *testing.T) {
	dir := os.Getenv(envLanesHoldDir)
	if dir == "" {
		return // only meaningful as the child process of a lane test
	}
	name := os.Getenv(envLanesHoldName)
	dbs := os.Getenv(envLanesHoldDBs) == "1"
	cycle := func(i int) {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			testutil.NewTestDB(t)
			time.Sleep(200 * time.Millisecond) // pacing: the database lives for a few of the waiter's polls
		})
	}
	if dbs {
		cycle(0) // the template's migration is no name change: it is done before the waiter starts
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, name+".held"), nil, 0o600))
	deadline := time.Now().Add(2 * time.Minute)
	for i := 1; time.Now().Before(deadline); i++ {
		if _, err := os.Stat(filepath.Join(dir, name+".release")); err == nil {
			return
		}
		if dbs {
			cycle(i)
		} else {
			time.Sleep(10 * time.Millisecond)
		}
	}
	t.Fatal("never released")
}

// laneProc is a running helper process of this test binary.
type laneProc struct {
	cmd    *exec.Cmd
	out    bytes.Buffer
	done   chan struct{}
	err    error
	cancel context.CancelFunc
}

// startLaneProc starts the process; at the test's end stop (if any) runs, then the cleanup waits for the exit.
func startLaneProc(t *testing.T, guard time.Duration, run string, env []string, stop func(), args ...string) *laneProc {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), guard)
	p := &laneProc{done: make(chan struct{}), cancel: cancel}
	p.cmd = exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=" + run, "-test.count=1"}, args...)...)
	p.cmd.Env = append(os.Environ(), env...)
	p.cmd.Stdout = &p.out
	p.cmd.Stderr = &p.out
	if err := p.cmd.Start(); err != nil {
		cancel()
		require.NoError(t, err)
	}
	go func() {
		defer close(p.done)
		p.err = p.cmd.Wait()
	}()
	t.Cleanup(func() {
		if stop != nil {
			stop()
			<-p.done
			// A holder must end cleanly; a failed one (e.g. its NewTestDB) would explain a misleading result.
			if p.err != nil {
				t.Errorf("holder process failed: %v\n%s", p.err, p.out.String())
			}
		}
		<-p.done
		cancel()
	})
	return p
}

// wait returns the process's output and exit code; a process killed by its hang guard fails the test.
func (p *laneProc) wait(t *testing.T) (string, int) {
	t.Helper()
	<-p.done
	out := p.out.String()
	if p.err == nil {
		return out, 0
	}
	exitErr, ok := p.err.(*exec.ExitError)
	require.True(t, ok, "%v\n%s", p.err, out)
	require.True(t, exitErr.Exited(), "killed (hang guard?): %v\n%s", p.err, out)
	return out, exitErr.ExitCode()
}

// laneLab is one private lane class with its holders and waiters.
type laneLab struct {
	t       *testing.T
	dir     string
	class   string
	total   int
	holders map[string]*laneProc
}

func newLaneLab(t *testing.T, total int) *laneLab {
	return &laneLab{t: t, dir: t.TempDir(), class: strconv.Itoa(10_000_000 + rand.IntN(2_000_000_000)), total: total,
		holders: map[string]*laneProc{}}
}

func (lab *laneLab) env(share int, extra ...string) []string {
	return append([]string{"APP_TEST_LANES_CLASS=" + lab.class, "APP_TEST_LANES=" + strconv.Itoa(lab.total),
		"APP_TEST_LANES_SHARE=" + strconv.Itoa(share)}, extra...)
}

// hold starts a holder of one lane; dbs makes it create and drop test databases while it holds.
func (lab *laneLab) hold(name string, dbs bool) {
	dbsFlag := "0"
	if dbs {
		dbsFlag = "1"
	}
	lab.holders[name] = startLaneProc(lab.t, 3*time.Minute, "^TestLanesHelper_Hold$", lab.env(1,
		envLanesHoldDir+"="+lab.dir, envLanesHoldName+"="+name, envLanesHoldDBs+"="+dbsFlag), func() { lab.release(name) })
}

// waitHeld waits until the holder holds its lane (it wrote its marker).
func (lab *laneLab) waitHeld(name string) {
	lab.t.Helper()
	path := filepath.Join(lab.dir, name+".held")
	deadline := time.Now().Add(laneHangGuard)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-lab.holders[name].done:
			lab.t.Fatalf("holder %s ended before holding:\n%s", name, lab.holders[name].out.String())
		default:
		}
		require.True(lab.t, time.Now().Before(deadline), "holder %s never held its lane", name)
		time.Sleep(10 * time.Millisecond)
	}
}

func (lab *laneLab) release(name string) {
	if err := os.WriteFile(filepath.Join(lab.dir, name+".release"), nil, 0o600); err != nil {
		lab.t.Errorf("release %s: %v", name, err)
	}
}

// waiter starts a process that only takes its share (no test runs) with the given stall bound and cap.
func (lab *laneLab) waiter(share int, stall, capBound time.Duration) *laneProc {
	return startLaneProc(lab.t, capBound+laneHangGuard, "^$", lab.env(share, "APP_TEST_LANES_STALL="+stall.String(),
		"APP_TEST_LANES_CAP="+capBound.String(), "APP_TEST_HARNESS_TIMING=1"), nil)
}

// waitGate waits until the waiter process holds the gate of the lab's class, i.e. it waits for lanes. db is
// opened before the waiter starts, so its creation never eats into the waiter's stall bound.
func (lab *laneLab) waitGate(db *bun.DB, w *laneProc) {
	lab.t.Helper()
	app := fmt.Sprintf("app_test lanes pid=%d %%", w.cmd.Process.Pid)
	deadline := time.Now().Add(laneHangGuard)
	for {
		var holds bool
		require.NoError(lab.t, db.NewRaw(`SELECT EXISTS (SELECT 1 FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
			WHERE l.locktype = 'advisory' AND l.classid = ?::oid AND l.objid = 0 AND l.objsubid = 2 AND l.granted
				AND a.application_name LIKE ?)`, lab.class, app).Scan(context.Background(), &holds))
		if holds {
			return
		}
		require.True(lab.t, time.Now().Before(deadline), "the waiter never held the gate")
		time.Sleep(20 * time.Millisecond)
	}
}

// waitedMs reads the wait the harness logged for the process (APP_TEST_HARNESS_TIMING=1).
func waitedMs(t *testing.T, out string) time.Duration {
	t.Helper()
	for _, l := range harnessLines(out) {
		if _, v, ok := strings.Cut(l, "waited_ms="); ok && strings.Contains(l, "harness lanes ") {
			ms, err := strconv.Atoi(strings.TrimSpace(v))
			require.NoError(t, err, l)
			return time.Duration(ms) * time.Millisecond
		}
	}
	t.Fatalf("no lane wait logged:\n%s", out)
	return 0
}

// laneFailure returns the one harness line of a waiter that gave up.
func laneFailure(t *testing.T, out string) string {
	t.Helper()
	for _, l := range harnessLines(out) {
		if strings.HasPrefix(l, "testutil: lanes: no ") {
			return l
		}
	}
	t.Fatalf("no lane failure line:\n%s", out)
	return ""
}

// A waiter behind holders that keep releasing their lanes, one per second, waits well past the stall bound and
// gets its share: a long queue that moves is not a stall.
func TestLanes_WaiterWaitsPastStallWhileLanesMove(t *testing.T) {
	t.Parallel()
	const holders = 8
	const stall = 4 * time.Second
	lab := newLaneLab(t, holders)
	names := make([]string, holders)
	for i := range holders {
		names[i] = "h" + strconv.Itoa(i)
		lab.hold(names[i], false)
	}
	for _, n := range names {
		lab.waitHeld(n)
	}
	db := testutil.NewTestDB(t).DB
	w := lab.waiter(holders, stall, time.Minute)
	lab.waitGate(db, w)
	for _, n := range names {
		time.Sleep(time.Second) // pacing of the releases, a quarter of the stall bound
		lab.release(n)
	}
	out, code := w.wait(t)
	require.Equal(t, 0, code, out)
	assert.GreaterOrEqual(t, waitedMs(t, out), 2*stall, "the waiter waited past the stall bound while lanes moved")
}

// A holder that never releases its lane and does nothing else stops the queue: both waiters (one at the gate,
// one at the share, whose own polls lock the free lane) fail on the stall bound, not the cap, and name it.
func TestLanes_StuckHolderFailsAfterStall(t *testing.T) {
	t.Parallel()
	const stall = 4 * time.Second
	const capBound = 20 * time.Second
	lab := newLaneLab(t, 2)
	lab.hold("stuck", false)
	lab.waitHeld("stuck")
	holder := fmt.Sprintf("(app_test lanes pid=%d pkg=tests/internal/testutil)", lab.holders["stuck"].cmd.Process.Pid)

	w1 := lab.waiter(2, stall, capBound)
	w2 := lab.waiter(2, stall, capBound)
	for i, w := range []*laneProc{w1, w2} {
		out, code := w.wait(t)
		require.Equal(t, 1, code, "waiter %d:\n%s", i, out)
		line := laneFailure(t, out)
		assert.Contains(t, line, "within 4s without a lane change", "waiter %d", i)
		assert.NotContains(t, line, "within the cap", "waiter %d", i)
		assert.Contains(t, line, "lane 1: pid ", "waiter %d", i)
		assert.Contains(t, line, holder, "waiter %d names the stuck holder", i)
	}
}

// The database part of progress: a holder that keeps creating and dropping its test databases but never
// releases its lane keeps the waiter waiting past the stall bound until the cap; the same holder idle makes the
// stall bound fire.
func TestLanes_DatabaseChangesAreProgress(t *testing.T) {
	t.Parallel()
	const stall = 4 * time.Second
	const capBound = 12 * time.Second
	for _, c := range []struct {
		name string
		dbs  bool
		want string
		not  string
	}{
		{"churning", true, "no 2 free lanes of 2 within the cap 12s (last lane change ", "without a lane change"},
		{"idle", false, "no 2 free lanes of 2 within 4s without a lane change", "within the cap"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			lab := newLaneLab(t, 2)
			lab.hold("holder", c.dbs)
			lab.waitHeld("holder")
			out, code := lab.waiter(2, stall, capBound).wait(t)
			require.Equal(t, 1, code, out)
			line := laneFailure(t, out)
			assert.Contains(t, line, c.want)
			assert.NotContains(t, line, c.not)
			assert.Contains(t, line, fmt.Sprintf("(app_test lanes pid=%d pkg=tests/internal/testutil)",
				lab.holders["holder"].cmd.Process.Pid), "the holder is named")
		})
	}
}

// the gate's lane starvation: a waiter behind two long holders that keep making progress (they create and
// drop their test databases) waits past the cap the binary's own -test.timeout would give, and gets its share.
// The waiter runs with the gate's argument shape: cmd/go forwards its own -timeout first (-test.timeout=10m
// here, its kill clock, which counts the lane wait) and scripts/test.sh appends the binary's alarm after -args
// (-test.timeout=20s, which starts only in m.Run). The cap comes from cmd/go's value: 5 min, not 10 s.
func TestLanes_WaiterBehindLongProgressingHoldersPastOldCap(t *testing.T) {
	t.Parallel()
	const stall = 8 * time.Second
	const oldCap = 10 * time.Second // laneCapFor(20s): what the waiter got from its alarm before the starvation fix
	const hold = 25 * time.Second   // the holders release well past the old cap
	lab := newLaneLab(t, 2)
	lab.hold("long1", true)
	lab.hold("long2", true)
	lab.waitHeld("long1")
	lab.waitHeld("long2")
	db := testutil.NewTestDB(t).DB
	w := startLaneProc(t, time.Minute+laneHangGuard, "^$", lab.env(2, "APP_TEST_LANES_STALL="+stall.String(),
		"APP_TEST_HARNESS_TIMING=1"), nil, "-test.timeout=10m", "-test.timeout=20s")
	lab.waitGate(db, w)
	time.Sleep(hold) // the holders keep churning databases meanwhile: progress, never a stall
	lab.release("long1")
	lab.release("long2")
	out, code := w.wait(t)
	require.Equal(t, 0, code, "the waiter must get its share, not give up at the old cap:\n%s", out)
	assert.GreaterOrEqual(t, waitedMs(t, out), 2*oldCap, "it waited well past the old cap")
}

// waitQueued waits until the process is in the lab's queue (its lane connection holds the shared queue lock,
// key 2147483647), ordered by that connection's start. db is opened before, so the wait never races the
// process's own start.
func (lab *laneLab) waitQueued(db *bun.DB, name string) {
	lab.t.Helper()
	app := fmt.Sprintf("app_test lanes pid=%d %%", lab.holders[name].cmd.Process.Pid)
	deadline := time.Now().Add(laneHangGuard)
	for {
		var n int
		require.NoError(lab.t, db.NewRaw(`SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
			WHERE l.locktype = 'advisory' AND l.classid = ?::oid AND l.objid = 2147483647 AND l.objsubid = 2
				AND l.granted AND a.application_name LIKE ?`, lab.class, app).Scan(context.Background(), &n))
		if n > 0 {
			return
		}
		require.True(lab.t, time.Now().Before(deadline), "%s never joined the queue", name)
		time.Sleep(20 * time.Millisecond)
	}
}

// nextHeld waits until one of names holds its lane and returns which one.
func (lab *laneLab) nextHeld(names ...string) string {
	lab.t.Helper()
	deadline := time.Now().Add(laneHangGuard)
	for {
		for _, n := range names {
			if _, err := os.Stat(filepath.Join(lab.dir, n+".held")); err == nil {
				return n
			}
		}
		require.True(lab.t, time.Now().Before(deadline), "none of %v took the lane", names)
		time.Sleep(10 * time.Millisecond)
	}
}

// FIFO across processes: waiters behind one held lane get it in the order they started, also when the
// newest waiter polls fastest (it started just before the lane came free, its poll interval still short). This
// proves the order end to end; the deterministic break check of the order is
// TestLanes_NewerWaiterNeverPassesAnOlderOne (lanes_internal_test.go).
func TestLanes_WaitersGetTheLaneInStartOrder(t *testing.T) {
	t.Parallel()
	lab := newLaneLab(t, 1)
	db := testutil.NewTestDB(t).DB
	lab.hold("h0", false)
	lab.waitHeld("h0")
	lab.hold("w1", false)
	lab.waitQueued(db, "w1")
	lab.hold("w2", false)
	lab.waitQueued(db, "w2")
	time.Sleep(1500 * time.Millisecond) // pacing: w2's polls reach the 500 ms interval

	lab.release("h0")
	require.Equal(t, "w1", lab.nextHeld("w1", "w2"))
	lab.hold("w3", false)
	lab.waitQueued(db, "w3")
	lab.release("w1")
	require.Equal(t, "w2", lab.nextHeld("w2", "w3"), "the older waiter goes first, not the fresh one")
	lab.release("w2")
	require.Equal(t, "w3", lab.nextHeld("w3"))
}
