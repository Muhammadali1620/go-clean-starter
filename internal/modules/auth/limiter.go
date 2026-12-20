package auth

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"new_project/internal/core/config"
	"new_project/internal/core/utils"
	"new_project/internal/models"
	"new_project/internal/repositories"
)

// The per-login and per-user limits are security policy and fixed here; the per-IP numbers depend on
// the network (carrier NAT) and come from config.AuthConfig.
const (
	// LoginMaxFailures failures of one login, each within LoginFailureWindow of the previous one, lock
	// the login for LoginLockout. The old-password check of change-password uses the same numbers per
	// user.
	LoginMaxFailures   = 5
	LoginFailureWindow = 15 * time.Minute
	LoginLockout       = 15 * time.Minute
	// RegisterWindow is the fixed window of the per-IP registration budget.
	RegisterWindow = time.Hour
)

// limitKeyPrefix starts every key of the auth limits. A key holds only a normalised login, a user id
// or a client IP bucket (utils.ClientIPBucket: an IPv6 address counts as its /64), never a secret.
const limitKeyPrefix = "auth:limit:"

// The answers of the limits.
var msgAttemptsLocked = fmt.Sprintf("too many attempts, please try again in %d minutes", int(LoginLockout/time.Minute))

const (
	msgLoginIPClosed   = "too many failed logins from this network, please try again later"
	msgRegisterLimited = "too many registrations from this network, please try again later"
	msgLimiterDown     = "authentication is temporarily unavailable, please retry"
)

// Limiter applies the auth limits through the cache interface (Redis when configured, otherwise the
// per-process memory store). It fails closed: any cache error is a 503, never an unlimited attempt
// and never a counted failure.
type Limiter struct {
	cache repositories.CacheRepository
	cfg   config.AuthConfig
}

// NewLimiter returns the auth limiter.
//
// @inject
func NewLimiter(cache repositories.CacheRepository, cfg *config.Config) *Limiter {
	return &Limiter{cache: cache, cfg: cfg.Auth}
}

// unavailable is the 503 of an infrastructure failure in authentication: never a 401 or 429.
func unavailable(err error) error {
	return &models.AppError{Type: models.ErrorTypeServiceUnavailable, Code: models.ErrCodeServiceUnavailable,
		Message: msgLimiterDown, Err: err}
}

func (l *Limiter) loginPolicy() repositories.AttemptPolicy {
	return repositories.AttemptPolicy{
		MaxFailures:   LoginMaxFailures,
		FailureWindow: LoginFailureWindow,
		Lockout:       LoginLockout,
		IPMax:         l.cfg.LoginIPMaxFailures,
		IPWindow:      time.Duration(l.cfg.LoginIPWindowMinutes) * time.Minute,
	}
}

func oldPasswordPolicy() repositories.AttemptPolicy {
	return repositories.AttemptPolicy{MaxFailures: LoginMaxFailures, FailureWindow: LoginFailureWindow, Lockout: LoginLockout}
}

// loginKeys are the attempt keys of a login seen from a client IP.
func loginKeys(login LoginID, ip string) repositories.AttemptKeys {
	base := limitKeyPrefix + "login:" + string(login)
	return repositories.AttemptKeys{Lock: base + ":lock", Fails: base + ":fails", InFlight: base + ":inflight",
		IPFails: limitKeyPrefix + "login-ip:" + utils.ClientIPBucket(ip) + ":fails"}
}

// oldPasswordKeys are the attempt keys of a user's old-password check (no per-IP part).
func oldPasswordKeys(userID int64) repositories.AttemptKeys {
	base := limitKeyPrefix + "oldpw:" + strconv.FormatInt(userID, 10)
	return repositories.AttemptKeys{Lock: base + ":lock", Fails: base + ":fails", InFlight: base + ":inflight"}
}

func admitAnswer(outcome repositories.AdmitOutcome, err error) error {
	if err != nil {
		return unavailable(err)
	}
	switch outcome {
	case repositories.AdmitAllowed:
		return nil
	case repositories.AdmitIPClosed:
		return models.NewAppError(models.ErrorTypeTooManyRequests, models.ErrCodeTooManyRequests, msgLoginIPClosed)
	default:
		return models.NewAppError(models.ErrorTypeTooManyRequests, models.ErrCodeTooManyRequests, msgAttemptsLocked)
	}
}

// AdmitLogin reserves one login attempt of login from ip: 429 while the login is locked or the IP
// closed. Every admitted attempt is ended with FinishLogin.
func (l *Limiter) AdmitLogin(ctx context.Context, login LoginID, ip string) error {
	return admitAnswer(l.cache.AdmitAttempt(ctx, loginKeys(login, ip), l.loginPolicy()))
}

// FinishLogin ends an admitted login attempt.
func (l *Limiter) FinishLogin(ctx context.Context, login LoginID, ip string, outcome repositories.FinishOutcome) error {
	if _, err := l.cache.FinishAttempt(ctx, loginKeys(login, ip), l.loginPolicy(), outcome); err != nil {
		return unavailable(err)
	}
	return nil
}

// AdmitOldPassword reserves one old-password check of the user: 429 while the user is locked.
func (l *Limiter) AdmitOldPassword(ctx context.Context, userID int64) error {
	return admitAnswer(l.cache.AdmitAttempt(ctx, oldPasswordKeys(userID), oldPasswordPolicy()))
}

// FinishOldPassword ends an admitted old-password check.
func (l *Limiter) FinishOldPassword(ctx context.Context, userID int64, outcome repositories.FinishOutcome) error {
	if _, err := l.cache.FinishAttempt(ctx, oldPasswordKeys(userID), oldPasswordPolicy(), outcome); err != nil {
		return unavailable(err)
	}
	return nil
}

// TakeRegister counts one registration attempt of the client IP in a fixed window: 429 over
// AUTH_REGISTER_IP_PER_HOUR. Every attempt counts, a refused one too (a probe of whether a login is
// registered costs a slot like any other).
func (l *Limiter) TakeRegister(ctx context.Context, ip string) error {
	n, err := l.cache.IncrWithTTL(ctx, limitKeyPrefix+"register-ip:"+utils.ClientIPBucket(ip), RegisterWindow)
	if err != nil {
		return unavailable(err)
	}
	if n > int64(l.cfg.RegisterIPPerHour) {
		return models.NewAppError(models.ErrorTypeTooManyRequests, models.ErrCodeTooManyRequests, msgRegisterLimited)
	}
	return nil
}
