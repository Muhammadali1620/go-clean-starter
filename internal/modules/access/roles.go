// Package access is the authorization module: role checks today; permissions, CheckAccess and
// generated permission codes later. It depends on the auth module; auth never imports it.
package access

import (
	"github.com/labstack/echo/v4"

	"new_project/internal/models"
	"new_project/internal/modules/auth"
)

// RequireRoles accepts a request of an authenticated user whose role is one of roles; SUPER_ADMIN
// always passes. Mount it after auth's RequireAuth: without an authenticated user it answers 401,
// with a wrong role one neutral 403.
func RequireRoles(roles ...auth.Role) echo.MiddlewareFunc {
	allowed := make(map[auth.Role]bool, len(roles))
	for _, r := range roles {
		allowed[r] = true
	}
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			user, ok := auth.CurrentUser(c)
			if !ok {
				return models.NewAppError(models.ErrorTypeUnauthorized, models.ErrCodeUnauthorized, "authentication required")
			}
			if user.Role != auth.RoleSuperAdmin && !allowed[user.Role] {
				return models.NewAppError(models.ErrorTypeForbidden, models.ErrCodeForbidden, "access denied")
			}
			return next(c)
		}
	}
}
