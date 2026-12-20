package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"time"
	"unicode/utf8"

	"new_project/internal/core/clock"
	"new_project/internal/core/config"
	"new_project/internal/core/database"
	"new_project/internal/core/utils"
	"new_project/internal/models"
	"new_project/internal/repositories"
)

// RefreshRotationGrace: a refresh with the token of the IMMEDIATELY previous generation within this
// long of its rotation answers 409 REFRESH_ALREADY_ROTATED and changes nothing (an honest app's
// parallel refresh); later, or with an older generation, it is a reuse and revokes the session.
const RefreshRotationGrace = 10 * time.Second

// maxUserAgentRunes bounds the stored User-Agent.
const maxUserAgentRunes = 255

// The client messages of the flows.
const (
	msgInvalidCredentials = "invalid login or password"
	msgAccountBlocked     = "this account is disabled"
	msgLoginUnavailable   = "this login cannot be registered"
	msgRegistrationClosed = "registration is closed"
	msgSessionInvalid     = "invalid or expired refresh token"
	msgAlreadyRotated     = "this refresh token was just replaced by another refresh of the same session: use the new token"
	msgWrongOldPassword   = "the current password is wrong"
)

// RegistrationAttempt is what a RegistrationVerifier sees: the normalised login and the client IP,
// never the password.
type RegistrationAttempt struct {
	Login LoginID
	IP    string
}

// RegistrationVerifier is the registration hook: a project checks a registration before the user is
// created (an SMS code, an invitation, a captcha). Its error is the answer as it is (an AppError).
type RegistrationVerifier interface {
	Verify(ctx context.Context, attempt RegistrationAttempt) error
}

type noVerification struct{}

func (noVerification) Verify(context.Context, RegistrationAttempt) error { return nil }

// NewRegistrationVerifier returns the default verifier: it verifies nothing. A project replaces this
// constructor (an SMS module, ...).
//
// @inject
func NewRegistrationVerifier() RegistrationVerifier { return noVerification{} }

// RequestMeta is what a session records about the client.
type RequestMeta struct {
	UserAgent string
	IP        string
}

// AuthResult is a user with a fresh token pair.
type AuthResult struct {
	User   *User
	Tokens TokenPair
}

// Service runs the auth flows. Every infrastructure failure (database, cache, lock wait) is a 503,
// never a 401: an outage must not log users out.
type Service struct {
	users    UserRepository
	sessions SessionRepository
	tokens   *JwtService
	limits   *Limiter
	verifier RegistrationVerifier
	hooks    *RevocationHooks
	tx       database.Transactor
	cfg      config.AuthConfig
	now      func() time.Time
	// dummyHash is compared against for an unknown login, so it costs the same bcrypt work as a
	// known one.
	dummyHash string
}

// NewService returns the auth service.
//
// @inject
func NewService(users UserRepository, sessions SessionRepository, tokens *JwtService, limits *Limiter,
	verifier RegistrationVerifier, hooks *RevocationHooks, tx database.Transactor, cfg *config.Config) (*Service, error) {
	dummy, err := utils.HashPassword("dummy-password-for-timing-parity")
	if err != nil {
		return nil, err
	}
	return &Service{users: users, sessions: sessions, tokens: tokens, limits: limits, verifier: verifier,
		hooks: hooks, tx: tx, cfg: cfg.Auth, now: clock.NowUTC, dummyHash: dummy}, nil
}

// infra maps an infrastructure error of an auth flow to 503 (a database 500 included); a 4xx
// AppError (a validation or conflict answer) is returned as it is.
func infra(err error) error {
	var appErr *models.AppError
	if errors.As(err, &appErr) && appErr.Type != models.ErrorTypeInternal {
		return err
	}
	return &models.AppError{Type: models.ErrorTypeServiceUnavailable, Code: models.ErrCodeServiceUnavailable,
		Message: msgLimiterDown, Err: err}
}

func tokenHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func cutUserAgent(ua string) string {
	if utf8.RuneCountInString(ua) <= maxUserAgentRunes {
		return ua
	}
	return string([]rune(ua)[:maxUserAgentRunes])
}

// openSession creates a session of user (generation 1) and its token pair. It runs inside the
// caller's transaction.
func (s *Service) openSession(ctx context.Context, userID int64, meta RequestMeta) (TokenPair, error) {
	id, err := s.sessions.NextID(ctx)
	if err != nil {
		return TokenPair{}, err
	}
	pair, err := s.tokens.IssuePair(userID, id, 1)
	if err != nil {
		return TokenPair{}, err
	}
	now := s.now()
	session := &UserSession{
		ID: id, UserID: userID, TokenHash: tokenHash(pair.RefreshToken), Generation: 1,
		ExpiresAt: pair.RefreshExpiresAt, UserAgent: cutUserAgent(meta.UserAgent), IP: meta.IP,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.sessions.Create(ctx, session); err != nil {
		return TokenPair{}, err
	}
	return pair, nil
}

// isLoginTaken reports whether err is the unique violation of users_login_key.
func isLoginTaken(err error) bool {
	state, constraint, ok := database.ConstraintOf(err)
	return ok && state == database.SQLStateUniqueViolation && constraint == "users_login_key"
}

// CreateUser stores a new user with a hashed password: the one creation path of registration and the
// first-super-admin command. The login must be normalised (ParseLoginID) and the password validated
// (utils.ValidatePassword) by the caller. A taken login is 409 LOGIN_UNAVAILABLE. It runs in the
// caller's transaction when ctx carries one.
func CreateUser(ctx context.Context, users UserRepository, now time.Time, login LoginID, passwordHash string, role Role) (*User, error) {
	user := &User{Login: login, PasswordHash: passwordHash, Role: role, IsActive: true}
	user.CreatedAt, user.UpdatedAt = now, now
	if err := users.Create(ctx, user); err != nil {
		if isLoginTaken(err) {
			return nil, models.NewAppError(models.ErrorTypeConflict, models.ErrCodeLoginUnavailable, msgLoginUnavailable)
		}
		return nil, err
	}
	return user, nil
}

// Register creates a USER and its first session. Order: closed registration, the per-IP budget (every
// attempt pays it, a taken login too), the input, the verifier, then the user and the session in one
// transaction. A taken login is one neutral 409.
func (s *Service) Register(ctx context.Context, rawLogin, password string, meta RequestMeta) (*AuthResult, error) {
	if s.cfg.RegistrationDisabled {
		return nil, models.NewAppError(models.ErrorTypeForbidden, models.ErrCodeForbidden, msgRegistrationClosed)
	}
	if err := s.limits.TakeRegister(ctx, meta.IP); err != nil {
		return nil, err
	}
	login, err := ParseLoginID(rawLogin)
	if err != nil {
		return nil, err
	}
	if err := utils.ValidatePassword(password); err != nil {
		return nil, err
	}
	if err := s.verifier.Verify(ctx, RegistrationAttempt{Login: login, IP: meta.IP}); err != nil {
		return nil, err
	}
	hash, err := utils.HashPassword(password)
	if err != nil {
		return nil, err
	}
	var res AuthResult
	err = s.tx.RunInTx(ctx, func(ctx context.Context) error {
		user, err := CreateUser(ctx, s.users, s.now(), login, hash, RoleUser)
		if err != nil {
			return err
		}
		pair, err := s.openSession(ctx, user.ID, meta)
		if err != nil {
			return err
		}
		res = AuthResult{User: user, Tokens: pair}
		return nil
	})
	if err != nil {
		return nil, infra(err)
	}
	return &res, nil
}

// Login checks a login and password under the limits and opens a session. A wrong password and an
// unknown login are the same 401 at the same bcrypt cost; an inactive account is 403 only after the
// right password.
func (s *Service) Login(ctx context.Context, rawLogin, password string, meta RequestMeta) (*AuthResult, error) {
	login, err := ParseLoginID(rawLogin)
	if err != nil {
		return nil, err
	}
	if err := s.limits.AdmitLogin(ctx, login, meta.IP); err != nil {
		return nil, err
	}
	user, err := s.users.FindByLogin(ctx, login)
	switch {
	case models.IsErrorType(err, models.ErrorTypeNotFound):
		utils.CheckPasswordHash(password, s.dummyHash) // timing parity; the answer is the same 401
		if err := s.limits.FinishLogin(ctx, login, meta.IP, repositories.FinishFailed); err != nil {
			return nil, err
		}
		return nil, models.NewAppError(models.ErrorTypeUnauthorized, models.ErrCodeInvalidCredentials, msgInvalidCredentials)
	case err != nil:
		return nil, errors.Join(infra(err), s.limits.FinishLogin(ctx, login, meta.IP, repositories.FinishReleased))
	}
	if !utils.CheckPasswordHash(password, user.PasswordHash) {
		if err := s.limits.FinishLogin(ctx, login, meta.IP, repositories.FinishFailed); err != nil {
			return nil, err
		}
		return nil, models.NewAppError(models.ErrorTypeUnauthorized, models.ErrCodeInvalidCredentials, msgInvalidCredentials)
	}
	if err := s.limits.FinishLogin(ctx, login, meta.IP, repositories.FinishSucceeded); err != nil {
		return nil, err
	}
	if !user.IsActive {
		return nil, models.NewAppError(models.ErrorTypeForbidden, models.ErrCodeAccountBlocked, msgAccountBlocked)
	}
	var pair TokenPair
	err = s.tx.RunInTx(ctx, func(ctx context.Context) error {
		var err error
		pair, err = s.openSession(ctx, user.ID, meta)
		return err
	})
	if err != nil {
		return nil, infra(err)
	}
	return &AuthResult{User: user, Tokens: pair}, nil
}

// refreshOutcome is what the refresh transaction decided; the answer follows the commit, so a
// revocation is stored before the 401 that reports it.
type refreshOutcome int

const (
	refreshRotated refreshOutcome = iota
	refreshInvalid
	refreshAlreadyRotated
	refreshReused
)

// Refresh rotates a session's refresh token. Under the session's row lock:
//   - a token that is not the current one, of the immediately previous generation, within
//     RefreshRotationGrace of the rotation: 409 REFRESH_ALREADY_ROTATED, nothing issued or revoked;
//   - any other token that is not the current one (an older generation, or the previous one later):
//     a reuse: the session is revoked (TOKEN_REUSED), the revocation commits, then 401;
//   - the current token of an active user: a new pair, generation + 1, the row updated only if its
//     generation is still the old one.
func (s *Service) Refresh(ctx context.Context, refreshToken string, meta RequestMeta) (*TokenPair, error) {
	claims, err := s.tokens.ValidateRefresh(refreshToken)
	if err != nil {
		return nil, models.NewAppError(models.ErrorTypeUnauthorized, models.ErrCodeUnauthorized, msgSessionInvalid)
	}
	presented := tokenHash(refreshToken)
	var outcome refreshOutcome
	var pair TokenPair
	err = s.tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := database.SetLocalLockTimeout(ctx, database.DefaultLockTimeout); err != nil {
			return err
		}
		session, err := s.sessions.FindForNoKeyUpdate(ctx, claims.SessionID)
		if models.IsErrorType(err, models.ErrorTypeNotFound) {
			outcome = refreshInvalid
			return nil
		}
		if err != nil {
			return err
		}
		now := s.now()
		if session.UserID != claims.UserID || !session.RevokedAt.IsZero() || !now.Before(session.ExpiresAt) {
			outcome = refreshInvalid
			return nil
		}
		if subtle.ConstantTimeCompare(presented, session.TokenHash) != 1 {
			if claims.Generation == session.Generation-1 && now.Sub(session.UpdatedAt) < RefreshRotationGrace {
				outcome = refreshAlreadyRotated
				return nil
			}
			outcome = refreshReused
			_, err := s.sessions.Revoke(ctx, session.ID, RevokeTokenReused, now)
			return err
		}
		user, err := s.users.FindByID(ctx, session.UserID)
		if models.IsErrorType(err, models.ErrorTypeNotFound) {
			outcome = refreshInvalid
			return nil
		}
		if err != nil {
			return err
		}
		if !user.IsActive {
			outcome = refreshInvalid
			return nil
		}
		pair, err = s.tokens.IssuePair(user.ID, session.ID, session.Generation+1)
		if err != nil {
			return err
		}
		oldGeneration := session.Generation
		session.TokenHash = tokenHash(pair.RefreshToken)
		session.Generation = oldGeneration + 1
		session.ExpiresAt = pair.RefreshExpiresAt
		session.UserAgent = cutUserAgent(meta.UserAgent)
		session.IP = meta.IP
		session.UpdatedAt = now
		wrote, err := s.sessions.Rotate(ctx, session, oldGeneration)
		if err != nil {
			return err
		}
		if !wrote { // impossible under the row lock: a server bug, never a silent success
			return models.NewAppError(models.ErrorTypeInternal, models.ErrCodeInternalError, "the session changed under its lock")
		}
		outcome = refreshRotated
		return nil
	})
	if err != nil {
		return nil, infra(err)
	}
	if outcome == refreshReused {
		// After the commit: the reused session's open connections close at once.
		s.hooks.SessionsRevoked(ctx, SessionRevocation{UserID: claims.UserID, SessionID: claims.SessionID})
	}
	switch outcome {
	case refreshRotated:
		return &pair, nil
	case refreshAlreadyRotated:
		return nil, models.NewAppError(models.ErrorTypeConflict, models.ErrCodeRefreshAlreadyRotated, msgAlreadyRotated)
	default:
		return nil, models.NewAppError(models.ErrorTypeUnauthorized, models.ErrCodeUnauthorized, msgSessionInvalid)
	}
}

// Logout ends the session of the request's access token (LOGOUT). Its access tokens stop working at
// once (RequireAuth checks the session), and the revocation hooks hear of it after the write.
func (s *Service) Logout(ctx context.Context, userID, sessionID int64) error {
	if _, err := s.sessions.Revoke(ctx, sessionID, RevokeLogout, s.now()); err != nil {
		return infra(err)
	}
	s.hooks.SessionsRevoked(ctx, SessionRevocation{UserID: userID, SessionID: sessionID})
	return nil
}

// LogoutAll ends every session of the user, the current one included (LOGOUT_ALL); the revocation
// hooks hear of it after the write.
func (s *Service) LogoutAll(ctx context.Context, userID int64) error {
	if _, err := s.sessions.RevokeAllOfUser(ctx, userID, 0, RevokeLogoutAll, s.now()); err != nil {
		return infra(err)
	}
	s.hooks.SessionsRevoked(ctx, SessionRevocation{UserID: userID})
	return nil
}

// ChangePassword checks the current password under the per-user limit, stores the new hash and ends
// every other session of the user (PASSWORD_CHANGED), in one transaction. The current session stays.
func (s *Service) ChangePassword(ctx context.Context, user *User, sessionID int64, oldPassword, newPassword string) error {
	if err := utils.ValidatePassword(newPassword); err != nil {
		return err
	}
	if err := s.limits.AdmitOldPassword(ctx, user.ID); err != nil {
		return err
	}
	if !utils.CheckPasswordHash(oldPassword, user.PasswordHash) {
		if err := s.limits.FinishOldPassword(ctx, user.ID, repositories.FinishFailed); err != nil {
			return err
		}
		return models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidCredentials, msgWrongOldPassword)
	}
	if err := s.limits.FinishOldPassword(ctx, user.ID, repositories.FinishSucceeded); err != nil {
		return err
	}
	hash, err := utils.HashPassword(newPassword)
	if err != nil {
		return err
	}
	err = s.tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := database.SetLocalLockTimeout(ctx, database.DefaultLockTimeout); err != nil {
			return err
		}
		locked, err := s.users.FindByIDForNoKeyUpdate(ctx, user.ID)
		if err != nil {
			return err
		}
		locked.PasswordHash = hash
		locked.UpdatedAt = s.now()
		if err := s.users.UpdateColumns(ctx, locked, UserPasswordColumns...); err != nil {
			return err
		}
		_, err = s.sessions.RevokeAllOfUser(ctx, user.ID, sessionID, RevokePasswordChanged, locked.UpdatedAt)
		return err
	})
	if err != nil {
		return infra(err)
	}
	// After the commit: every other session's open connections close at once.
	s.hooks.SessionsRevoked(ctx, SessionRevocation{UserID: user.ID, KeepSessionID: sessionID})
	return nil
}
