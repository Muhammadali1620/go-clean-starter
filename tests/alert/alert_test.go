// Package alert_test tests the alert module (internal/modules/alert): the one bounded Send, the
// Telegram outlet's failures, and the error alerts of the error handler. The tests are not parallel:
// they read the process's log output and install the process's Alerter.
package alert_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	echomw "github.com/labstack/echo/v4/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/core/server"
	"new_project/internal/modules/alert"
)

// bound is the generous wait for a fact (a send that must end, a request that must arrive); never a
// timing assertion.
const bound = 30 * time.Second

// token is a well-formed fake bot token: it must never reach a log line.
const token = "123456789:AAFakeTokenNeverLogged_abcdefghijklmn"

// logs captures the process's log output for one test.
type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *logs) count(s string) int { return strings.Count(l.String(), s) }

func captureLog(t *testing.T) *logs {
	t.Helper()
	l := &logs{}
	prev := log.Writer()
	log.SetOutput(l)
	t.Cleanup(func() { log.SetOutput(prev) })
	return l
}

// fakeClock is a settable clock.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// telegramMode is how the fake Bot API answers.
type telegramMode int

const (
	answerOK telegramMode = iota
	answerError
	answerHang // until released or the client gives up
)

// fakeTelegram is a Bot API server that records sendMessage calls.
type fakeTelegram struct {
	srv      *httptest.Server
	mode     telegramMode
	release  chan struct{}
	once     sync.Once
	requests atomic.Int64
	active   atomic.Int64
	maxAct   atomic.Int64
	mu       sync.Mutex
	texts    []string
	paths    []string
}

func newFakeTelegram(t *testing.T, mode telegramMode) *fakeTelegram {
	t.Helper()
	f := &fakeTelegram{mode: mode, release: make(chan struct{})}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		n := f.active.Add(1)
		defer f.active.Add(-1)
		for {
			m := f.maxAct.Load()
			if n <= m || f.maxAct.CompareAndSwap(m, n) {
				break
			}
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.texts = append(f.texts, string(b))
		f.paths = append(f.paths, r.URL.Path)
		f.mu.Unlock()
		switch f.mode {
		case answerHang:
			select {
			case <-f.release:
			case <-r.Context().Done():
				return
			}
		case answerError:
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true,"result":{}}`)
	}))
	t.Cleanup(func() {
		f.unblock()
		f.srv.Close()
	})
	return f
}

func (f *fakeTelegram) unblock() { f.once.Do(func() { close(f.release) }) }

func (f *fakeTelegram) bodies() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.texts, "\n")
}

// cfg is an alert configuration with n chats on the fake.
func cfg(f *fakeTelegram, n int) config.AlertConfig {
	c := config.AlertConfig{TelegramBotToken: token, TelegramAPIURL: f.srv.URL}
	for i := 1; i <= n; i++ {
		c.TelegramChatIDs = append(c.TelegramChatIDs, fmt.Sprintf("-100%d", i))
	}
	return c
}

// waitFor waits until cond holds, within bound.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for !cond() {
		require.True(t, time.Now().Before(deadline), "waiting for %s", what)
		time.Sleep(5 * time.Millisecond) // polling a fact of another goroutine
	}
}

// sendInBackground runs a.Send and returns a channel closed when it ends.
func sendInBackground(a *alert.Alerter, text string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.Send(context.Background(), alert.KindBackup, text)
	}()
	return done
}

func waitDone(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(bound):
		t.Fatalf("%s did not end within %s", what, bound)
	}
}

// TestAlert_HangingTelegramEndsWithinBound: a Telegram that never answers holds a Send at most its one
// SendTimeout; the Send ends, counts the failure, logs it once, and the caller's flow goes on.
func TestAlert_HangingTelegramEndsWithinBound(t *testing.T) {
	l := captureLog(t)
	f := newFakeTelegram(t, answerHang)
	a := alert.New(cfg(f, 1), alert.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the caller's end does not cut the send: it has its own deadline
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.Send(ctx, alert.KindBackup, "the dump is stale")
	}()
	waitFor(t, "the request at the fake", func() bool { return f.requests.Load() == 1 })
	waitDone(t, done, "Send against a hanging Telegram")
	assert.Equal(t, int64(1), a.Failures())
	assert.Equal(t, 1, l.count("alert: Telegram send failed (timeout)"))
	assert.Equal(t, 1, l.count("ERROR alert[backup]: the dump is stale"), "the log line is always there")
}

// TestAlert_TenChatsShareOneDeadline: one Send has ONE deadline for all its chats: against a hanging Telegram
// with ten chats it ends within one SendTimeout (never ten), asks fewer than ten chats, and its in-flight slot is
// free again for the next error alert.
func TestAlert_TenChatsShareOneDeadline(t *testing.T) {
	l := captureLog(t)
	f := newFakeTelegram(t, answerHang)
	a := alert.New(cfg(f, 10), alert.Options{})
	done := sendInBackground(a, "ten chats")
	// bound (30 s) is less than ten deadlines (50 s): a per-chat deadline fails here.
	waitDone(t, done, "Send to ten chats against a hanging Telegram")
	assert.Less(t, f.requests.Load(), int64(10), "the deadline ended the chats that were left")
	assert.Equal(t, 1, l.count("alert: Telegram send failed"))

	// The slots of the error alerts: a burst against the same hanging Telegram ends, and the slots free.
	for i := 0; i < alert.MaxErrorsInFlight; i++ {
		a.ServerError(http.MethodGet, fmt.Sprintf("/r%d", i), http.StatusInternalServerError, "INTERNAL_ERROR", nil)
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		a.Close()
	}()
	waitDone(t, closed, "the error alerts in flight")
	a.ServerError(http.MethodGet, "/after", http.StatusInternalServerError, "INTERNAL_ERROR", nil)
	assert.Equal(t, int64(alert.MaxErrorsInFlight+1), a.ErrorAlertsStarted(), "a slot was free again")
	assert.Zero(t, a.ErrorAlertsDropped())
	f.unblock()
	a.Close()
}

// TestAlert_ErroringTelegramLogsOncePerHour: a Telegram that answers an error, or cannot be reached, never
// stops anything and is logged at most once per hour (every failure counted).
func TestAlert_ErroringTelegramLogsOncePerHour(t *testing.T) {
	l := captureLog(t)
	clk := newClock()
	f := newFakeTelegram(t, answerError)
	a := alert.New(cfg(f, 2), alert.Options{NowForTests: clk.Now})
	for i := 0; i < 5; i++ {
		a.Send(context.Background(), alert.KindBackup, "x")
		clk.Advance(10 * time.Minute)
	}
	assert.Equal(t, int64(10), a.Failures(), "two chats, five sends")
	assert.Equal(t, 1, l.count("alert: Telegram send failed (status 500)"), "one line in the first hour")
	clk.Advance(20 * time.Minute) // 70 minutes after the first line
	a.Send(context.Background(), alert.KindBackup, "x")
	assert.Equal(t, 2, l.count("alert: Telegram send failed"), "the next line after an hour")

	// An unreachable Telegram (nothing listens there).
	l2 := captureLog(t)
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	b := alert.New(config.AlertConfig{TelegramBotToken: token, TelegramChatIDs: []string{"1"}, TelegramAPIURL: dead.URL}, alert.Options{})
	b.Send(context.Background(), alert.KindBackup, "x")
	assert.Equal(t, int64(1), b.Failures())
	assert.Equal(t, 1, l2.count("alert: Telegram send failed (unreachable)"))
}

// TestAlert_PanickingOutletRecovered: a panic inside the outlet never escapes Send (the caller's goroutine,
// for the backup checker the app's) nor an error alert's goroutine (the whole process).
func TestAlert_PanickingOutletRecovered(t *testing.T) {
	l := captureLog(t)
	f := newFakeTelegram(t, answerOK)
	a := alert.New(cfg(f, 1), alert.Options{OutletHookForTests: func(string) { panic("broken outlet") }})
	assert.NotPanics(t, func() { a.Send(context.Background(), alert.KindBackup, "x") })
	assert.Equal(t, int64(1), a.Failures())
	assert.Equal(t, 1, l.count("alert: Telegram send failed (an outlet panicked)"))
	a.ServerError(http.MethodGet, "/p", http.StatusInternalServerError, "INTERNAL_ERROR", errors.New("boom"))
	a.Close() // the process is still here: the goroutine's panic was recovered
	assert.Equal(t, int64(2), a.Failures())
	assert.Zero(t, f.requests.Load())
}

// TestAlert_TokenNeverLogged: the bot token is part of the Bot API URL; no failure (a hanging, an erroring, an
// unreachable Telegram) ever writes it, or the URL, to a log line.
func TestAlert_TokenNeverLogged(t *testing.T) {
	l := captureLog(t)
	for _, mode := range []telegramMode{answerError, answerHang} {
		f := newFakeTelegram(t, mode)
		a := alert.New(cfg(f, 1), alert.Options{})
		a.Send(context.Background(), alert.KindBackup, "x")
		f.unblock()
	}
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	a := alert.New(config.AlertConfig{TelegramBotToken: token, TelegramChatIDs: []string{"1"}, TelegramAPIURL: dead.URL}, alert.Options{})
	a.Send(context.Background(), alert.KindBackup, "x")
	out := l.String()
	require.Contains(t, out, "alert: Telegram send failed", "the failures were logged")
	assert.NotContains(t, out, token)
	assert.NotContains(t, out, strings.SplitN(token, ":", 2)[1])
	assert.NotContains(t, out, "/bot")
}

// TestErrorAlerts_OffWhenUnconfigured: without a token or chat ids there is no Telegram and no error alert at
// all; Send still writes its log line.
func TestErrorAlerts_OffWhenUnconfigured(t *testing.T) {
	l := captureLog(t)
	f := newFakeTelegram(t, answerOK)
	for _, c := range []config.AlertConfig{
		{TelegramAPIURL: f.srv.URL},
		{TelegramBotToken: token, TelegramAPIURL: f.srv.URL},
		{TelegramChatIDs: []string{"1"}, TelegramAPIURL: f.srv.URL},
	} {
		a := alert.New(c, alert.Options{})
		assert.False(t, a.TelegramEnabled())
		a.ServerError(http.MethodGet, "/x", http.StatusInternalServerError, "INTERNAL_ERROR", nil)
		a.Send(context.Background(), alert.KindBackup, "only a line")
		a.Close()
		assert.Zero(t, a.ErrorAlertsStarted())
	}
	assert.Zero(t, f.requests.Load())
	assert.Equal(t, 3, l.count("ERROR alert[backup]: only a line"))
}

// TestErrorAlerts_InFlightCap: a burst of 5xx against a blocked Telegram starts at most MaxErrorsInFlight sends;
// the rest are dropped and counted ("dropped" logged once); every goroutine ends when Telegram does.
func TestErrorAlerts_InFlightCap(t *testing.T) {
	l := captureLog(t)
	baseline := runtime.NumGoroutine() // before the fake: its own goroutines end with srv.Close below
	f := newFakeTelegram(t, answerHang)
	a := alert.New(cfg(f, 1), alert.Options{})
	const burst = 10
	var wg sync.WaitGroup
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.ServerError(http.MethodPost, fmt.Sprintf("/route%d", i), http.StatusInternalServerError, "INTERNAL_ERROR", nil)
		}()
	}
	wg.Wait()
	waitFor(t, "the sends at the fake", func() bool { return f.requests.Load() == alert.MaxErrorsInFlight })
	assert.Equal(t, int64(alert.MaxErrorsInFlight), a.ErrorAlertsStarted())
	assert.Equal(t, int64(burst-alert.MaxErrorsInFlight), a.ErrorAlertsDropped())
	assert.LessOrEqual(t, f.maxAct.Load(), int64(alert.MaxErrorsInFlight))
	assert.Equal(t, 1, l.count("alert: dropped "), "dropped is logged at most once per hour")
	assert.Greater(t, runtime.NumGoroutine(), baseline, "the sends run in the background")
	f.unblock()
	a.Close()
	f.srv.Close()
	waitFor(t, "the goroutines back to the baseline", func() bool { return runtime.NumGoroutine() <= baseline })
}

// TestErrorAlerts_WindowPerRoutePattern: one message per (method, route pattern, status) per ErrorWindow.
func TestErrorAlerts_WindowPerRoutePattern(t *testing.T) {
	captureLog(t)
	clk := newClock()
	f := newFakeTelegram(t, answerOK)
	a := alert.New(cfg(f, 1), alert.Options{NowForTests: clk.Now})
	fire := func(method, route string, status int) {
		a.ServerError(method, route, status, "INTERNAL_ERROR", nil)
		a.Close() // the send ended: the next call never meets a full in-flight cap
	}
	for i := 0; i < 3; i++ {
		fire(http.MethodGet, "/items/:id", http.StatusInternalServerError)
	}
	assert.Equal(t, int64(1), f.requests.Load(), "the same key once per window")
	fire(http.MethodGet, "/items/:id", http.StatusBadGateway)
	fire(http.MethodPost, "/items/:id", http.StatusInternalServerError)
	fire(http.MethodGet, "/orders/:id", http.StatusInternalServerError)
	assert.Equal(t, int64(4), f.requests.Load(), "another status, method or route is another key")
	clk.Advance(alert.ErrorWindow - time.Second)
	fire(http.MethodGet, "/items/:id", http.StatusInternalServerError)
	assert.Equal(t, int64(4), f.requests.Load(), "still inside the window")
	clk.Advance(time.Second)
	fire(http.MethodGet, "/items/:id", http.StatusInternalServerError)
	assert.Equal(t, int64(5), f.requests.Load(), "the window has passed")
	assert.Zero(t, a.ErrorAlertsDropped(), "a repeat inside the window is not a drop")
}

// TestErrorAlerts_GlobalPerMinuteCap: at most MaxErrorsPerMinute error messages per minute in all.
func TestErrorAlerts_GlobalPerMinuteCap(t *testing.T) {
	l := captureLog(t)
	clk := newClock()
	f := newFakeTelegram(t, answerOK)
	a := alert.New(cfg(f, 1), alert.Options{NowForTests: clk.Now})
	for i := 0; i < alert.MaxErrorsPerMinute+5; i++ {
		a.ServerError(http.MethodGet, fmt.Sprintf("/r%d", i), http.StatusInternalServerError, "INTERNAL_ERROR", nil)
		a.Close()
	}
	assert.Equal(t, int64(alert.MaxErrorsPerMinute), f.requests.Load())
	assert.Equal(t, int64(5), a.ErrorAlertsDropped())
	assert.Equal(t, 1, l.count("alert: dropped "))
	clk.Advance(time.Minute)
	a.ServerError(http.MethodGet, "/next-minute", http.StatusInternalServerError, "INTERNAL_ERROR", nil)
	a.Close()
	assert.Equal(t, int64(alert.MaxErrorsPerMinute+1), f.requests.Load(), "a new minute")
	// A dropped key was never sent, so it is not in the window: it is sent once there is room.
	a.ServerError(http.MethodGet, fmt.Sprintf("/r%d", alert.MaxErrorsPerMinute), http.StatusInternalServerError, "INTERNAL_ERROR", nil)
	a.Close()
	assert.Equal(t, int64(alert.MaxErrorsPerMinute+2), f.requests.Load())
}

// TestErrorAlerts_KeyCap: the window map holds at most MaxErrorKeys keys: past it a new key is dropped and
// counted, and an expired entry is pruned when a key is added. (With the default per-minute cap the map stays
// far below the cap; the test lifts the per-minute cap to reach it.)
func TestErrorAlerts_KeyCap(t *testing.T) {
	captureLog(t)
	clk := newClock()
	f := newFakeTelegram(t, answerOK)
	a := alert.New(cfg(f, 1), alert.Options{NowForTests: clk.Now, ErrorsPerMinuteForTests: 1 << 20})
	for i := 0; i < alert.MaxErrorKeys; i++ {
		a.ServerError(http.MethodGet, fmt.Sprintf("/k%d", i), http.StatusInternalServerError, "INTERNAL_ERROR", nil)
		if i%alert.MaxErrorsInFlight == alert.MaxErrorsInFlight-1 {
			a.Close()
		}
	}
	a.Close()
	require.Equal(t, int64(alert.MaxErrorKeys), a.ErrorAlertsStarted())
	require.Zero(t, a.ErrorAlertsDropped())
	a.ServerError(http.MethodGet, "/one-too-many", http.StatusInternalServerError, "INTERNAL_ERROR", nil)
	a.Close()
	assert.Equal(t, int64(1), a.ErrorAlertsDropped(), "past the cap a new key is dropped")
	assert.Equal(t, int64(alert.MaxErrorKeys), a.ErrorAlertsStarted())
	a.ServerError(http.MethodGet, "/k0", http.StatusInternalServerError, "INTERNAL_ERROR", nil)
	a.Close()
	assert.Equal(t, int64(1), a.ErrorAlertsDropped(), "a known key inside its window is no drop (and no send)")
	clk.Advance(alert.ErrorWindow)
	a.ServerError(http.MethodGet, "/one-too-many", http.StatusInternalServerError, "INTERNAL_ERROR", nil)
	a.Close()
	assert.Equal(t, int64(alert.MaxErrorKeys+1), a.ErrorAlertsStarted(), "expired entries were pruned")
	assert.Equal(t, int64(alert.MaxErrorKeys+1), f.requests.Load())
}

// errorRouter is the error handler as the app mounts it (server.CustomHTTPErrorHandler, echo's recover), with
// two routes: one that fails and one that panics.
func errorRouter() *echo.Echo {
	e := echo.New()
	e.HTTPErrorHandler = server.CustomHTTPErrorHandler
	e.Use(echomw.Recover())
	e.GET("/api/v1/users/:id", func(c echo.Context) error {
		return fmt.Errorf("insert user: ERROR: duplicate key value violates unique constraint \"users_phone_key\": Key (phone)=(+998901234567) already exists; mail ali.valiyev@example.com; from /api/v1/users/42?token=abc123secret&phone=+998901234567")
	})
	e.GET("/api/v1/panics/:id", func(c echo.Context) error { panic("handler bug") })
	return e
}

// installed installs a as the process's Alerter for this test.
func installed(t *testing.T, a *alert.Alerter) {
	t.Helper()
	uninstall := alert.Install(a)
	t.Cleanup(uninstall)
}

// TestErrorAlerts_RequestNeverWaits: the error handler hands a 5xx to the alert and answers at once: the
// response is there while Telegram still holds the alert (ordering, not timing).
func TestErrorAlerts_RequestNeverWaits(t *testing.T) {
	captureLog(t)
	f := newFakeTelegram(t, answerHang)
	a := alert.New(cfg(f, 1), alert.Options{})
	installed(t, a)
	e := errorRouter()
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/users/42", nil))
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "the response is written")
	waitFor(t, "the alert at the fake", func() bool { return f.requests.Load() == 1 })
	assert.Equal(t, int64(1), f.active.Load(), "Telegram still holds the alert while the request is done")
	f.unblock()
}

// TestErrorAlerts_PanicBecomes500Alert: a panic in a handler is a 500 (the recover middleware) and an alert
// with the route pattern.
func TestErrorAlerts_PanicBecomes500Alert(t *testing.T) {
	captureLog(t)
	f := newFakeTelegram(t, answerOK)
	a := alert.New(cfg(f, 1), alert.Options{})
	installed(t, a)
	rec := httptest.NewRecorder()
	errorRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/panics/7", nil))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	a.Close()
	require.Equal(t, int64(1), f.requests.Load())
	assert.Contains(t, f.bodies(), "Server error 500 on GET /api/v1/panics/:id (code INTERNAL_ERROR)")
}

// TestErrorAlerts_NoRawURLOrPersonalData: the message names the route PATTERN, never the URL, and the error
// text is masked: no phone, e-mail, quoted value, key detail or query value reaches it.
func TestErrorAlerts_NoRawURLOrPersonalData(t *testing.T) {
	l := captureLog(t)
	f := newFakeTelegram(t, answerOK)
	a := alert.New(cfg(f, 1), alert.Options{})
	installed(t, a)
	rec := httptest.NewRecorder()
	errorRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/users/42?token=abc123secret", nil))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	a.Close()
	require.Equal(t, int64(1), f.requests.Load())
	body := f.bodies()
	assert.Contains(t, body, "Server error 500 on GET /api/v1/users/:id (code INTERNAL_ERROR)")
	for _, private := range []string{"/api/v1/users/42", "998901234567", "ali.valiyev", "example.com", "users_phone_key",
		"abc123secret", "token=abc", "(phone)", "42"} {
		assert.NotContains(t, body, private)
	}
	sent := l.String()[strings.Index(l.String(), "ERROR alert[server-error]"):]
	for _, private := range []string{"998901234567", "ali.valiyev", "abc123secret"} {
		assert.NotContains(t, sent, private, "the alert's own log line is masked too")
	}
}

// TestMaskErrorText: each mask, in order, and the 200-rune cut.
func TestMaskErrorText(t *testing.T) {
	cases := map[string]string{
		`Key (phone)=(+998901234567) already exists`:               `Key (…)=(…) already exists`,
		`duplicate key "users_email_key"`:                          `duplicate key …`,
		`user 'Ali Valiyev' not found`:                             `user … not found`,
		"value `secret` refused":                                   `value … refused`,
		`query token=abc123&phone=+998901234567 failed`:            `query token=…&phone=… failed`,
		`GET /api/v1/users/42?token=abc failed`:                    `GET … failed`,
		`user +998 (90) 123-45-67 exists`:                          `user … exists`,
		`phone 90 123 45 67 taken`:                                 `phone … taken`,
		`mail иван@почта.рф bounced`:                               `mail … bounced`,
		`read tcp 172.18.0.5:8080->203.0.113.7:51234: i/o timeout`: `read tcp …:…->…:…: i/o timeout`,
		`Post "https://api.example.com/x?a=1": EOF`:                `Post …: EOF`,
		`open /data/users/ali.json: no such file`:                  `open … no such file`,
		`mail to ali.valiyev@mail.example.org bounced`:             `mail to … bounced`,
		`call +998 90 123-45-67 now`:                               `call … now`,
		`order 123456 of card 4111111111111111`:                    `order … of card …`,
		`dial tcp 10.0.0.5:5432: connect: connection refused`:      `dial tcp …:…: connect: connection refused`,
		`nested ((a b) c) groups`:                                  `nested (…) groups`,
		`pq: canceling statement due to statement timeout (57014)`: `pq: canceling statement due to statement timeout (…)`,
	}
	for in, want := range cases {
		assert.Equal(t, want, alert.MaskErrorText(in), in)
	}
	long := strings.Repeat("é", 300)
	assert.Len(t, []rune(alert.MaskErrorText(long)), 200)
}

// panicError is an error whose Error() panics (a typed nil of a driver's error type does that).
type panicError struct{}

func (*panicError) Error() string { panic("Error() on a nil value") }

// TestErrorAlerts_PanickingErrorTextFreesItsSlot: an error whose Error() panics never escapes the error handler
// (the text is built in the alert's goroutine, under its recover), and its in-flight slot is freed: after more such
// errors than there are slots, a good alert still goes out, and Close never hangs.
func TestErrorAlerts_PanickingErrorTextFreesItsSlot(t *testing.T) {
	l := captureLog(t)
	f := newFakeTelegram(t, answerOK)
	a := alert.New(cfg(f, 1), alert.Options{})
	var bad *panicError
	closeWithin := func(what string) { // a leaked slot would hang Close: fail within the bound instead
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			a.Close()
		}()
		waitDone(t, closed, what)
	}
	for i := 0; i < alert.MaxErrorsInFlight+2; i++ {
		assert.NotPanics(t, func() {
			a.ServerError(http.MethodGet, fmt.Sprintf("/p%d", i), http.StatusInternalServerError, "INTERNAL_ERROR", bad)
		})
		closeWithin("Close after a panicking error text")
	}
	assert.Equal(t, int64(alert.MaxErrorsInFlight+2), a.Failures(), "each panic is counted")
	assert.Equal(t, 1, l.count("alert: Telegram send failed (the error alert panicked)"), "logged once per hour")
	a.ServerError(http.MethodGet, "/good", http.StatusInternalServerError, "INTERNAL_ERROR", errors.New("boom"))
	closeWithin("Close after panicking alerts")
	assert.Equal(t, int64(1), f.requests.Load(), "the slots were free again")
	assert.Zero(t, a.ErrorAlertsDropped())

	// The error handler itself, with a typed-nil error: the 500 is written.
	installed(t, a)
	e := echo.New()
	e.HTTPErrorHandler = server.CustomHTTPErrorHandler
	e.GET("/api/v1/nil/:id", func(c echo.Context) error { return bad })
	rec := httptest.NewRecorder()
	assert.NotPanics(t, func() { e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nil/1", nil)) })
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	a.Close()
}

// TestErrorAlerts_UnknownMethodIsOther: the method is the client's: a non-standard one is OTHER in the key and the
// message, so random long methods share one key.
func TestErrorAlerts_UnknownMethodIsOther(t *testing.T) {
	captureLog(t)
	f := newFakeTelegram(t, answerOK)
	a := alert.New(cfg(f, 1), alert.Options{})
	for _, m := range []string{"FOOBAR", strings.Repeat("X", 5000), "get"} {
		a.ServerError(m, "/x", http.StatusInternalServerError, "INTERNAL_ERROR", nil)
		a.Close()
	}
	assert.Equal(t, int64(1), f.requests.Load(), "one key for every non-standard method")
	assert.Contains(t, f.bodies(), "Server error 500 on OTHER /x")
	assert.NotContains(t, f.bodies(), "FOOBAR")
}
