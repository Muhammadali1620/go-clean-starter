// Package app_test starts every run mode against a test database: each starts, serves and stops
// cleanly, and each refuses a database whose session time zone is not UTC before serving anything.
package app_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/app"
	"new_project/internal/core/config"
	"new_project/internal/core/database"
	"new_project/tests/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// readyBound bounds the wait for a mode to serve (generous: a loaded machine).
const readyBound = 60 * time.Second

// mustParse is the selection of a -mode value the test knows to be valid.
func mustParse(t *testing.T, value string) app.Selection {
	t.Helper()
	sel, err := app.ParseModes(value)
	require.NoError(t, err, value)
	return sel
}

// runningApp is an app started by startApp: every mode serves; stop cancels, waits and closes.
type runningApp struct {
	t      *testing.T
	a      *app.App
	cancel context.CancelFunc
	done   chan error
	ready  map[app.Mode]bool
	addr   string // the HTTP address when http runs
}

// startApp builds the app for the -mode value and runs it until every selected mode is ready.
func startApp(t *testing.T, cfg *config.Config, value string, opts app.Options) *runningApp {
	t.Helper()
	sel := mustParse(t, value)
	type readyEvent struct {
		mode app.Mode
		addr string
	}
	events := make(chan readyEvent, 16)
	userReady := opts.OnReady
	opts.OnReady = func(m app.Mode, addr string) {
		if userReady != nil {
			userReady(m, addr)
		}
		events <- readyEvent{m, addr}
	}
	if opts.HTTPAddr == "" {
		opts.HTTPAddr = "127.0.0.1:0"
	}
	ctx, cancel := context.WithCancel(context.Background())
	a, err := app.New(ctx, cfg, sel, opts)
	if err != nil {
		cancel()
		require.NoError(t, err)
	}
	r := &runningApp{t: t, a: a, cancel: cancel, done: make(chan error, 1), ready: map[app.Mode]bool{}}
	go func() { r.done <- a.Run(ctx) }()
	for len(r.ready) < len(a.Modes) {
		select {
		case e := <-events:
			r.ready[e.mode] = true
			if e.addr != "" {
				r.addr = e.addr
			}
		case err := <-r.done:
			cancel()
			t.Fatalf("-mode %s stopped before every mode was ready: %v", value, err)
		case <-time.After(readyBound):
			cancel()
			t.Fatalf("-mode %s was not ready within %s (ready: %v)", value, readyBound, r.ready)
		}
	}
	return r
}

// stop cancels the run, waits for it (bounded) and closes the app; it returns both errors.
func (r *runningApp) stop() error {
	r.t.Helper()
	r.cancel()
	select {
	case err := <-r.done:
		return errors.Join(err, r.a.Close())
	case <-time.After(readyBound):
		r.t.Fatalf("the app did not stop within %s", readyBound)
		return nil
	}
}

// fakeTelegram answers the Bot API calls the bot makes with empty successes; getUpdates waits a
// little like a long poll.
func fakeTelegram(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			select {
			case <-r.Context().Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
			fmt.Fprint(w, `{"ok":true,"result":[]}`)
		default:
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// modeConfig is the test database's config with what the mode needs: Redis for the worker and
// scheduler, a bot for the bot mode and hybrid (http,bot).
func modeConfig(t *testing.T, tdb *testutil.TestDB, mode app.Mode) *config.Config {
	t.Helper()
	cfg := *tdb.Config
	switch mode {
	case app.ModeTaskWorker, app.ModeScheduler:
		mr := miniredis.RunT(t)
		cfg.Redis = config.RedisConfig{Host: mr.Host(), Port: mr.Port()}
	case app.ModeBot, app.ModeHybrid:
		cfg.Bot = config.BotConfig{Token: "123:test", UpdateMode: config.BotModePolling, APIURL: fakeTelegram(t).URL}
	}
	return &cfg
}

func TestModes_EveryModeStartsServesAndStops(t *testing.T) {
	for _, mode := range app.Modes() {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			tdb := testutil.NewTestDB(t)
			cfg := modeConfig(t, tdb, mode)
			if mode.OneShot() {
				// A one-shot command never serves: it opens the database only and closes cleanly. What
				// it runs (a terminal prompt) is tested with its module.
				a, err := app.New(context.Background(), cfg, mustParse(t, string(mode)), app.Options{HTTPAddr: "127.0.0.1:0"})
				require.NoError(t, err)
				assert.Nil(t, a.Container, "no container for a one-shot command")
				require.NoError(t, a.DB.PingContext(context.Background()))
				require.NoError(t, a.Close())
				return
			}
			r := startApp(t, cfg, string(mode), app.Options{})
			if r.ready[app.ModeHTTP] {
				resp, err := http.Get("http://" + r.addr + "/health")
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				assert.Equal(t, http.StatusOK, resp.StatusCode)
			}
			assert.NoError(t, r.stop(), "a clean stop")
		})
	}
}

// Every mode refuses a database whose session time zone is not UTC, before serving.
func TestModes_EveryModeRefusesANonUTCDatabase(t *testing.T) {
	for _, mode := range app.Modes() {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			tdb := testutil.NewTestDB(t)
			_, err := tdb.DB.ExecContext(context.Background(), "ALTER DATABASE "+tdb.Name+" SET TimeZone = 'Asia/Tashkent'")
			require.NoError(t, err)
			var served atomic.Bool
			_, err = app.New(context.Background(), modeConfig(t, tdb, mode), mustParse(t, string(mode)), app.Options{
				HTTPAddr: "127.0.0.1:0",
				OnReady:  func(app.Mode, string) { served.Store(true) },
			})
			require.Error(t, err)
			assert.True(t, errors.Is(err, database.ErrSessionNotUTC), "%v", err)
			assert.NotContains(t, err.Error(), "Tashkent", "the error names UTC, never the zone")
			assert.False(t, served.Load())
		})
	}
}

func TestModes_UnknownModeAndMissingSettingsAreRefusedBeforeConnecting(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	cfg := *tdb.Config
	cfg.Database.Port = "1" // nothing listens: a refused mode must fail before connecting
	_, err := app.ParseModes("nope")
	require.ErrorContains(t, err, "unknown run mode")
	_, err = app.New(context.Background(), &cfg, app.Selection{Value: "nope", Modes: []app.Mode{"nope"}}, app.Options{})
	require.ErrorContains(t, err, "unknown run mode", "New re-checks a selection built by hand")
	_, err = app.New(context.Background(), &cfg, mustParse(t, string(app.ModeTaskWorker)), app.Options{})
	require.ErrorContains(t, err, "REDIS_HOST")
	_, err = app.New(context.Background(), &cfg, mustParse(t, string(app.ModeBot)), app.Options{})
	require.ErrorContains(t, err, "BOT_TOKEN")
	bad := cfg
	bad.JWT.AccessExpiryMinutes = 1
	_, err = app.New(context.Background(), &bad, mustParse(t, string(app.ModeHTTP)), app.Options{})
	require.ErrorContains(t, err, "JWT_ACCESS_EXPIRY_MINUTES")
}

// The migrator opens the database through the same constructor: it refuses a non-UTC session too.
func TestMigrator_RefusesANonUTCDatabase(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	_, err := tdb.DB.ExecContext(context.Background(), "ALTER DATABASE "+tdb.Name+" SET TimeZone = 'Europe/Moscow'")
	require.NoError(t, err)
	root, err := testutil.RepoRoot()
	require.NoError(t, err)
	cmd := exec.Command("go", "run", "./cmd/migrator", "status")
	cmd.Dir = root
	d := tdb.Config.Database
	cmd.Env = append(cmd.Environ(), "CONTAINER_MODE=1", "APP_ENV=testing",
		"DB_HOST="+d.Host, "DB_PORT="+d.Port, "POSTGRES_USER="+d.User, "POSTGRES_PASSWORD="+d.Password,
		"POSTGRES_DB="+tdb.Name, "DB_SSLMODE="+d.SSLMode)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "%s", out)
	assert.Contains(t, string(out), "time zone must be UTC")
}
