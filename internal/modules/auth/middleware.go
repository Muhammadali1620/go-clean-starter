package auth

import (
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"new_project/internal/core/clock"
	"new_project/internal/models"
)

// userContextKey and sessionContextKey are where RequireAuth stores the authenticated user and the
// session of its access token.
const (
	userContextKey    = "auth.user"
	sessionContextKey = "auth.session"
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

// RequireAuth accepts a request with a valid access token of an active user whose session is live,
// and stores the user and the session (CurrentUser, CurrentSessionID). The user and the session are
// read in ONE query, so a logout or a revocation ends the session's access tokens at once. Every
// token or account failure is the same 401 (a missing, malformed, expired, forged or refresh token;
// an unknown, deleted or inactive user; a revoked or expired session), so the answer reveals nothing.
// A database failure is a 503, never a 401: an outage must not log users out.
func (g *Guard) RequireAuth() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			header := c.Request().Header.Get(echo.HeaderAuthorization)
			if !strings.HasPrefix(header, "Bearer ") {
				return unauthorized()
			}
			claims, err := g.tokens.ParseAccess(strings.TrimPrefix(header, "Bearer "))
			if err != nil {
				return unauthorized()
			}
			user, err := g.users.FindBySession(c.Request().Context(), claims.UserID, claims.SessionID, g.now())
			if err != nil {
				if models.IsErrorType(err, models.ErrorTypeNotFound) {
					return unauthorized()
				}
				// A new AppError, not NewAppErrorWrap: wrapping keeps the inner (500) type.
				return &models.AppError{Type: models.ErrorTypeServiceUnavailable, Code: models.ErrCodeServiceUnavailable,
					Message: "authentication is temporarily unavailable, please retry", Err: err}
			}
			if !user.IsActive {
				return unauthorized()
			}
			c.Set(userContextKey, user)
			c.Set(sessionContextKey, claims.SessionID)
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
