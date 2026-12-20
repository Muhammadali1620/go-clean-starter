package app_test

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/app"
	"new_project/tests/internal/testutil"
)

// The supervisor with fake runners: the real modes' stop ranks and bounds, fake work. Every wait is on a
// fact (a channel), bounded by readyBound; absenceWindow is only how long a test watches for something
// that must NOT happen (it matters to the break checks, never to a passing run).
const absenceWindow = time.Second

// events records what the fake runners did, in order.
type events struct {
	mu   sync.Mutex
	list []string
}

func (e *events) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.list = append(e.list, s)
}

func (e *events) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.list...)
}

// serving is a fake mode that serves at once and stops when its context ends.
func serving(ev *events, m app.Mode) app.Unit {
	return app.Unit{Mode: m, Run: func(ctx context.Context, ready func(string)) error {
		ready("")
		<-ctx.Done()
		ev.add("stopped " + string(m))
		return nil
	}}
}

// supervised runs Supervise in the background and reports its result.
type supervised struct {
	t      *testing.T
	cancel context.CancelFunc
	done   chan error
	ready  chan app.Mode
	log    *syncBuffer
	ev     *events
}

// syncBuffer is a log destination safe to read while the logger writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func supervise(t *testing.T, ev *events, units []app.Unit, skipped ...app.SkippedMode) *supervised {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &supervised{t: t, cancel: cancel, done: make(chan error, 1), ready: make(chan app.Mode, len(units)), log: &syncBuffer{}, ev: ev}
	opts := app.SuperviseOptions{
		Log:     log.New(s.log, "", 0),
		OnReady: func(m app.Mode, _ string) { s.ready <- m },
		Skipped: skipped,
	}
	go func() {
		err := app.Supervise(ctx, units, opts)
		ev.add("supervise returned")
		s.done <- err
	}()
	return s
}

// waitReady waits until n modes reported ready.
func (s *supervised) waitReady(n int) {
	s.t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-s.ready:
		case err := <-s.done:
			s.t.Fatalf("Supervise returned before every mode was ready: %v", err)
		case <-time.After(readyBound):
			s.t.Fatalf("only %d of %d modes ready within %s", i, n, readyBound)
		}
	}
}

// result waits for Supervise to return.
func (s *supervised) result() error {
	s.t.Helper()
	select {
	case err := <-s.done:
		return err
	case <-time.After(readyBound):
		s.t.Fatalf("Supervise did not return within %s", readyBound)
		return nil
	}
}

// assertNoOverrun: every other mode stopped within its bound because the supervisor cancelled it (not
// because a bound ran out).
func assertNoOverrun(t *testing.T, err error) {
	t.Helper()
	var overrun *app.StopOverrunError
	assert.False(t, errors.As(err, &overrun), "the others were cancelled, not waited out: %v", err)
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(readyBound):
		t.Fatalf("%s did not happen within %s", what, readyBound)
	}
}

// A runner that fails stops the others: they are cancelled (the test never cancels) and joined, and the
// error names the failed mode.
func TestSupervise_RunnerErrorCancelsAndJoinsTheOthers(t *testing.T) {
	t.Parallel()
	ev := &events{}
	fail := make(chan struct{})
	worker := app.Unit{Mode: app.ModeTaskWorker, Run: func(ctx context.Context, ready func(string)) error {
		ready("")
		<-fail
		ev.add("failed task-worker")
		return errors.New("redis is gone")
	}}
	s := supervise(t, ev, []app.Unit{serving(ev, app.ModeHTTP), worker, serving(ev, app.ModeBot)})
	s.waitReady(3)
	close(fail)
	err := s.result()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mode task-worker stopped: redis is gone")
	assertNoOverrun(t, err)
	assert.Equal(t, []string{"failed task-worker", "stopped http", "stopped bot", "supervise returned"}, ev.all(),
		"the others stopped in order, all joined before Supervise returned")
}

// A runner that returns nil while the process should still serve is a failure too.
func TestSupervise_RunnerReturningNilEarlyStopsTheOthers(t *testing.T) {
	t.Parallel()
	ev := &events{}
	quit := make(chan struct{})
	scheduler := app.Unit{Mode: app.ModeScheduler, Run: func(ctx context.Context, ready func(string)) error {
		ready("")
		<-quit
		ev.add("returned scheduler")
		return nil
	}}
	s := supervise(t, ev, []app.Unit{serving(ev, app.ModeHTTP), scheduler, serving(ev, app.ModeTaskWorker)})
	s.waitReady(3)
	close(quit)
	err := s.result()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mode scheduler returned before the process was stopped")
	assertNoOverrun(t, err)
	assert.Equal(t, []string{"returned scheduler", "stopped http", "stopped task-worker", "supervise returned"}, ev.all())
}

// A runner that fails at start (before it is ready) leaves nothing running, and no ready line is logged.
func TestSupervise_StartFailureLeavesNothingRunning(t *testing.T) {
	t.Parallel()
	ev := &events{}
	bot := app.Unit{Mode: app.ModeBot, Run: func(context.Context, func(string)) error {
		ev.add("failed bot")
		return errors.New("telegram refused the token")
	}}
	s := supervise(t, ev, []app.Unit{serving(ev, app.ModeHTTP), bot, serving(ev, app.ModeTaskWorker)})
	err := s.result()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mode bot stopped: telegram refused the token")
	assertNoOverrun(t, err)
	got := ev.all()
	assert.ElementsMatch(t, []string{"failed bot", "stopped http", "stopped task-worker", "supervise returned"}, got)
	assert.Equal(t, "supervise returned", got[len(got)-1], "every runner joined first")
	assert.NotContains(t, s.log.String(), "ready:", "never ready: not every mode served")
}

// The end of the context (a signal) stops the modes one by one: http first, then bot, scheduler, task-worker.
func TestSupervise_ContextEndStopsInOrder(t *testing.T) {
	t.Parallel()
	ev := &events{}
	units := []app.Unit{serving(ev, app.ModeTaskWorker), serving(ev, app.ModeBot), serving(ev, app.ModeHTTP), serving(ev, app.ModeScheduler)}
	s := supervise(t, ev, units)
	s.waitReady(4)
	s.cancel()
	require.NoError(t, s.result(), "a clean stop")
	assert.Equal(t, []string{"stopped http", "stopped bot", "stopped scheduler", "stopped task-worker", "supervise returned"}, ev.all())
	logged := s.log.String()
	assert.Less(t, strings.Index(logged, "mode http: stopped"), strings.Index(logged, "mode bot: stopped"))
	assert.Less(t, strings.Index(logged, "mode scheduler: stopped"), strings.Index(logged, "mode task-worker: stopped"))
}

// Supervise returns only after every runner has returned.
func TestSupervise_JoinsEveryRunnerBeforeReturning(t *testing.T) {
	t.Parallel()
	ev := &events{}
	release := make(chan struct{})
	stopping := make(chan struct{})
	var once sync.Once
	slow := func(m app.Mode) app.Unit {
		return app.Unit{Mode: m, Run: func(ctx context.Context, ready func(string)) error {
			ready("")
			<-ctx.Done()
			once.Do(func() { close(stopping) })
			<-release
			ev.add("stopped " + string(m))
			return nil
		}}
	}
	s := supervise(t, ev, []app.Unit{slow(app.ModeHTTP), slow(app.ModeBot), slow(app.ModeTaskWorker)})
	s.waitReady(3)
	s.cancel()
	waitClosed(t, stopping, "the first runner's stop")
	select {
	case err := <-s.done:
		t.Fatalf("Supervise returned while a runner still ran: %v", err)
	case <-time.After(absenceWindow):
	}
	close(release)
	require.NoError(t, s.result())
	assert.Equal(t, []string{"stopped http", "stopped bot", "stopped task-worker", "supervise returned"}, ev.all())
}

// A runner that overruns its stop bound is logged with its mode; the others still stop; the error says
// which mode may still run.
func TestSupervise_StopOverrunIsLoggedWithTheMode(t *testing.T) {
	t.Parallel()
	ev := &events{}
	hang := make(chan struct{})
	hungDone := make(chan struct{})
	hung := app.Unit{Mode: app.ModeHTTP, StopBoundForTests: 50 * time.Millisecond, Run: func(ctx context.Context, ready func(string)) error {
		defer close(hungDone)
		ready("")
		<-hang // ignores its context
		return nil
	}}
	t.Cleanup(func() {
		close(hang)
		<-hungDone // the hung runner is joined by the test
	})
	s := supervise(t, ev, []app.Unit{hung, serving(ev, app.ModeBot)})
	s.waitReady(2)
	s.cancel()
	err := s.result()
	var overrun *app.StopOverrunError
	require.ErrorAs(t, err, &overrun)
	assert.Equal(t, []app.Mode{app.ModeHTTP}, overrun.Modes)
	assert.Contains(t, s.log.String(), "shutdown: mode http did not stop within 50ms")
	assert.Equal(t, []string{"stopped bot", "supervise returned"}, ev.all(), "the next mode is still stopped")
}

// One start line and one stop line per mode, one ready line when every mode serves.
func TestSupervise_LogsStartStopAndOneReadyLine(t *testing.T) {
	t.Parallel()
	ev := &events{}
	s := supervise(t, ev, []app.Unit{serving(ev, app.ModeTaskWorker), serving(ev, app.ModeHTTP), serving(ev, app.ModeScheduler)})
	s.waitReady(3)
	s.cancel()
	require.NoError(t, s.result())
	lines := strings.Split(strings.TrimSpace(s.log.String()), "\n")
	count := func(line string) int {
		n := 0
		for _, l := range lines {
			if l == line {
				n++
			}
		}
		return n
	}
	for _, m := range []string{"http", "task-worker", "scheduler"} {
		assert.Equal(t, 1, count("mode "+m+": starting"), m)
		assert.Equal(t, 1, count("mode "+m+": stopped"), m)
	}
	assert.Equal(t, 1, count("ready: http, scheduler, task-worker"), "%v", lines)
	readyLines := 0
	for _, l := range lines {
		if strings.HasPrefix(l, "ready:") {
			readyLines++
		}
	}
	assert.Equal(t, 1, readyLines)
}

// The ready line names the modes all skipped, with their reasons.
func TestSupervise_ReadyLineNamesTheSkippedModes(t *testing.T) {
	t.Parallel()
	ev := &events{}
	s := supervise(t, ev, []app.Unit{serving(ev, app.ModeHTTP)},
		app.SkippedMode{Mode: app.ModeBot, Reason: "the bot mode needs BOT_TOKEN"},
		app.SkippedMode{Mode: app.ModeTaskWorker, Reason: "this mode needs Redis: set REDIS_HOST"})
	s.waitReady(1)
	s.cancel()
	require.NoError(t, s.result())
	assert.Contains(t, s.log.String(),
		"ready: http (skipped: bot: the bot mode needs BOT_TOKEN; task-worker: this mode needs Redis: set REDIS_HOST)\n")
}

// Through the app: the database is closed only after every runner returned (a runner still uses it
// while it stops).
func TestStart_JoinsBeforeClose(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	cfg := *tdb.Config
	readyCh := make(chan struct{}, 1)
	stopping := make(chan struct{})
	release := make(chan struct{})
	pingErr := make(chan error, 1)
	fake := func(ctx context.Context, a *app.App, ready func(string)) error {
		ready("")
		<-ctx.Done()
		close(stopping)
		<-release
		pingErr <- a.DB.PingContext(context.Background())
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- app.Start(ctx, &cfg, string(app.ModeHTTP), app.Options{
			HTTPAddr:        "127.0.0.1:0",
			OnReady:         func(app.Mode, string) { readyCh <- struct{}{} },
			RunnersForTests: map[app.Mode]app.RunFunc{app.ModeHTTP: fake},
		})
	}()
	select {
	case <-readyCh:
	case err := <-done:
		t.Fatalf("Start returned before ready: %v", err)
	case <-time.After(readyBound):
		t.Fatal("not ready")
	}
	cancel()
	waitClosed(t, stopping, "the runner's stop")
	select {
	case err := <-done:
		t.Fatalf("Start returned (and closed the app) while the runner still ran: %v", err)
	case <-time.After(absenceWindow):
	}
	close(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(readyBound):
		t.Fatal("Start did not return")
	}
	require.NoError(t, <-pingErr, "the database was still open while the runner stopped")
}

// A mode that overruns its stop bound may still run: Start reports it and does NOT close the app under it
// (the database stays open for the runner; the process exits after Start returns).
func TestStart_OverrunSkipsClose(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	cfg := *tdb.Config
	readyCh := make(chan struct{}, 1)
	hang := make(chan struct{})
	pingErr := make(chan error, 1)
	var hungApp *app.App
	fake := func(ctx context.Context, a *app.App, ready func(string)) error {
		hungApp = a
		ready("")
		<-hang // ignores its context
		pingErr <- a.DB.PingContext(context.Background())
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- app.Start(ctx, &cfg, string(app.ModeHTTP), app.Options{
			HTTPAddr:          "127.0.0.1:0",
			OnReady:           func(app.Mode, string) { readyCh <- struct{}{} },
			RunnersForTests:   map[app.Mode]app.RunFunc{app.ModeHTTP: fake},
			StopBoundForTests: 50 * time.Millisecond,
		})
	}()
	select {
	case <-readyCh:
	case err := <-done:
		t.Fatalf("Start returned before ready: %v", err)
	case <-time.After(readyBound):
		t.Fatal("not ready")
	}
	cancel()
	var err error
	select {
	case err = <-done:
	case <-time.After(readyBound):
		t.Fatal("Start did not return after the overrun")
	}
	var overrun *app.StopOverrunError
	require.ErrorAs(t, err, &overrun)
	assert.Equal(t, []app.Mode{app.ModeHTTP}, overrun.Modes)
	close(hang)
	require.NoError(t, <-pingErr, "the app was not closed under the runner that overran")
	require.NoError(t, hungApp.Close())
}
