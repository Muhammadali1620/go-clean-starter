package backups_test

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/app"
	"new_project/internal/core/config"
	"new_project/internal/modules/backups"
	"new_project/tests/internal/testutil"
)

// The status checker of the backups module: the messages and log lines over simulated days on a fake clock,
// the start refusals, and its lifecycle in the app. These tests read the process's log output: not parallel.

// bound is the generous wait for a fact (never a timing assertion).
const bound = 60 * time.Second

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

// The beginnings of the four messages.
const (
	dumpProblem = "No good database backup"
	copyProblem = "No good off-server copy of the database backup"
	dumpOK      = "Backups are OK again: the database backup"
	copyOK      = "Backups are OK again: the off-server copy"
)

// recorder is a Notify that keeps every message.
type recorder struct {
	mu    sync.Mutex
	texts []string
}

func (r *recorder) notify(_ context.Context, text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.texts = append(r.texts, text)
}

func (r *recorder) count(prefix string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, s := range r.texts {
		if strings.HasPrefix(s, prefix) {
			n++
		}
	}
	return n
}

func (r *recorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.texts...)
}

func backupCfg(dir string) config.BackupConfig {
	return config.BackupConfig{Alerts: config.BackupAlertsLogOnly, StatusDir: dir,
		StaleHours: config.DefaultBackupAlertStaleHours, RepeatHours: config.DefaultBackupAlertRepeatHours}
}

// checkEvery runs a check every 30 minutes from from (included) to to (excluded).
func checkEvery(c *backups.Checker, from, to time.Time) {
	for at := from; at.Before(to); at = at.Add(backups.CheckInterval) {
		c.Check(context.Background(), at)
	}
}

// TestBackupChecker_SimulatedDay: good, stale, good again, missing and unreadable status over simulated days on a
// fake clock, through the log-only outlet: one message (and so one log line) per problem kind per 6 hours, one
// "OK again", never more; no message names a file, a class or a step.
func TestBackupChecker_SimulatedDay(t *testing.T) {
	l := captureLog(t)
	dir := t.TempDir()
	goodStatus(t, dir, t0)
	rec := &recorder{}
	logged := func(ctx context.Context, text string) {
		rec.notify(ctx, text)
		backups.LogOnly(ctx, text)
	}
	c := backups.NewChecker(backupCfg(dir), config.EnvProduction, logged, backups.Options{})

	// A good day: nothing.
	checkEvery(c, t0, t0.Add(24*time.Hour))
	assert.Empty(t, rec.all(), "a good day is silent")

	// No new backup: stale from 26 h after the last good one (the dump's was 10 minutes earlier), then every 6 h.
	checkEvery(c, t0.Add(24*time.Hour), t0.Add(48*time.Hour))
	assert.Equal(t, 4, rec.count(dumpProblem), "at 26, 32, 38 and 44 h")
	assert.Equal(t, 4, rec.count(copyProblem))
	assert.Equal(t, 8, l.count("ERROR backup alert: "), "one log line per message")

	// The backup works again: one "OK again" per kind, then silence.
	goodStatus(t, dir, t0.Add(48*time.Hour))
	checkEvery(c, t0.Add(48*time.Hour), t0.Add(60*time.Hour))
	assert.Equal(t, 1, rec.count(dumpOK))
	assert.Equal(t, 1, rec.count(copyOK))
	assert.Equal(t, 10, len(rec.all()))

	// The dump's status file goes missing: a new problem, alerted at once and then every 6 h; the copy stays good.
	require.NoError(t, os.Remove(filepath.Join(dir, "dump")))
	checkEvery(c, t0.Add(60*time.Hour), t0.Add(72*time.Hour))
	assert.Equal(t, 6, rec.count(dumpProblem), "at 60 and 66 h")
	assert.Equal(t, 4, rec.count(copyProblem), "the copy is fresh")

	// Unreadable (a folder in place of the file): the same problem window goes on (no extra message).
	require.NoError(t, os.Mkdir(filepath.Join(dir, "dump"), 0o755))
	checkEvery(c, t0.Add(72*time.Hour), t0.Add(84*time.Hour))
	assert.Equal(t, 8, rec.count(dumpProblem), "at 72 and 78 h")
	assert.Equal(t, 1, rec.count(dumpOK))
	assert.Equal(t, len(rec.all()), l.count("ERROR backup alert: "), "exactly one line per message")

	for _, text := range rec.all() {
		for _, never := range []string{dumpName, failedClass, "step=", "class=", dir, "/backups"} {
			assert.NotContains(t, text, never)
		}
	}
	assert.Contains(t, rec.all()[0], "(last good: 2026-12-16 03:50 UTC). Reason: the newest good one is older than 26 hours.")
	assert.Contains(t, rec.all()[0], "./ops server-backups")
}

// TestBackupChecker_StaleBoundary: 25:59 after the last good run is fine; 26:00 is a message.
func TestBackupChecker_StaleBoundary(t *testing.T) {
	captureLog(t)
	dir := t.TempDir()
	writeStatus(t, dir, map[string]string{"dump": okLine(backups.KindDump, t0) + "\n", "copy": okLine(backups.KindCopy, t0) + "\n"})
	rec := &recorder{}
	c := backups.NewChecker(backupCfg(dir), config.EnvProduction, rec.notify, backups.Options{})
	c.Check(context.Background(), t0.Add(26*time.Hour-time.Minute))
	assert.Empty(t, rec.all())
	c.Check(context.Background(), t0.Add(26*time.Hour))
	assert.Equal(t, 1, rec.count(dumpProblem))
	assert.Equal(t, 1, rec.count(copyProblem))
	c.Check(context.Background(), t0.Add(32*time.Hour-time.Minute))
	assert.Len(t, rec.all(), 2, "the repeat waits its 6 hours")
	c.Check(context.Background(), t0.Add(32*time.Hour))
	assert.Len(t, rec.all(), 4)
}

// TestBackupChecker_KindsIndependent: each kind has its own problem, repeat window and "OK again".
func TestBackupChecker_KindsIndependent(t *testing.T) {
	captureLog(t)
	dir := t.TempDir()
	writeStatus(t, dir, map[string]string{
		"dump": okLine(backups.KindDump, t0) + "\n",
		"copy": okLine(backups.KindCopy, t0.Add(2*time.Hour)) + "\n",
	})
	rec := &recorder{}
	c := backups.NewChecker(backupCfg(dir), config.EnvProduction, rec.notify, backups.Options{})
	c.Check(context.Background(), t0.Add(26*time.Hour))
	assert.Equal(t, []int{1, 0}, []int{rec.count(dumpProblem), rec.count(copyProblem)}, "only the dump is stale")
	c.Check(context.Background(), t0.Add(28*time.Hour))
	assert.Equal(t, []int{1, 1}, []int{rec.count(dumpProblem), rec.count(copyProblem)}, "the copy's own time")
	writeStatus(t, dir, map[string]string{"dump": okLine(backups.KindDump, t0.Add(29*time.Hour)) + "\n"})
	c.Check(context.Background(), t0.Add(30*time.Hour))
	assert.Equal(t, 1, rec.count(dumpOK))
	assert.Zero(t, rec.count(copyOK), "the copy is still stale")
	c.Check(context.Background(), t0.Add(32*time.Hour))
	assert.Equal(t, 1, rec.count(copyProblem), "the copy repeats 6 h after its own message, not the dump's")
	c.Check(context.Background(), t0.Add(34*time.Hour))
	assert.Equal(t, 2, rec.count(copyProblem))
	assert.Equal(t, 1, rec.count(dumpProblem))
}

// TestBackupChecker_DevNoFolderSilent: a dev-like environment without the status folder is silent (one line per
// process, no message); a production-like one alerts both kinds (the folder is not mounted).
func TestBackupChecker_DevNoFolderSilent(t *testing.T) {
	l := captureLog(t)
	missing := filepath.Join(t.TempDir(), "nope")
	rec := &recorder{}
	c := backups.NewChecker(backupCfg(missing), config.EnvDevelopment, rec.notify, backups.Options{})
	checkEvery(c, t0, t0.Add(24*time.Hour))
	assert.Empty(t, rec.all())
	assert.Equal(t, 1, l.count("backup checker: no status folder"))
	assert.Zero(t, l.count("ERROR"))

	prod := backups.NewChecker(backupCfg(missing), config.EnvProduction, rec.notify, backups.Options{})
	checkEvery(prod, t0, t0.Add(24*time.Hour))
	assert.Equal(t, 4, rec.count(dumpProblem))
	assert.Equal(t, 4, rec.count(copyProblem))
	assert.Contains(t, rec.all()[0], "Reason: the status folder is not mounted.")
}

// TestBackupChecker_RunTicksAndStops: Run checks at once, then at every tick, and returns when its context ends.
func TestBackupChecker_RunTicksAndStops(t *testing.T) {
	captureLog(t)
	dir := t.TempDir() // empty: both kinds MISSING
	rec := &recorder{}
	tick := make(chan time.Time)
	clk := t0
	var mu sync.Mutex
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clk
	}
	c := backups.NewChecker(backupCfg(dir), config.EnvProduction, rec.notify, backups.Options{NowForTests: now, TickForTests: tick})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	waitFor(t, "the first check", func() bool { return len(rec.all()) == 2 })
	mu.Lock()
	clk = t0.Add(6 * time.Hour)
	mu.Unlock()
	tick <- clk
	waitFor(t, "the check of the tick", func() bool { return len(rec.all()) == 4 })
	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(bound):
		t.Fatal("Run did not return after its context ended")
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for !cond() {
		require.True(t, time.Now().Before(deadline), "waiting for %s", what)
		time.Sleep(5 * time.Millisecond) // polling a fact of another goroutine
	}
}

// prodConfig is a production-like configuration that passes Validate (the database is the test server's; a
// refused start never connects).
func prodConfig(t *testing.T, tdb *testutil.TestDB) *config.Config {
	t.Helper()
	cfg := *tdb.Config
	cfg.AppEnv = config.EnvProduction
	cfg.JWT.Secret = strings.Repeat("j", 40)
	cfg.Dev.BasicAuthUser = "ops-admin"
	cfg.Dev.BasicAuthPassword = strings.Repeat("p", 20)
	cfg.Database.Password = "not-the-default-password"
	cfg.Database.SSLMode = "require"
	cfg.Redis = config.RedisConfig{}
	cfg.CORS.AllowOrigins = []string{"https://app.example.com"}
	cfg.Backup.Alerts = config.BackupAlertsLogOnly
	require.NoError(t, cfg.Validate(), "the base production config is valid")
	return &cfg
}

// TestBackupChecker_StartRefusalMatrix: the only start refusals are configuration mistakes of a production-like
// environment: BACKUP_ALERTS unset, or telegram without its token, its chat ids or the alert module. Telegram
// being reachable is never asked. A dev-like environment always starts (log-only where telegram cannot be).
func TestBackupChecker_StartRefusalMatrix(t *testing.T) {
	captureLog(t)
	complete := config.AlertConfig{TelegramBotToken: "123:abcdefghijklmnopqrstuvwxyz", TelegramChatIDs: []string{"-1001"}}
	cases := []struct {
		name    string
		env     config.AppEnv
		alerts  config.BackupAlertsMode
		alert   config.AlertConfig
		outlet  bool // the alert module is present
		refused string
		mode    backups.Mode
	}{
		{"prod, unset", config.EnvProduction, config.BackupAlertsUnset, complete, true, "BACKUP_ALERTS must be set", ""},
		{"prod, unset, no module", config.EnvProduction, config.BackupAlertsUnset, config.AlertConfig{}, false, "BACKUP_ALERTS must be set", ""},
		{"prod, off", config.EnvProduction, config.BackupAlertsOff, config.AlertConfig{}, false, "", backups.ModeOff},
		{"prod, log-only", config.EnvProduction, config.BackupAlertsLogOnly, config.AlertConfig{}, false, "", backups.ModeLogOnly},
		{"prod, telegram without a token", config.EnvProduction, config.BackupAlertsTelegram,
			config.AlertConfig{TelegramChatIDs: []string{"-1001"}}, true, "needs ALERT_TELEGRAM_BOT_TOKEN and ALERT_TELEGRAM_CHAT_IDS", ""},
		{"prod, telegram without chat ids", config.EnvProduction, config.BackupAlertsTelegram,
			config.AlertConfig{TelegramBotToken: complete.TelegramBotToken}, true, "needs ALERT_TELEGRAM_BOT_TOKEN and ALERT_TELEGRAM_CHAT_IDS", ""},
		{"prod, telegram without the alert module", config.EnvProduction, config.BackupAlertsTelegram, complete, false, "needs the alert module", ""},
		{"prod, telegram complete", config.EnvProduction, config.BackupAlertsTelegram, complete, true, "", backups.ModeTelegram},
		{"dev, unset", config.EnvDevelopment, config.BackupAlertsUnset, config.AlertConfig{}, true, "", backups.ModeLogOnly},
		{"dev, telegram without a token", config.EnvDevelopment, config.BackupAlertsTelegram, config.AlertConfig{}, true, "", backups.ModeLogOnly},
		{"dev, telegram without the module", config.EnvDevelopment, config.BackupAlertsTelegram, complete, false, "", backups.ModeLogOnly},
		{"testing, off", config.EnvTesting, config.BackupAlertsOff, config.AlertConfig{}, true, "", backups.ModeOff},
		{"testing, telegram complete", config.EnvTesting, config.BackupAlertsTelegram, complete, true, "", backups.ModeTelegram},
	}
	for _, c := range cases {
		cfg := &config.Config{AppEnv: c.env, Alert: c.alert, Backup: config.BackupConfig{Alerts: c.alerts}}
		err := backups.StartCheck(cfg, c.outlet)
		if c.refused != "" {
			require.Error(t, err, c.name)
			assert.Contains(t, err.Error(), c.refused, c.name)
			assert.NotContains(t, err.Error(), complete.TelegramBotToken, "never a value")
			continue
		}
		require.NoError(t, err, c.name)
		mode, line := backups.Decide(cfg, c.outlet)
		assert.Equal(t, c.mode, mode, c.name)
		assert.NotEmpty(t, line, "%s: one start line", c.name)
	}

	// The app refuses in every mode, before it opens anything.
	tdb := testutil.NewTestDB(t)
	for _, mode := range app.Modes() {
		cfg := prodConfig(t, tdb)
		cfg.Backup.Alerts = config.BackupAlertsUnset
		sel, err := app.ParseModes(string(mode))
		require.NoError(t, err, mode)
		a, err := app.New(context.Background(), cfg, sel, app.Options{})
		require.Error(t, err, mode)
		assert.Nil(t, a)
		assert.Contains(t, err.Error(), "BACKUP_ALERTS must be set", mode)
	}
	cfg := prodConfig(t, tdb)
	cfg.Backup.Alerts = config.BackupAlertsTelegram
	_, err := app.New(context.Background(), cfg, httpOnly(t), app.Options{})
	require.Error(t, err)
	// >>> module: alert
	// With the alert module the outlet is there, so the missing token and chat ids are the reason.
	assert.Contains(t, err.Error(), "needs ALERT_TELEGRAM_BOT_TOKEN and ALERT_TELEGRAM_CHAT_IDS")
	// <<< module: alert
}

// httpOnly is the selection of the http mode alone.
func httpOnly(t *testing.T) app.Selection {
	t.Helper()
	sel, err := app.ParseModes(string(app.ModeHTTP))
	require.NoError(t, err)
	return sel
}

// runHTTPApp starts the app in http mode on a free port with cfg and returns its stop (cancel, wait, close).
func runHTTPApp(t *testing.T, cfg *config.Config) (stop func()) {
	t.Helper()
	ready := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	a, err := app.New(ctx, cfg, httpOnly(t), app.Options{HTTPAddr: "127.0.0.1:0", OnReady: func(_ app.Mode, addr string) { ready <- addr }})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("the app ended before it was ready: %v", err)
	case <-time.After(bound):
		t.Fatal("the app was not ready")
	}
	return func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(bound):
			t.Fatal("the app did not stop")
		}
		require.NoError(t, a.Close())
	}
}

// TestBackupChecker_StopsWithApp: the checker starts with the http mode (its start line, its first check) and stops
// with it: after the app stops no goroutine of it is left.
func TestBackupChecker_StopsWithApp(t *testing.T) {
	l := captureLog(t)
	tdb := testutil.NewTestDB(t)
	dir := t.TempDir() // empty: both kinds MISSING, so the first check logs at once
	cfg := *tdb.Config
	cfg.Backup = backupCfg(dir)
	runtime.GC()
	baseline := runtime.NumGoroutine()
	stop := runHTTPApp(t, &cfg)
	waitFor(t, "the start line", func() bool { return l.count("backup checker: started (log lines only)") == 1 })
	waitFor(t, "the first check", func() bool { return l.count("ERROR backup alert: No good") == 2 })
	stop()
	waitFor(t, "the goroutines back to the baseline", func() bool { return runtime.NumGoroutine() <= baseline })
}

// TestBackupChecker_OffStartsNothing: BACKUP_ALERTS=off starts no checker: one start line, no check, no message,
// whatever the status says.
func TestBackupChecker_OffStartsNothing(t *testing.T) {
	l := captureLog(t)
	tdb := testutil.NewTestDB(t)
	dir := t.TempDir() // empty: a running checker would alert both kinds at once
	cfg := *tdb.Config
	cfg.Backup = backupCfg(dir)
	cfg.Backup.Alerts = config.BackupAlertsOff
	stop := runHTTPApp(t, &cfg)
	waitFor(t, "the start line", func() bool { return l.count("backup checker: off (BACKUP_ALERTS=off): not started") == 1 })
	stop()
	assert.Zero(t, l.count("backup alert"), "no check ran")
	assert.Zero(t, l.count("backup checker: started"))
}

// TestBackupChecker_RunStopsBetweenMessages: a check whose message hangs while the app stops sends nothing more
// once its context ended (a send may take its whole deadline; Run must end with the app), and Run returns.
func TestBackupChecker_RunStopsBetweenMessages(t *testing.T) {
	captureLog(t)
	dir := t.TempDir() // empty: both kinds MISSING, two messages due
	var mu sync.Mutex
	calls := 0
	entered := make(chan struct{})
	release := make(chan struct{})
	notify := func(_ context.Context, _ string) {
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			close(entered)
			<-release // the first message hangs, as a send to a blackholed Telegram does
		}
	}
	c := backups.NewChecker(backupCfg(dir), config.EnvProduction, notify, backups.Options{TickForTests: make(chan time.Time)})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	select {
	case <-entered:
	case <-time.After(bound):
		t.Fatal("the first message was never sent")
	}
	cancel()       // the app stops while the first message hangs
	close(release) // the send ends (its own deadline)
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(bound):
		t.Fatal("Run did not return after its context ended")
	}
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, calls, "no message after the context ended")
}
