package auth

import (
	"context"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"new_project/internal/core/clock"
	"new_project/internal/models"
)

// userContextKey, sessionContextKey and expiryContextKey are where RequireAuth stores the
// authenticated user, the session of its access token and the token's expiry.
const (
	userContextKey    = "auth.user"
	sessionContextKey = "auth.session"
	expiryContextKey  = "auth.expiry"
)

const msgUnauthorized = "invalid or expired token"

// Guard holds what RequireAuth needs.
type Guard struct {
	tokens *JwtService
	users  UserRepository
	now    func() time.Time
}

// NewGuard returns the authentication guard.
//
// @inject
func NewGuard(tokens *JwtService, users UserRepository) *Guard {
	return &Guard{tokens: tokens, users: users, now: clock.NowUTC}
}

// Principal is who an access token authenticates: the user, the token's session and the token's
// expiry (UTC).
type Principal struct {
	User      *User
	SessionID int64
	ExpiresAt time.Time
}

// Authenticate checks an access token exactly as RequireAuth does (RequireAuth calls it; so does the
// WebSocket upgrade): a valid access token (ParseAccess), then CheckSession. Every token or account
// failure is the same 401; a database failure is a 503.
func (g *Guard) Authenticate(ctx context.Context, rawToken string) (Principal, error) {
	claims, err := g.tokens.ParseAccess(rawToken)
	if err != nil {
		return Principal{}, unauthorized()
	}
	user, err := g.CheckSession(ctx, claims.UserID, claims.SessionID)
	if err != nil {
		return Principal{}, err
	}
	return Principal{User: user, SessionID: claims.SessionID, ExpiresAt: claims.ExpiresAt}, nil
}

// CheckSession returns the user of a session that is live now: the user and the session are read in
// ONE query (not soft-deleted, the session theirs, not revoked, not expired) and the user is active.
// No such session, or an inactive user, is the 401 of RequireAuth; a database failure is a 503, never
// a 401: an outage must not log users out.
func (g *Guard) CheckSession(ctx context.Context, userID, sessionID int64) (*User, error) {
	user, err := g.users.FindBySession(ctx, userID, sessionID, g.now())
	if err != nil {
		if models.IsErrorType(err, models.ErrorTypeNotFound) {
			return nil, unauthorized()
		}
		// A new AppError, not NewAppErrorWrap: wrapping keeps the inner (500) type.
		return nil, &models.AppError{Type: models.ErrorTypeServiceUnavailable, Code: models.ErrCodeServiceUnavailable,
			Message: "authentication is temporarily unavailable, please retry", Err: err}
	}
	if !user.IsActive {
		return nil, unauthorized()
	}
	return user, nil
}

// LiveSessions returns which of the session ids are live now (CheckSession's rule, batched): the
// WebSocket module's periodic re-check. A database failure is returned as it is: the caller must
// treat it as "unknown", never as "revoked".
func (g *Guard) LiveSessions(ctx context.Context, ids []int64) ([]int64, error) {
	return g.users.LiveSessionIDs(ctx, ids, g.now())
}

// RequireAuth accepts a request with a valid access token of an active user whose session is live
// (Authenticate), and stores the user, the session and the token's expiry (CurrentUser,
// CurrentSessionID, CurrentAccessExpiry). The user and the session are read in ONE query, so a logout
// or a revocation ends the session's access tokens at once. Every token or account failure is the
// same 401 (a missing, malformed, expired, forged or refresh token; an unknown, deleted or inactive
// user; a revoked or expired session), so the answer reveals nothing. A database failure is a 503,
// never a 401: an outage must not log users out.
func (g *Guard) RequireAuth() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			header := c.Request().Header.Get(echo.HeaderAuthorization)
			if !strings.HasPrefix(header, "Bearer ") {
				return unauthorized()
			}
			p, err := g.Authenticate(c.Request().Context(), strings.TrimPrefix(header, "Bearer "))
			if err != nil {
				return err
			}
			c.Set(userContextKey, p.User)
			c.Set(sessionContextKey, p.SessionID)
			c.Set(expiryContextKey, p.ExpiresAt)
			return next(c)
		}
	}
}

func unauthorized() error {
	return models.NewAppError(models.ErrorTypeUnauthorized, models.ErrCodeUnauthorized, msgUnauthorized)
}

// CurrentUser returns the user RequireAuth stored.
func CurrentUser(c echo.Context) (*User, bool) {
	user, ok := c.Get(userContextKey).(*User)
	return user, ok && user != nil
}

// CurrentSessionID returns the session of the request's access token (RequireAuth stored it).
func CurrentSessionID(c echo.Context) (int64, bool) {
	id, ok := c.Get(sessionContextKey).(int64)
	return id, ok && id > 0
}

// CurrentAccessExpiry returns the expiry of the request's access token (RequireAuth stored it).
func CurrentAccessExpiry(c echo.Context) (time.Time, bool) {
	exp, ok := c.Get(expiryContextKey).(time.Time)
	return exp, ok && !exp.IsZero()
}
