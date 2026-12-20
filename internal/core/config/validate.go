package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/labstack/gommon/bytes"
)

// Minimum secret lengths in a production-like environment.
const (
	minJWTSecretLen   = 32
	minDevPasswordLen = 16
)

// Validate runs every configuration check and joins the failures into one error that names
// every offending variable. Messages contain variable names only, never values. A dev-like
// environment passes the secret checks (the built-in defaults stay usable); the number, flag and
// shape checks run everywhere. Every run mode calls it before connecting to anything.
func (c *Config) Validate() error {
	return errors.Join(
		c.ValidateEnvFiles(),
		c.ValidateDatabase(),
		c.ValidateInfra(),
		c.ValidateNumbers(),
		c.ValidateAuth(),
		c.ValidateDevAuth(),
		c.ValidateBot(),
		c.ValidateAlerts(),
		c.ValidateBackups(),
		c.ValidateWS(),
		c.ValidateFlags(),
	)
}

// ValidateEnvFiles refuses an env file that exists but could not be parsed.
func (c *Config) ValidateEnvFiles() error {
	return joinProblems(c.envFileProblems)
}

// ValidateFlags refuses, everywhere, a boolean variable Load could not parse. The migrator runs
// it too (ALLOW_SCHEMA_DOWN is its flag).
func (c *Config) ValidateFlags() error {
	var problems []string
	for _, name := range c.invalidFlags {
		problems = append(problems, name+" must be true, false, 1 or 0")
	}
	return joinProblems(problems)
}

// validPort reports whether s is a port number from 1 to 65535, digits only.
func validPort(s string) bool {
	if s == "" || strings.TrimLeft(s, "0123456789") != "" {
		return false
	}
	port, err := strconv.Atoi(s)
	return err == nil && port >= 1 && port <= 65535
}

// encryptedSSLModes are the DB_SSLMODE values that always encrypt the connection.
var encryptedSSLModes = map[string]bool{"require": true, "verify-ca": true, "verify-full": true}

// ValidateDatabase refuses, in a production-like environment, a POSTGRES_PASSWORD that is unset
// or the built-in default and a DB_SSLMODE that does not encrypt; everywhere it checks the
// database timeout chain. The migrator runs only this check and ValidateFlags.
func (c *Config) ValidateDatabase() error {
	problems := c.dbTimeoutProblems()
	if IsProductionLike(c.AppEnv) {
		if isUnsetOrDefault(c.Database.Password, DefaultPostgresPassword) {
			problems = append(problems, "POSTGRES_PASSWORD is unset or uses the built-in default")
		}
		if !encryptedSSLModes[strings.ToLower(strings.TrimSpace(c.Database.SSLMode))] {
			problems = append(problems, "DB_SSLMODE must be require, verify-ca or verify-full in a production-like environment")
		}
	}
	return joinProblems(problems)
}

// Upper bounds of the database timeouts, in seconds.
const (
	maxDBTimeoutSeconds     = 3600
	maxDBDialTimeoutSeconds = 300
)

// dbTimeoutProblems checks the chain: the default statement timeout is above every explicit SET
// LOCAL bound by the margin, and the driver read timeout is above the statement timeout by the
// margin.
func (c *Config) dbTimeoutProblems() []string {
	d := c.Database
	var problems []string
	margin := DBTimeoutMarginSeconds
	minStatement := LongestServerStatementBoundSeconds + margin
	maxStatement := maxDBTimeoutSeconds - margin
	if d.StatementTimeoutSeconds < minStatement || d.StatementTimeoutSeconds > maxStatement {
		problems = append(problems, fmt.Sprintf("DB_STATEMENT_TIMEOUT_SECONDS must be an integer from %d to %d", minStatement, maxStatement))
	}
	minRead := minStatement + margin
	if d.StatementTimeoutSeconds >= minStatement && d.StatementTimeoutSeconds <= maxStatement {
		minRead = d.StatementTimeoutSeconds + margin
	}
	if d.ReadTimeoutSeconds < minRead || d.ReadTimeoutSeconds > maxDBTimeoutSeconds {
		problems = append(problems, fmt.Sprintf("DB_READ_TIMEOUT_SECONDS must be an integer from %d (DB_STATEMENT_TIMEOUT_SECONDS plus %d) to %d", minRead, margin, maxDBTimeoutSeconds))
	}
	if d.WriteTimeoutSeconds < 1 || d.WriteTimeoutSeconds > maxDBTimeoutSeconds {
		problems = append(problems, fmt.Sprintf("DB_WRITE_TIMEOUT_SECONDS must be an integer from 1 to %d", maxDBTimeoutSeconds))
	}
	if d.DialTimeoutSeconds < 1 || d.DialTimeoutSeconds > maxDBDialTimeoutSeconds {
		problems = append(problems, fmt.Sprintf("DB_DIAL_TIMEOUT_SECONDS must be an integer from 1 to %d", maxDBDialTimeoutSeconds))
	}
	return problems
}

// ValidateInfra refuses, in a production-like environment, a configured Redis without a
// password and CORS origins that are not an explicit list without "*".
func (c *Config) ValidateInfra() error {
	if IsDevLikeEnv(c.AppEnv) {
		return nil
	}
	var problems []string
	if c.Redis.Enabled() && c.Redis.Password == "" {
		problems = append(problems, "REDIS_PASSWORD must be set in a production-like environment")
	}
	if len(c.CORS.AllowOrigins) == 0 {
		problems = append(problems, "CORS_ALLOW_ORIGINS must list the allowed origins explicitly")
	}
	for _, origin := range c.CORS.AllowOrigins {
		if strings.TrimSpace(origin) == "*" {
			problems = append(problems, "CORS_ALLOW_ORIGINS must not contain *")
			break
		}
	}
	return joinProblems(problems)
}

// Bounds of the integer settings checked by ValidateNumbers.
const (
	maxRateLimitRPS   = 100000
	maxRateLimitBurst = 1000000
	maxDBPoolConns    = 10000
	maxDBConnMinutes  = 10080
	maxRedisDB        = 15
)

// ValidateNumbers checks every integer, port and size setting, everywhere: a value Load could
// not parse is InvalidIntSetting and fails here by name.
func (c *Config) ValidateNumbers() error {
	var problems []string
	for _, setting := range []struct {
		name     string
		value    int
		min, max int
	}{
		{"JWT_ACCESS_EXPIRY_MINUTES", c.JWT.AccessExpiryMinutes, MinJWTAccessExpiryMinutes, MaxJWTAccessExpiryMinutes},
		{"JWT_REFRESH_EXPIRY_DAYS", c.JWT.RefreshExpiryDays, 1, MaxJWTRefreshExpiryDays},
		{"AUTH_LOGIN_IP_MAX_FAILURES", c.Auth.LoginIPMaxFailures, 1, MaxAuthLoginIPMaxFailures},
		{"AUTH_LOGIN_IP_WINDOW_MINUTES", c.Auth.LoginIPWindowMinutes, 1, MaxAuthLoginIPWindowMinutes},
		{"AUTH_REGISTER_IP_PER_HOUR", c.Auth.RegisterIPPerHour, 1, MaxAuthRegisterIPPerHour},
		{"HTTP_READ_HEADER_TIMEOUT_SECONDS", c.Server.HTTP.ReadHeaderTimeoutSeconds, 1, maxHTTPReadHeaderTimeoutSec},
		{"HTTP_READ_TIMEOUT_SECONDS", c.Server.HTTP.ReadTimeoutSeconds, 1, maxHTTPTimeoutSeconds},
		{"HTTP_WRITE_TIMEOUT_SECONDS", c.Server.HTTP.WriteTimeoutSeconds, MinHTTPWriteTimeoutSeconds, maxHTTPTimeoutSeconds},
		{"HTTP_IDLE_TIMEOUT_SECONDS", c.Server.HTTP.IdleTimeoutSeconds, 1, maxHTTPTimeoutSeconds},
		{"RATE_LIMIT_USER_RPS", c.Server.RateLimit.UserRPS, 1, maxRateLimitRPS},
		{"RATE_LIMIT_USER_BURST", c.Server.RateLimit.UserBurst, 1, maxRateLimitBurst},
		{"RATE_LIMIT_IP_RPS", c.Server.RateLimit.IPRPS, 1, maxRateLimitRPS},
		{"RATE_LIMIT_IP_BURST", c.Server.RateLimit.IPBurst, 1, maxRateLimitBurst},
		{"DB_MAX_OPEN_CONNS", c.Database.MaxOpenConns, 1, maxDBPoolConns},
		{"DB_MAX_IDLE_CONNS", c.Database.MaxIdleConns, 0, maxDBPoolConns},
		{"DB_CONN_MAX_LIFETIME_MINUTES", c.Database.ConnMaxLifetimeMinutes, 0, maxDBConnMinutes},
		{"DB_CONN_MAX_IDLE_TIME_MINUTES", c.Database.ConnMaxIdleTimeMinutes, 0, maxDBConnMinutes},
		{"REDIS_DB", c.Redis.DB, 0, maxRedisDB},
	} {
		if setting.value < setting.min || setting.value > setting.max {
			problems = append(problems, fmt.Sprintf("%s must be an integer from %d to %d", setting.name, setting.min, setting.max))
		}
	}
	h := c.Server.HTTP
	if h.ReadHeaderTimeoutSeconds >= 1 && h.ReadHeaderTimeoutSeconds <= maxHTTPReadHeaderTimeoutSec &&
		h.ReadTimeoutSeconds >= 1 && h.ReadTimeoutSeconds <= maxHTTPTimeoutSeconds && h.ReadTimeoutSeconds < h.ReadHeaderTimeoutSeconds {
		problems = append(problems, "HTTP_READ_TIMEOUT_SECONDS must not be shorter than HTTP_READ_HEADER_TIMEOUT_SECONDS")
	}
	ports := []struct{ name, value string }{{"PORT", c.Server.Port}, {"DB_PORT", c.Database.Port}}
	if c.Redis.Enabled() {
		ports = append(ports, struct{ name, value string }{"REDIS_PORT", c.Redis.Port})
	}
	for _, p := range ports {
		if !validPort(p.value) {
			problems = append(problems, p.name+" must be a port number from 1 to 65535")
		}
	}
	if n, err := bytes.Parse(c.Server.MaxBodySize); err != nil || n < 1 {
		problems = append(problems, "MAX_BODY_SIZE must be a size such as 10M")
	}
	return joinProblems(problems)
}

// ValidateAuth checks the JWT signing secret in a production-like environment.
func (c *Config) ValidateAuth() error {
	if IsDevLikeEnv(c.AppEnv) {
		return nil
	}
	switch {
	case isUnsetOrDefault(c.JWT.Secret, DefaultJWTSecret):
		return errors.New("JWT_SECRET is unset or uses the built-in default")
	case len(c.JWT.Secret) < minJWTSecretLen:
		return fmt.Errorf("JWT_SECRET is shorter than %d characters", minJWTSecretLen)
	}
	return nil
}

// ValidateDevAuth checks the dev-route basic-auth credentials in a production-like environment.
func (c *Config) ValidateDevAuth() error {
	if IsDevLikeEnv(c.AppEnv) {
		return nil
	}
	var problems []string
	if isUnsetOrDefault(c.Dev.BasicAuthUser, DefaultDevUser) {
		problems = append(problems, "DEV_USER is unset or uses the built-in default")
	}
	switch {
	case isUnsetOrDefault(c.Dev.BasicAuthPassword, DefaultDevPassword):
		problems = append(problems, "DEV_PASSWORD is unset or uses the built-in default")
	case len(c.Dev.BasicAuthPassword) < minDevPasswordLen:
		problems = append(problems, fmt.Sprintf("DEV_PASSWORD is shorter than %d characters", minDevPasswordLen))
	}
	return joinProblems(problems)
}

// botSecretTokenPattern is Telegram's secret_token alphabet and length.
var botSecretTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,256}$`)

// ValidateBot checks the optional bot, everywhere: the update mode is polling or webhook, and
// webhook mode needs a public URL and a secret token (16 to 256 of A-Z, a-z, 0-9, _ and -), so an
// unauthenticated webhook can never be mounted.
func (c *Config) ValidateBot() error {
	if !c.Bot.Enabled() {
		return nil
	}
	var problems []string
	switch c.Bot.UpdateMode {
	case BotModePolling:
	case BotModeWebhook:
		if c.Bot.WebhookURL == "" {
			problems = append(problems, "BOT_WEBHOOK_URL must be set in webhook mode")
		}
		if !botSecretTokenPattern.MatchString(c.Bot.WebhookSecretToken) {
			problems = append(problems, "BOT_WEBHOOK_SECRET_TOKEN must be 16 to 256 characters of A-Z, a-z, 0-9, _ and - in webhook mode")
		}
	default:
		problems = append(problems, "BOT_UPDATE_MODE must be polling or webhook")
	}
	if c.Bot.APIURL != "" {
		if u, err := url.Parse(c.Bot.APIURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			problems = append(problems, "BOT_API_URL must be an http or https URL")
		}
	}
	return joinProblems(problems)
}

// isUnsetOrDefault treats an empty value and the built-in default alike: after Load an unset
// variable carries the default, so both must fail in production.
func isUnsetOrDefault(value, builtinDefault string) bool {
	return value == "" || value == builtinDefault
}

func joinProblems(problems []string) error {
	if len(problems) == 0 {
		return nil
	}
	return errors.New(strings.Join(problems, "; "))
}
