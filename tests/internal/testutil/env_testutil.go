// Package testutil is the integration-test harness: temporary PostgreSQL databases cloned from a migrated
// template, the production DI container wired with fake external boundaries, fixtures, a query counter,
// an HTTP harness and a concurrency helper. Only _test.go files may import it.
package testutil

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"new_project/internal/core/config"
)

const (
	envTestDBHost      = "APP_TEST_DB_HOST"
	envTestDBPort      = "APP_TEST_DB_PORT"
	envTestAllowRemote = "APP_TEST_ALLOW_REMOTE"
	envTestBunDebug    = "APP_TEST_BUNDEBUG"
	envBunDebug        = "BUNDEBUG"
	// envTestCleanupTiming = 1 makes every test database's cleanup log how long its drop took.
	envTestCleanupTiming = "APP_TEST_CLEANUP_TIMING"
	// envTestHarnessTiming = 1 makes every test database's cleanup log all its harness phases (one line).
	envTestHarnessTiming = "APP_TEST_HARNESS_TIMING"

	// envTestAllowDevServer = 1 is the explicit opt-in to run the tests against the dev server.
	envTestAllowDevServer = "APP_TEST_ALLOW_DEV_SERVER"
	// envTestLanes is the machine-wide bound on running tests (lanes); envTestLanesShare the lanes one test
	// process takes; envTestLanesClass the advisory-lock class (harness self-tests only).
	envTestLanes      = "APP_TEST_LANES"
	envTestLanesShare = "APP_TEST_LANES_SHARE"
	envTestLanesClass = "APP_TEST_LANES_CLASS"
	// envTestLanesStall is the stall bound of the lane wait (a Go duration, default 10m); envTestLanesCap its
	// absolute cap (default: -test.timeout minus 5 min, at least half of it). See lanes_testutil.go.
	envTestLanesStall = "APP_TEST_LANES_STALL"
	envTestLanesCap   = "APP_TEST_LANES_CAP"

	// The tests' own throwaway server (docker/docker-compose.local.yml, new_project_db_test).
	defaultTestDBHost = "localhost"
	defaultTestDBPort = "5445"
	// devServerPort is the host port of the dev server (new_project_db_local); the tests never use it unless
	// APP_TEST_ALLOW_DEV_SERVER=1.
	devServerPort = "5443"

	// testPoolSize bounds the connections of every test database pool.
	testPoolSize = 8

	// startDBHint is printed whenever the test server cannot be reached.
	startDBHint = "docker compose -f docker/docker-compose.local.yml up -d postgres-test"
)

var (
	repoRootOnce sync.Once
	repoRoot     string
	repoRootErr  error
)

// RepoRoot returns the repository root (the directory containing go.mod), found by walking up from the
// working directory. Tests run with their package directory as working directory.
func RepoRoot() (string, error) {
	repoRootOnce.Do(func() {
		dir, err := os.Getwd()
		if err != nil {
			repoRootErr = fmt.Errorf("failed to get working directory: %w", err)
			return
		}
		for {
			if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
				repoRoot = dir
				return
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				repoRootErr = fmt.Errorf("go.mod not found above the working directory")
				return
			}
			dir = parent
		}
	})
	return repoRoot, repoRootErr
}

// Fixed behavioural values for tests. Only the database CONNECTION values may come from env/.env
// (they must match the Postgres that docker compose boots from that same file); everything that
// changes behaviour is pinned here so no test outcome depends on the developer's env/.env.
const (
	testAppJWTSecret   = "testutil-jwt-secret-0123456789abcdef0123456789abcdef"
	testAppDevUser     = "testutil-dev-user"
	testAppDevPassword = "testutil-dev-password-0123456789"
	// testAppFirebaseFile never exists: push is disabled unless a test opts in.
	testAppFirebaseFile = "testutil-no-firebase-credentials.json"
)

// TestCORSOrigins are the origins the harness pins (WithCORS route tests use them).
var TestCORSOrigins = []string{"http://localhost:3000", "https://app.example.com"}

// LoadTestConfig loads the application configuration exactly like production (config.Load), after
// pre-loading env/.env.local and env/.env from the repository root so it works from any package
// directory, then pins every behavioural value: APP_ENV is always "testing", the JWT and basic-auth
// secrets are fixed test values, the rate limits, CORS origins, bot and push are the harness's own, and
// only the database host/port, pool sizes and SQL logging are overridden. Credentials are never printed.
func LoadTestConfig() (*config.Config, error) {
	root, err := RepoRoot()
	if err != nil {
		return nil, err
	}

	// database.NewPostgresDB logs by cfg.Database.SQLLog (config.SQLLogModeFor); tests stay quiet
	// unless APP_TEST_BUNDEBUG asks for logging (1 = failed queries, 2 = all queries).
	bunDebug := envOr(envTestBunDebug, "0")
	if err := os.Setenv(envBunDebug, bunDebug); err != nil {
		return nil, fmt.Errorf("failed to set %s: %w", envBunDebug, err)
	}

	// Already set variables keep precedence; missing files are fine (the defaults apply). A file that
	// does not parse fails every test with its name, never its content.
	if problems := config.LoadEnvFiles(filepath.Join(root, "env", ".env.local"), filepath.Join(root, "env", ".env")); len(problems) > 0 {
		return nil, fmt.Errorf("env files: %s", strings.Join(problems, "; "))
	}

	cfg := config.FromEnv()

	cfg.AppEnv = config.EnvTesting
	cfg.JWT.Secret = testAppJWTSecret
	cfg.JWT.AccessExpiryMinutes = config.DefaultJWTAccessExpiryMinutes
	cfg.JWT.RefreshExpiryDays = config.DefaultJWTRefreshExpiryDays
	cfg.Dev.BasicAuthUser = testAppDevUser
	cfg.Dev.BasicAuthPassword = testAppDevPassword
	cfg.EnableDevEndpoints = false
	cfg.AllowSchemaDown = false
	cfg.Server.RateLimit = config.RateLimitConfig{
		UserRPS: config.DefaultRateLimitUserRPS, UserBurst: config.DefaultRateLimitUserBurst,
		IPRPS: config.DefaultRateLimitIPRPS, IPBurst: config.DefaultRateLimitIPBurst,
	}
	cfg.CORS.AllowOrigins = append([]string(nil), TestCORSOrigins...)
	cfg.Bot = config.BotConfig{UpdateMode: config.BotModePolling}
	cfg.FirebaseCredentialsFile = testAppFirebaseFile
	// Redis is a miniredis per app (NewApp); a developer's Redis is never touched.
	cfg.Redis = config.RedisConfig{}
	// Uploads go to a folder of this test process, removed by Main at exit.
	cfg.UploadDir = testUploadDir()

	cfg.Database.Host = envOr(envTestDBHost, defaultTestDBHost)
	cfg.Database.Port = envOr(envTestDBPort, defaultTestDBPort)
	cfg.Database.MaxOpenConns = testPoolSize
	cfg.Database.MaxIdleConns = testPoolSize
	cfg.Database.SQLLog = config.SQLLogModeFor(config.EnvTesting, bunDebug)

	if err := checkLoopbackHost(cfg.Database.Host, os.Getenv(envTestAllowRemote) == "1"); err != nil {
		return nil, err
	}
	// The same validation every run mode does: a malformed setting in env/.env fails the tests by
	// name instead of running them with a silently different value.
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("test configuration: %w", err)
	}

	return cfg, nil
}

// TestDevBasicAuth returns the harness's fixed developer basic-auth credentials for route tests.
func TestDevBasicAuth() (user, password string) {
	return testAppDevUser, testAppDevPassword
}

// checkLoopbackHost refuses non-loopback database hosts unless remote use is explicitly allowed.
func checkLoopbackHost(host string, allowRemote bool) error {
	if allowRemote {
		return nil
	}
	h := strings.Trim(host, "[]")
	if h == "localhost" {
		return nil
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("refusing to run tests against non-loopback database host %q; set %s=1 to allow it",
		host, envTestAllowRemote)
}

// devServerRefusal refuses the dev server unless APP_TEST_ALLOW_DEV_SERVER=1: the target port is the dev
// server's, or the server holds the application database (POSTGRES_DB), which the test server never has.
func devServerRefusal(host, port string, holdsAppDB bool, appDB string, allow bool) error {
	if allow {
		return nil
	}
	if port == devServerPort {
		return fmt.Errorf("refusing to run tests against the dev server (port %s); the tests use their own server "+
			"on port %s (start it with: %s); set %s=1 to use the dev server anyway",
			devServerPort, defaultTestDBPort, startDBHint, envTestAllowDevServer)
	}
	if holdsAppDB {
		return fmt.Errorf("refusing to run tests against %s:%s: it holds the application database %q, so it is a dev "+
			"server; set %s=1 to use it anyway", host, port, appDB, envTestAllowDevServer)
	}
	return nil
}

// cleanupTimingFromEnv reports whether APP_TEST_CLEANUP_TIMING asks for the per-database drop timing.
func cleanupTimingFromEnv() bool {
	return os.Getenv(envTestCleanupTiming) == "1"
}

// harnessTimingFromEnv reports whether APP_TEST_HARNESS_TIMING asks for the per-database phase timing.
func harnessTimingFromEnv() bool {
	return os.Getenv(envTestHarnessTiming) == "1"
}

func envOr(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

// testUploadDir is the upload folder of this test process (outside the repository).
func testUploadDir() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("app-test-uploads-%d", os.Getpid()))
}
