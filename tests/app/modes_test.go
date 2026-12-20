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
// scheduler, a bot for the bot and hybrid modes.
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
			ready := make(chan string, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			a, err := app.New(ctx, cfg, mode, app.Options{
				HTTPAddr: "127.0.0.1:0",
				OnReady:  func(_ app.Mode, addr string) { ready <- addr },
			})
			require.NoError(t, err)
			if mode.OneShot() {
				// A one-shot command never serves: it opens the database only and closes cleanly. What
				// it runs (a terminal prompt) is tested with its module.
				assert.Nil(t, a.Container, "no container for a one-shot command")
				require.NoError(t, a.DB.PingContext(ctx))
				require.NoError(t, a.Close())
				return
			}
			done := make(chan error, 1)
			go func() { done <- a.Run(ctx) }()

			var addr string
			select {
			case addr = <-ready:
			case err := <-done:
				t.Fatalf("%s stopped before it was ready: %v", mode, err)
			case <-time.After(readyBound):
				t.Fatalf("%s was not ready within %s", mode, readyBound)
			}
			if mode == app.ModeHTTP || mode == app.ModeHybrid {
				resp, err := http.Get("http://" + addr + "/health")
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				assert.Equal(t, http.StatusOK, resp.StatusCode)
			}
			cancel()
			select {
			case err := <-done:
				assert.NoError(t, err, "a clean stop")
			case <-time.After(readyBound):
				t.Fatalf("%s did not stop within %s", mode, readyBound)
			}
			require.NoError(t, a.Close())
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
			_, err = app.New(context.Background(), modeConfig(t, tdb, mode), mode, app.Options{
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
	_, err := app.New(context.Background(), &cfg, "nope", app.Options{})
	require.ErrorContains(t, err, "unknown run mode")
	_, err = app.New(context.Background(), &cfg, app.ModeTaskWorker, app.Options{})
	require.ErrorContains(t, err, "REDIS_HOST")
	_, err = app.New(context.Background(), &cfg, app.ModeBot, app.Options{})
	require.ErrorContains(t, err, "BOT_TOKEN")
	bad := cfg
	bad.JWT.AccessExpiryMinutes = 1
	_, err = app.New(context.Background(), &bad, app.ModeHTTP, app.Options{})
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
