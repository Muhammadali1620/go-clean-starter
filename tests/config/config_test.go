// Package config_test checks the configuration: fail-closed environments, strict parsing, every
// default secret refused in production, validation messages that name variables and never values.
// It runs without a database (no testutil.Main).
package config_test

import (
	"crypto/tls"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
)

func TestNormalizeAppEnv_UnsetAndTyposAreProductionLike(t *testing.T) {
	t.Parallel()
	cases := map[string]config.AppEnv{
		"": config.EnvProduction, "  ": config.EnvProduction, "Development": config.EnvDevelopment,
		" TESTING ": config.EnvTesting, "prod": "prod", "developement": "developement",
	}
	for in, want := range cases {
		assert.Equal(t, want, config.NormalizeAppEnv(in), in)
	}
	for _, dev := range []config.AppEnv{config.EnvDevelopment, config.EnvTesting, "DEVELOPMENT"} {
		assert.True(t, config.IsDevLikeEnv(dev), dev)
		assert.False(t, config.IsProductionLike(dev), dev)
	}
	for _, prod := range []config.AppEnv{config.EnvProduction, "", "staging", "developement", "dev"} {
		assert.True(t, config.IsProductionLike(prod), prod)
	}
}

func TestSQLLogModeFor_ProductionIsAlwaysOff(t *testing.T) {
	t.Parallel()
	assert.Equal(t, config.SQLLogOff, config.SQLLogModeFor(config.EnvProduction, "2"))
	assert.Equal(t, config.SQLLogOff, config.SQLLogModeFor("", "1"))
	assert.Equal(t, config.SQLLogVerbose, config.SQLLogModeFor(config.EnvDevelopment, ""))
	assert.Equal(t, config.SQLLogVerbose, config.SQLLogModeFor(config.EnvDevelopment, "2"))
	assert.Equal(t, config.SQLLogErrors, config.SQLLogModeFor(config.EnvTesting, "1"))
	assert.Equal(t, config.SQLLogOff, config.SQLLogModeFor(config.EnvDevelopment, "0"))
}

func TestParseEnvFlag_StrictValues(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]bool{"true": true, "1": true, " TRUE ": true, "false": false, "0": false, "": false} {
		on, ok := config.ParseEnvFlag(in)
		assert.True(t, ok, in)
		assert.Equal(t, want, on, in)
	}
	for _, bad := range []string{"yes", "on", "enable", "2", "ture"} {
		on, ok := config.ParseEnvFlag(bad)
		assert.False(t, ok, bad)
		assert.False(t, on, bad)
	}
	assert.Equal(t, 7, config.ParseStrictIntSetting(" 7 ", 1))
	assert.Equal(t, 1, config.ParseStrictIntSetting("", 1))
	assert.Equal(t, config.InvalidIntSetting, config.ParseStrictIntSetting("7s", 1))
}

// productionConfig is a valid production configuration: every secret set and strong.
func productionConfig() *config.Config {
	cfg := config.FromEnv()
	cfg.AppEnv = config.EnvProduction
	cfg.JWT.Secret = strings.Repeat("j", 40)
	cfg.Dev.BasicAuthUser = "ops"
	cfg.Dev.BasicAuthPassword = strings.Repeat("p", 20)
	cfg.Database.Password = "a-strong-database-password"
	cfg.Database.SSLMode = "require"
	cfg.Redis = config.RedisConfig{Host: "redis", Port: "6379", Password: "a-redis-password"}
	cfg.CORS.AllowOrigins = []string{"https://app.example.com"}
	cfg.Bot = config.BotConfig{UpdateMode: config.BotModePolling}
	return cfg
}

// The secret values set in productionConfig; a validation message must never contain one.
var productionSecretValues = []string{strings.Repeat("j", 40), strings.Repeat("p", 20), "a-strong-database-password", "a-redis-password"}

func TestValidate_ProductionNeedsEverySecret(t *testing.T) {
	t.Parallel()
	require.NoError(t, productionConfig().Validate())
	cases := []struct {
		name    string
		mutate  func(c *config.Config)
		mention string
	}{
		{"default JWT secret", func(c *config.Config) { c.JWT.Secret = config.DefaultJWTSecret }, "JWT_SECRET"},
		{"empty JWT secret", func(c *config.Config) { c.JWT.Secret = "" }, "JWT_SECRET"},
		{"short JWT secret", func(c *config.Config) { c.JWT.Secret = "short-secret" }, "JWT_SECRET"},
		{"default dev user", func(c *config.Config) { c.Dev.BasicAuthUser = config.DefaultDevUser }, "DEV_USER"},
		{"default dev password", func(c *config.Config) { c.Dev.BasicAuthPassword = config.DefaultDevPassword }, "DEV_PASSWORD"},
		{"short dev password", func(c *config.Config) { c.Dev.BasicAuthPassword = "short" }, "DEV_PASSWORD"},
		{"default DB password", func(c *config.Config) { c.Database.Password = config.DefaultPostgresPassword }, "POSTGRES_PASSWORD"},
		{"plaintext DB", func(c *config.Config) { c.Database.SSLMode = "disable" }, "DB_SSLMODE"},
		{"Redis without password", func(c *config.Config) { c.Redis.Password = "" }, "REDIS_PASSWORD"},
		{"CORS star", func(c *config.Config) { c.CORS.AllowOrigins = []string{"https://a.example.com", "*"} }, "CORS_ALLOW_ORIGINS"},
		{"CORS empty", func(c *config.Config) { c.CORS.AllowOrigins = nil }, "CORS_ALLOW_ORIGINS"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := productionConfig()
			tc.mutate(cfg)
			err := cfg.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.mention)
			for _, secret := range productionSecretValues {
				assert.NotContains(t, err.Error(), secret, "a validation message never carries a value")
			}
		})
	}
}

func TestValidate_DevLikePassesWithEveryDefault(t *testing.T) {
	t.Parallel()
	for _, env := range []config.AppEnv{config.EnvDevelopment, config.EnvTesting} {
		cfg := config.FromEnv()
		cfg.AppEnv = env
		cfg.JWT.Secret = config.DefaultJWTSecret
		cfg.Dev = config.DevConfig{BasicAuthUser: config.DefaultDevUser, BasicAuthPassword: config.DefaultDevPassword}
		cfg.Database.Password = config.DefaultPostgresPassword
		cfg.Database.SSLMode = "disable"
		cfg.CORS.AllowOrigins = []string{"*"}
		cfg.Bot = config.BotConfig{UpdateMode: config.BotModePolling}
		cfg.Redis.Password = ""
		assert.NoError(t, cfg.Validate(), env)
	}
}

func TestValidate_AggregatesEveryProblem(t *testing.T) {
	t.Parallel()
	cfg := productionConfig()
	cfg.JWT.Secret = ""
	cfg.Dev.BasicAuthPassword = ""
	cfg.Server.Port = "80a"
	err := cfg.Validate()
	require.Error(t, err)
	for _, name := range []string{"JWT_SECRET", "DEV_PASSWORD", "PORT"} {
		assert.Contains(t, err.Error(), name)
	}
}

func TestValidate_NumbersTimeoutsAndPorts(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		mutate  func(c *config.Config)
		mention string
	}{
		{"malformed int", func(c *config.Config) { c.Server.RateLimit.IPRPS = config.InvalidIntSetting }, "RATE_LIMIT_IP_RPS"},
		{"write timeout below the longest handler", func(c *config.Config) {
			c.Server.HTTP.WriteTimeoutSeconds = config.LongestHandlerSeconds
		}, "HTTP_WRITE_TIMEOUT_SECONDS"},
		{"read below header", func(c *config.Config) {
			c.Server.HTTP.ReadHeaderTimeoutSeconds = 30
			c.Server.HTTP.ReadTimeoutSeconds = 10
		}, "HTTP_READ_TIMEOUT_SECONDS"},
		{"statement timeout under the longest SET LOCAL bound", func(c *config.Config) {
			c.Database.StatementTimeoutSeconds = config.LongestServerStatementBoundSeconds
		}, "DB_STATEMENT_TIMEOUT_SECONDS"},
		{"read timeout not above the statement timeout", func(c *config.Config) {
			c.Database.ReadTimeoutSeconds = c.Database.StatementTimeoutSeconds
		}, "DB_READ_TIMEOUT_SECONDS"},
		{"port with a sign", func(c *config.Config) { c.Server.Port = "+80" }, "PORT"},
		{"DB port out of range", func(c *config.Config) { c.Database.Port = "70000" }, "DB_PORT"},
		{"body size", func(c *config.Config) { c.Server.MaxBodySize = "lots" }, "MAX_BODY_SIZE"},
		{"access token lifetime", func(c *config.Config) { c.JWT.AccessExpiryMinutes = 2 }, "JWT_ACCESS_EXPIRY_MINUTES"},
		{"bot mode", func(c *config.Config) { c.Bot = config.BotConfig{Token: "1:x", UpdateMode: "push"} }, "BOT_UPDATE_MODE"},
		{"webhook without secret", func(c *config.Config) {
			c.Bot = config.BotConfig{Token: "1:x", UpdateMode: config.BotModeWebhook, WebhookURL: "https://x.example.com/api/v1/tg/webhook"}
		}, "BOT_WEBHOOK_SECRET_TOKEN"},
		{"bot API URL", func(c *config.Config) {
			c.Bot = config.BotConfig{Token: "1:x", UpdateMode: config.BotModePolling, APIURL: "ftp://x"}
		}, "BOT_API_URL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, env := range []config.AppEnv{config.EnvDevelopment, config.EnvProduction} {
				cfg := productionConfig()
				cfg.AppEnv = env
				tc.mutate(cfg)
				err := cfg.Validate()
				require.Error(t, err, env)
				assert.Contains(t, err.Error(), tc.mention, env)
			}
		})
	}
}

// The timeout chain holds with the built-in defaults: handler < write timeout; every SET LOCAL
// bound < the statement timeout < the driver read timeout.
func TestDefaults_TimeoutChainHolds(t *testing.T) {
	t.Parallel()
	assert.Greater(t, config.DefaultHTTPWriteTimeoutSeconds, config.MinHTTPWriteTimeoutSeconds-1)
	assert.GreaterOrEqual(t, config.DefaultDBStatementTimeoutSeconds, config.LongestServerStatementBoundSeconds+config.DBTimeoutMarginSeconds)
	assert.GreaterOrEqual(t, config.DefaultDBReadTimeoutSeconds, config.DefaultDBStatementTimeoutSeconds+config.DBTimeoutMarginSeconds)
}

func TestFromEnv_MalformedSettingsFailByName(t *testing.T) {
	// Not parallel: it sets process environment variables.
	for name, value := range map[string]string{
		"ENABLE_DEV_ENDPOINTS": "yes", "ALLOW_SCHEMA_DOWN": "on", "RATE_LIMIT_USER_RPS": "fast",
		"DB_STATEMENT_TIMEOUT_SECONDS": "45s", "JWT_ACCESS_EXPIRY_MINUTES": "1h",
	} {
		t.Setenv(name, value)
	}
	err := config.FromEnv().Validate()
	require.Error(t, err)
	for _, name := range []string{"ENABLE_DEV_ENDPOINTS", "ALLOW_SCHEMA_DOWN", "RATE_LIMIT_USER_RPS", "DB_STATEMENT_TIMEOUT_SECONDS", "JWT_ACCESS_EXPIRY_MINUTES"} {
		assert.Contains(t, err.Error(), name)
	}
	assert.NotContains(t, err.Error(), "fast")
}

func TestDevEndpointsEnabled(t *testing.T) {
	t.Parallel()
	cfg := productionConfig()
	assert.False(t, cfg.DevEndpointsEnabled())
	assert.Empty(t, cfg.StartupWarnings())
	cfg.EnableDevEndpoints = true
	assert.True(t, cfg.DevEndpointsEnabled())
	require.Len(t, cfg.StartupWarnings(), 1, "forcing dev routes on in production is warned at start")
	assert.Contains(t, cfg.StartupWarnings()[0], "ENABLE_DEV_ENDPOINTS")
	cfg.AppEnv = config.EnvDevelopment
	cfg.EnableDevEndpoints = false
	assert.True(t, cfg.DevEndpointsEnabled())
}

func TestLoadEnvFiles_MissingIsFineMalformedIsNamed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.env")
	require.NoError(t, os.WriteFile(bad, []byte("A='unterminated\n"), 0o600))
	problems := config.LoadEnvFiles(filepath.Join(dir, "missing.env"), bad)
	require.Len(t, problems, 1)
	assert.Contains(t, problems[0], "bad.env")
	assert.NotContains(t, problems[0], "unterminated")
}

// Every variable the config package reads is documented in env/.env.example.
func TestEnvExample_ListsEverySetting(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	read := settingNames(t, filepath.Join(root, "internal", "core", "config"))
	require.Greater(t, len(read), 30, "the scan must see the settings")
	raw, err := os.ReadFile(filepath.Join(root, "env", ".env.example"))
	require.NoError(t, err)
	var missing []string
	for _, name := range read {
		if !strings.Contains(string(raw), name+"=") {
			missing = append(missing, name)
		}
	}
	assert.Empty(t, missing, "settings missing from env/.env.example")
}

// settingNames returns the environment variable names read by the config package: the first
// string argument of GetEnv, getEnv*, os.Getenv and os.LookupEnv calls.
func settingNames(t *testing.T, dir string) []string {
	t.Helper()
	fset := token.NewFileSet()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	require.NoError(t, err)
	seen := map[string]bool{}
	for _, p := range files {
		f, err := parser.ParseFile(fset, p, nil, 0)
		require.NoError(t, err)
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			name := ""
			switch fn := call.Fun.(type) {
			case *ast.Ident:
				name = fn.Name
			case *ast.SelectorExpr:
				name = fn.Sel.Name
			}
			if !strings.HasPrefix(name, "GetEnv") && !strings.HasPrefix(name, "getEnv") && name != "Getenv" && name != "LookupEnv" {
				return true
			}
			if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if v, err := strconv.Unquote(lit.Value); err == nil && v == strings.ToUpper(v) {
					seen[v] = true
				}
			}
			return true
		})
	}
	var out []string
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, parent, dir, "go.mod not found")
		dir = parent
	}
}

// REDIS_TLS: off by default (no TLS configuration), on means TLS 1.2 or newer with the certificate checked for
// REDIS_HOST, and a malformed value refuses the start by name.
func TestRedisTLS_FlagAndConfig(t *testing.T) {
	t.Setenv("REDIS_HOST", "redis.example.com")
	for _, off := range []string{"", "false", "0"} {
		t.Setenv("REDIS_TLS", off)
		cfg := config.FromEnv()
		assert.Nil(t, cfg.Redis.TLSConfig(), "REDIS_TLS=%q", off)
		assert.NoError(t, cfg.ValidateFlags(), "REDIS_TLS=%q", off)
	}
	t.Setenv("REDIS_TLS", "true")
	cfg := config.FromEnv()
	require.NoError(t, cfg.ValidateFlags())
	tlsConfig := cfg.Redis.TLSConfig()
	require.NotNil(t, tlsConfig)
	assert.EqualValues(t, tls.VersionTLS12, tlsConfig.MinVersion)
	assert.Equal(t, "redis.example.com", tlsConfig.ServerName)
	assert.False(t, tlsConfig.InsecureSkipVerify)
	assert.Nil(t, tlsConfig.RootCAs, "the system's trusted roots")

	t.Setenv("REDIS_TLS", "yes")
	cfg = config.FromEnv()
	assert.ErrorContains(t, cfg.ValidateFlags(), "REDIS_TLS must be true, false, 1 or 0")
	assert.ErrorContains(t, cfg.Validate(), "REDIS_TLS")
}
