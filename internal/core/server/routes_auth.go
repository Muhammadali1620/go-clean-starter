package server

import (
	"github.com/labstack/echo/v4"

	"new_project/internal/core/container"
	"new_project/internal/core/middleware"
)

// The auth module's part of the router: registration, login, refresh, logout, the password change and
// GET /me (every answer no-store: they carry tokens or the user), and the global rate limiter counts
// requests with a valid access token per user. Remove this file with the auth module.
func init() {
	tokenValidator = func(c *container.Container) middleware.AccessTokenValidator {
		return c.Auth.JwtService
	}
	registerRoutes(func(_ *echo.Echo, api *echo.Group, c *container.Container) {
		h, guard := c.Auth.Handler, c.Auth.Guard
		auth := api.Group("/auth", middleware.NoStore())
		auth.POST("/register", h.Register)
		auth.POST("/login", h.Login)
		auth.POST("/refresh", h.Refresh)
		auth.POST("/logout", h.Logout, guard.RequireAuth())
		auth.POST("/logout-all", h.LogoutAll, guard.RequireAuth())
		auth.POST("/change-password", h.ChangePassword, guard.RequireAuth())
		api.GET("/me", h.Me, guard.RequireAuth(), middleware.NoStore())
	})
}
