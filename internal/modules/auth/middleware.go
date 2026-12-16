package auth

import (
	"strings"

	"github.com/labstack/echo/v4"

	"new_project/internal/models"
)

// userContextKey is where RequireAuth stores the authenticated user.
const userContextKey = "auth.user"

const msgUnauthorized = "invalid or expired token"

// Guard holds what RequireAuth needs.
type Guard struct {
	tokens *JwtService
	users  UserRepository
}

// NewGuard returns the authentication guard.
//
// @inject
func NewGuard(tokens *JwtService, users UserRepository) *Guard {
	return &Guard{tokens: tokens, users: users}
}

// RequireAuth accepts a request with a valid access token of an active user and stores the user
// (CurrentUser). Every token or account failure is the same 401 (a missing, malformed, expired,
// forged or refresh token; an unknown, deleted or inactive user), so the answer reveals nothing.
// A database failure is a 503, never a 401: an outage must not log users out.
func (g *Guard) RequireAuth() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			header := c.Request().Header.Get(echo.HeaderAuthorization)
			if !strings.HasPrefix(header, "Bearer ") {
				return unauthorized()
			}
			userID, err := g.tokens.ValidateAccess(strings.TrimPrefix(header, "Bearer "))
			if err != nil {
				return unauthorized()
			}
			user, err := g.users.FindByID(c.Request().Context(), userID)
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
