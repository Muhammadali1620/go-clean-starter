package config

import "strings"

// AppEnv is the deployment environment (APP_ENV). Only the explicit dev-like values relax the
// production checks; anything else, typos and an unset variable included, is production-like.
// Compare through IsDevLikeEnv / IsProductionLike, never with a raw string.
type AppEnv string

// Known values of AppEnv. Anything else is production-like.
const (
	EnvDevelopment AppEnv = "development"
	EnvTesting     AppEnv = "testing"
	EnvProduction  AppEnv = "production"
)

// NormalizeAppEnv canonicalizes an APP_ENV value: whitespace is trimmed, case is lowered, and
// unset or empty means production. Unknown values stay as they are and therefore count as
// production-like.
func NormalizeAppEnv(raw string) AppEnv {
	env := strings.ToLower(strings.TrimSpace(raw))
	if env == "" {
		return EnvProduction
	}
	return AppEnv(env)
}

// IsDevLikeEnv reports whether env is development-like (development or testing): the only
// environments where built-in convenience defaults and dev endpoints are allowed.
func IsDevLikeEnv(env AppEnv) bool {
	switch NormalizeAppEnv(string(env)) {
	case EnvDevelopment, EnvTesting:
		return true
	}
	return false
}

// IsProductionLike reports whether env must be treated as production: every environment that is
// not explicitly development-like, typos included.
func IsProductionLike(env AppEnv) bool {
	return !IsDevLikeEnv(env)
}

// SQLLogMode is how bun logs SQL: nothing, failed statements only, or every statement.
type SQLLogMode string

// The SQL log modes. SQLLogErrors still prints the full text of FAILED statements (parameters
// included, secret columns masked); SQLLogVerbose prints every statement. Both are for development.
const (
	SQLLogOff     SQLLogMode = "off"
	SQLLogErrors  SQLLogMode = "errors"
	SQLLogVerbose SQLLogMode = "verbose"
)

// BUNDEBUG values understood by SQLLogModeFor (the standard bundebug values).
const (
	bunDebugUnset   = ""
	bunDebugErrors  = "1"
	bunDebugVerbose = "2"
)

// SQLLogModeFor decides the bun SQL log mode from APP_ENV and BUNDEBUG. A production-like
// environment is always SQLLogOff, whatever BUNDEBUG says. In a dev-like environment BUNDEBUG
// unset or "2" is verbose, "1" is errors-only and anything else (including "0") is off.
func SQLLogModeFor(env AppEnv, bundebug string) SQLLogMode {
	if !IsDevLikeEnv(env) {
		return SQLLogOff
	}
	switch strings.TrimSpace(bundebug) {
	case bunDebugUnset, bunDebugVerbose:
		return SQLLogVerbose
	case bunDebugErrors:
		return SQLLogErrors
	default:
		return SQLLogOff
	}
}
