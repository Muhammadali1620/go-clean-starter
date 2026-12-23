package config

import (
	"crypto/tls"
	"errors"
	"io/fs"
	"log"
	"os"
	"strings"

	"github.com/joho/godotenv"
)

// Config holds every setting of the application. Load fills it from the environment; Validate
// checks it. Every secret has a Default* constant that Validate refuses in a production-like
// environment.
type Config struct {
	AppEnv AppEnv
	// EnableDevEndpoints (ENABLE_DEV_ENDPOINTS=true) mounts the dev routes (swagger, the test
	// token) in a production-like environment too. Dev-like environments always have them. Use
	// DevEndpointsEnabled, never this field alone.
	EnableDevEndpoints bool
	// AllowSchemaDown (ALLOW_SCHEMA_DOWN=true) is required, in a production-like environment,
	// before cmd/migrator runs a destructive command.
	AllowSchemaDown bool
	// FirebaseCredentialsFile (FIREBASE_CREDENTIALS_FILE) is the path of the Firebase service
	// account key. Push is enabled only when the file exists and loads; otherwise every mode starts
	// with push disabled and one log line says why.
	FirebaseCredentialsFile string
	// UploadDir (UPLOAD_DIR) is the folder the media module stores uploads in, served under
	// /uploads.
	UploadDir string

	Server   ServerConfig
	CORS     CORSConfig
	Database DatabaseConfig
	Redis    RedisConfig
	JWT      JWTConfig
	Auth     AuthConfig
	Bot      BotConfig
	Dev      DevConfig
	// Alert holds the alert module's outlets; Backup the backups module's in-app checker.
	Alert  AlertConfig
	Backup BackupConfig
	// WS holds the optional WebSocket module's settings (OFF unless WS_ENABLED=true).
	WS WSConfig

	// invalidFlags names the boolean variables Load could not parse; envFileProblems names the
	// env files that exist but could not be parsed. Validate reports both by name.
	invalidFlags    []string
	envFileProblems []string
}

// DefaultFirebaseCredentialsFile is FIREBASE_CREDENTIALS_FILE when unset, relative to the
// working directory.
const DefaultFirebaseCredentialsFile = "firebase-adminsdk.json"

// DefaultUploadDir is UPLOAD_DIR when unset, relative to the working directory.
const DefaultUploadDir = "uploads"

// envFiles are read in order outside containers; a variable already set wins, so env/.env.local
// overrides env/.env and the process environment overrides both.
var envFiles = []string{"env/.env.local", "env/.env"}

// Load reads env/.env.local and env/.env (outside containers, CONTAINER_MODE != 1) and the
// environment, and returns the configuration. It never validates: callers run Validate.
func Load() *Config {
	var fileProblems []string
	if os.Getenv("CONTAINER_MODE") != "1" {
		fileProblems = LoadEnvFiles(envFiles...)
	}
	cfg := FromEnv()
	cfg.envFileProblems = fileProblems
	return cfg
}

// LoadEnvFiles loads the given env files (a missing file is skipped) and returns the names of
// the files that exist but could not be parsed. The values are never logged.
func LoadEnvFiles(paths ...string) []string {
	var problems []string
	for _, path := range paths {
		if err := godotenv.Load(path); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			problems = append(problems, path+" could not be parsed")
		}
	}
	return problems
}

// FromEnv builds the configuration from the process environment only (no env files).
func FromEnv() *Config {
	appEnv := NormalizeAppEnv(GetEnv("APP_ENV", ""))
	var invalidFlags []string
	cfg := &Config{
		AppEnv:                  appEnv,
		EnableDevEndpoints:      getEnvAsFlag("ENABLE_DEV_ENDPOINTS", &invalidFlags),
		AllowSchemaDown:         getEnvAsFlag("ALLOW_SCHEMA_DOWN", &invalidFlags),
		FirebaseCredentialsFile: getEnvNonEmpty("FIREBASE_CREDENTIALS_FILE", DefaultFirebaseCredentialsFile),
		UploadDir:               getEnvNonEmpty("UPLOAD_DIR", DefaultUploadDir),
		Server:                  loadServerConfig(),
		CORS:                    loadCORSConfig(),
		Database:                loadDatabaseConfig(appEnv),
		Redis:                   loadRedisConfig(&invalidFlags),
		JWT:                     loadJWTConfig(),
		Auth:                    loadAuthConfig(&invalidFlags),
		Bot:                     loadBotConfig(),
		Dev:                     loadDevConfig(),
		Alert:                   loadAlertConfig(),
		Backup:                  loadBackupConfig(),
		WS:                      loadWSConfig(&invalidFlags),
	}
	cfg.invalidFlags = invalidFlags
	return cfg
}

// DevEndpointsEnabled reports whether the dev-only routes are mounted: always in a dev-like
// environment, otherwise only with the explicit ENABLE_DEV_ENDPOINTS=true opt-in (the app logs a
// startup warning then).
func (c *Config) DevEndpointsEnabled() bool {
	return IsDevLikeEnv(c.AppEnv) || c.EnableDevEndpoints
}

// InvalidFlags returns the boolean variables Load could not parse.
func (c *Config) InvalidFlags() []string {
	return append([]string(nil), c.invalidFlags...)
}

// StartupWarnings returns the lines the app logs at start about risky but allowed settings.
// They name settings, never values.
func (c *Config) StartupWarnings() []string {
	var warnings []string
	if IsProductionLike(c.AppEnv) && c.EnableDevEndpoints {
		warnings = append(warnings, "WARNING: ENABLE_DEV_ENDPOINTS is on in a production-like environment: dev routes are mounted behind basic auth")
	}
	if c.Database.SQLLog != SQLLogOff {
		warnings = append(warnings, "SQL log is on ("+string(c.Database.SQLLog)+"); secret columns are masked")
	}
	return warnings
}

// LogStartupWarnings writes StartupWarnings with the standard logger.
func (c *Config) LogStartupWarnings() {
	for _, line := range c.StartupWarnings() {
		log.Println(line)
	}
}

// ServerConfig holds the HTTP server settings.
type ServerConfig struct {
	Port        string
	MaxBodySize string
	HTTP        HTTPTimeoutsConfig
	RateLimit   RateLimitConfig
}

// HTTPTimeoutsConfig holds the HTTP server timeouts in whole seconds.
type HTTPTimeoutsConfig struct {
	// ReadHeaderTimeoutSeconds (HTTP_READ_HEADER_TIMEOUT_SECONDS) bounds reading the request
	// headers (a slow-header client holds a connection otherwise).
	ReadHeaderTimeoutSeconds int
	// ReadTimeoutSeconds (HTTP_READ_TIMEOUT_SECONDS) bounds reading the whole request.
	ReadTimeoutSeconds int
	// WriteTimeoutSeconds (HTTP_WRITE_TIMEOUT_SECONDS) runs from the end of the request headers to
	// the end of the response, so it covers the handler: it must exceed the longest legitimate
	// handler (MinHTTPWriteTimeoutSeconds).
	WriteTimeoutSeconds int
	// IdleTimeoutSeconds (HTTP_IDLE_TIMEOUT_SECONDS) closes an idle keep-alive connection.
	IdleTimeoutSeconds int
}

// The HTTP server timeouts. A handler may run at most LongestHandlerSeconds (longer work goes to
// a background task); the write timeout keeps HTTPWriteMarginSeconds over it. The default write
// timeout also covers a request that waits for the database up to the driver read timeout.
const (
	DefaultHTTPReadHeaderTimeoutSeconds = 10
	DefaultHTTPReadTimeoutSeconds       = 60
	DefaultHTTPWriteTimeoutSeconds      = 120
	DefaultHTTPIdleTimeoutSeconds       = 120

	LongestHandlerSeconds       = 30
	HTTPWriteMarginSeconds      = 12
	MinHTTPWriteTimeoutSeconds  = LongestHandlerSeconds + HTTPWriteMarginSeconds
	maxHTTPTimeoutSeconds       = 3600
	maxHTTPReadHeaderTimeoutSec = 120
)

// RateLimitConfig holds the global rate limiter: per user for a request with a valid access
// token, per IP bucket (IPv6 /64) otherwise. In memory, per process.
type RateLimitConfig struct {
	UserRPS   int // RATE_LIMIT_USER_RPS
	UserBurst int // RATE_LIMIT_USER_BURST
	IPRPS     int // RATE_LIMIT_IP_RPS
	IPBurst   int // RATE_LIMIT_IP_BURST
}

// Defaults of the global rate limiter. The IP numbers are high on purpose: a carrier NAT puts
// many devices behind one address.
const (
	DefaultRateLimitUserRPS   = 20
	DefaultRateLimitUserBurst = 40
	DefaultRateLimitIPRPS     = 100
	DefaultRateLimitIPBurst   = 200
)

// The built-in ports and body limit.
const (
	DefaultHTTPPort    = "8080"
	DefaultDBPort      = "5432"
	DefaultRedisPort   = "6379"
	DefaultMaxBodySize = "10M"
)

func loadServerConfig() ServerConfig {
	return ServerConfig{
		Port:        getEnvNonEmpty("PORT", DefaultHTTPPort),
		MaxBodySize: getEnvNonEmpty("MAX_BODY_SIZE", DefaultMaxBodySize),
		HTTP: HTTPTimeoutsConfig{
			ReadHeaderTimeoutSeconds: getEnvAsStrictInt("HTTP_READ_HEADER_TIMEOUT_SECONDS", DefaultHTTPReadHeaderTimeoutSeconds),
			ReadTimeoutSeconds:       getEnvAsStrictInt("HTTP_READ_TIMEOUT_SECONDS", DefaultHTTPReadTimeoutSeconds),
			WriteTimeoutSeconds:      getEnvAsStrictInt("HTTP_WRITE_TIMEOUT_SECONDS", DefaultHTTPWriteTimeoutSeconds),
			IdleTimeoutSeconds:       getEnvAsStrictInt("HTTP_IDLE_TIMEOUT_SECONDS", DefaultHTTPIdleTimeoutSeconds),
		},
		RateLimit: RateLimitConfig{
			UserRPS:   getEnvAsStrictInt("RATE_LIMIT_USER_RPS", DefaultRateLimitUserRPS),
			UserBurst: getEnvAsStrictInt("RATE_LIMIT_USER_BURST", DefaultRateLimitUserBurst),
			IPRPS:     getEnvAsStrictInt("RATE_LIMIT_IP_RPS", DefaultRateLimitIPRPS),
			IPBurst:   getEnvAsStrictInt("RATE_LIMIT_IP_BURST", DefaultRateLimitIPBurst),
		},
	}
}

// CORSConfig holds the allowed browser origins. A production-like environment requires an
// explicit list without "*".
type CORSConfig struct {
	AllowOrigins []string
}

// DefaultCORSOrigins is CORS_ALLOW_ORIGINS when unset: local front-end dev servers.
const DefaultCORSOrigins = "http://localhost:3000,http://localhost:5173,http://localhost:8080"

func loadCORSConfig() CORSConfig {
	return CORSConfig{AllowOrigins: SplitList(GetEnv("CORS_ALLOW_ORIGINS", DefaultCORSOrigins))}
}

// DatabaseConfig holds the PostgreSQL settings.
type DatabaseConfig struct {
	Host                   string
	Port                   string
	User                   string
	Password               string
	Name                   string
	SSLMode                string
	MaxOpenConns           int
	MaxIdleConns           int
	ConnMaxLifetimeMinutes int
	ConnMaxIdleTimeMinutes int
	// StatementTimeoutSeconds (DB_STATEMENT_TIMEOUT_SECONDS) is the server-side default
	// statement_timeout of every connection: above every explicit SET LOCAL bound
	// (LongestServerStatementBound) and below ReadTimeoutSeconds, so a runaway statement ends with
	// the server's clean 57014 and never with a client cut. 0 means none (the migrator runs DDL).
	StatementTimeoutSeconds int
	// ReadTimeoutSeconds, WriteTimeoutSeconds (DB_READ/WRITE_TIMEOUT_SECONDS) are the driver
	// socket timeouts; DialTimeoutSeconds (DB_DIAL_TIMEOUT_SECONDS) bounds connecting.
	ReadTimeoutSeconds  int
	WriteTimeoutSeconds int
	DialTimeoutSeconds  int
	// SQLLog is the bun SQL log mode (SQLLogModeFor of APP_ENV and BUNDEBUG); always off in a
	// production-like environment.
	SQLLog SQLLogMode
}

// The database timeout chain: every explicit SET LOCAL statement bound (at most
// LongestServerStatementBound) < the connection default statement_timeout < the driver read
// timeout, each gap at least DBTimeoutMargin.
const (
	LongestServerStatementBoundSeconds = 30
	DBTimeoutMarginSeconds             = 5

	DefaultDBStatementTimeoutSeconds = 45
	DefaultDBReadTimeoutSeconds      = 60
	DefaultDBWriteTimeoutSeconds     = 30
	DefaultDBDialTimeoutSeconds      = 5
)

// Built-in database names. The password default is public knowledge and refused in a
// production-like environment.
const (
	DefaultPostgresDB       = "new_project_db"
	DefaultPostgresUser     = "postgres"
	DefaultPostgresPassword = "postgres"
)

func loadDatabaseConfig(env AppEnv) DatabaseConfig {
	return DatabaseConfig{
		Host:                    GetEnv("DB_HOST", "localhost"),
		Port:                    getEnvNonEmpty("DB_PORT", DefaultDBPort),
		User:                    GetEnv("POSTGRES_USER", DefaultPostgresUser),
		Password:                GetEnv("POSTGRES_PASSWORD", DefaultPostgresPassword),
		Name:                    GetEnv("POSTGRES_DB", DefaultPostgresDB),
		SSLMode:                 GetEnv("DB_SSLMODE", "disable"),
		MaxOpenConns:            getEnvAsStrictInt("DB_MAX_OPEN_CONNS", 50),
		MaxIdleConns:            getEnvAsStrictInt("DB_MAX_IDLE_CONNS", 25),
		ConnMaxLifetimeMinutes:  getEnvAsStrictInt("DB_CONN_MAX_LIFETIME_MINUTES", 60),
		ConnMaxIdleTimeMinutes:  getEnvAsStrictInt("DB_CONN_MAX_IDLE_TIME_MINUTES", 15),
		StatementTimeoutSeconds: getEnvAsStrictInt("DB_STATEMENT_TIMEOUT_SECONDS", DefaultDBStatementTimeoutSeconds),
		ReadTimeoutSeconds:      getEnvAsStrictInt("DB_READ_TIMEOUT_SECONDS", DefaultDBReadTimeoutSeconds),
		WriteTimeoutSeconds:     getEnvAsStrictInt("DB_WRITE_TIMEOUT_SECONDS", DefaultDBWriteTimeoutSeconds),
		DialTimeoutSeconds:      getEnvAsStrictInt("DB_DIAL_TIMEOUT_SECONDS", DefaultDBDialTimeoutSeconds),
		SQLLog:                  SQLLogModeFor(env, os.Getenv("BUNDEBUG")),
	}
}

// RedisConfig holds the Redis settings. Redis is optional: an empty REDIS_HOST means no Redis
// (the modes that need it, task-worker and scheduler, refuse to start without it).
type RedisConfig struct {
	Host     string
	Port     string
	Password string
	DB       int
	// TLS (REDIS_TLS=true) encrypts every Redis connection; off by default (the compose Redis is in the
	// private docker network, without TLS).
	TLS bool
}

// Enabled reports whether a Redis server is configured.
func (r RedisConfig) Enabled() bool { return strings.TrimSpace(r.Host) != "" }

// Addr is host:port.
func (r RedisConfig) Addr() string { return r.Host + ":" + r.Port }

// TLSConfig is the TLS configuration of EVERY Redis client (go-redis and asynq): nil without
// REDIS_TLS; otherwise TLS 1.2 or newer, with the server's certificate checked for REDIS_HOST against
// the system's trusted roots. There is no switch to skip the check.
func (r RedisConfig) TLSConfig() *tls.Config {
	if !r.TLS {
		return nil
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: r.Host}
}

func loadRedisConfig(invalidFlags *[]string) RedisConfig {
	return RedisConfig{
		Host:     GetEnv("REDIS_HOST", "localhost"),
		Port:     getEnvNonEmpty("REDIS_PORT", DefaultRedisPort),
		Password: GetEnv("REDIS_PASSWORD", ""),
		DB:       getEnvAsStrictInt("REDIS_DB", 0),
		TLS:      getEnvAsFlag("REDIS_TLS", invalidFlags),
	}
}

// JWTConfig holds the token settings of the auth module.
type JWTConfig struct {
	Secret              string
	AccessExpiryMinutes int // JWT_ACCESS_EXPIRY_MINUTES
	RefreshExpiryDays   int // JWT_REFRESH_EXPIRY_DAYS
}

// Token defaults and bounds. DefaultJWTSecret is public knowledge and refused in a
// production-like environment.
const (
	DefaultJWTSecret              = "dev_only_jwt_secret_change_me"
	DefaultJWTAccessExpiryMinutes = 30
	DefaultJWTRefreshExpiryDays   = 30
	MinJWTAccessExpiryMinutes     = 5
	MaxJWTAccessExpiryMinutes     = 1440
	MaxJWTRefreshExpiryDays       = 365
)

func loadJWTConfig() JWTConfig {
	return JWTConfig{
		Secret:              GetEnv("JWT_SECRET", DefaultJWTSecret),
		AccessExpiryMinutes: getEnvAsStrictInt("JWT_ACCESS_EXPIRY_MINUTES", DefaultJWTAccessExpiryMinutes),
		RefreshExpiryDays:   getEnvAsStrictInt("JWT_REFRESH_EXPIRY_DAYS", DefaultJWTRefreshExpiryDays),
	}
}

// AuthConfig holds the auth module's settings: registration and the per-IP login limits (the per-login
// and per-user limits are security policy, fixed in the module). An unused section costs nothing when the
// module is removed.
type AuthConfig struct {
	// RegistrationDisabled (AUTH_REGISTRATION_DISABLED=true) closes POST /api/v1/auth/register;
	// registration is open by default.
	RegistrationDisabled bool
	LoginIPMaxFailures   int // AUTH_LOGIN_IP_MAX_FAILURES: failed logins per client IP (an IPv6 /64) per window
	LoginIPWindowMinutes int // AUTH_LOGIN_IP_WINDOW_MINUTES
	RegisterIPPerHour    int // AUTH_REGISTER_IP_PER_HOUR: registration attempts per client IP per hour
}

// Auth defaults and bounds.
const (
	DefaultAuthLoginIPMaxFailures   = 50
	DefaultAuthLoginIPWindowMinutes = 15
	DefaultAuthRegisterIPPerHour    = 20
	MaxAuthLoginIPMaxFailures       = 100000
	MaxAuthLoginIPWindowMinutes     = 1440
	MaxAuthRegisterIPPerHour        = 100000
)

func loadAuthConfig(invalidFlags *[]string) AuthConfig {
	return AuthConfig{
		RegistrationDisabled: getEnvAsFlag("AUTH_REGISTRATION_DISABLED", invalidFlags),
		LoginIPMaxFailures:   getEnvAsStrictInt("AUTH_LOGIN_IP_MAX_FAILURES", DefaultAuthLoginIPMaxFailures),
		LoginIPWindowMinutes: getEnvAsStrictInt("AUTH_LOGIN_IP_WINDOW_MINUTES", DefaultAuthLoginIPWindowMinutes),
		RegisterIPPerHour:    getEnvAsStrictInt("AUTH_REGISTER_IP_PER_HOUR", DefaultAuthRegisterIPPerHour),
	}
}

// BotUpdateMode is how the Telegram bot receives updates.
type BotUpdateMode string

// The bot update modes.
const (
	BotModePolling BotUpdateMode = "polling"
	BotModeWebhook BotUpdateMode = "webhook"
)

// BotConfig holds the optional Telegram bot settings. An empty BOT_TOKEN disables the bot.
type BotConfig struct {
	Token      string        // BOT_TOKEN, from @BotFather
	UpdateMode BotUpdateMode // BOT_UPDATE_MODE: polling | webhook
	WebhookURL string        // BOT_WEBHOOK_URL: the full public URL of the webhook route
	// WebhookSecretToken (BOT_WEBHOOK_SECRET_TOKEN) is sent by Telegram in the
	// X-Telegram-Bot-Api-Secret-Token header; required in webhook mode.
	WebhookSecretToken string
	// APIURL (BOT_API_URL) replaces the Telegram Bot API server (a local Bot API server, or a
	// fake in tests); empty means Telegram's.
	APIURL string
}

// Enabled reports whether a bot token is configured.
func (b BotConfig) Enabled() bool { return strings.TrimSpace(b.Token) != "" }

func loadBotConfig() BotConfig {
	return BotConfig{
		Token:              strings.TrimSpace(GetEnv("BOT_TOKEN", "")),
		UpdateMode:         BotUpdateMode(strings.ToLower(getEnvNonEmpty("BOT_UPDATE_MODE", string(BotModePolling)))),
		WebhookURL:         strings.TrimSpace(GetEnv("BOT_WEBHOOK_URL", "")),
		WebhookSecretToken: strings.TrimSpace(GetEnv("BOT_WEBHOOK_SECRET_TOKEN", "")),
		APIURL:             strings.TrimSpace(GetEnv("BOT_API_URL", "")),
	}
}

// DevConfig holds the basic-auth credentials of the dev routes (swagger, the test token).
type DevConfig struct {
	BasicAuthUser     string
	BasicAuthPassword string
}

// Dev basic-auth defaults: public knowledge, refused in a production-like environment.
const (
	DefaultDevUser     = "admin"
	DefaultDevPassword = "dev_only_password"
)

func loadDevConfig() DevConfig {
	return DevConfig{
		BasicAuthUser:     GetEnv("DEV_USER", DefaultDevUser),
		BasicAuthPassword: GetEnv("DEV_PASSWORD", DefaultDevPassword),
	}
}
