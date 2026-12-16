package server

import (
	"github.com/labstack/echo/v4"

	"new_project/internal/core/container"
	"new_project/internal/core/middleware"
)

// The auth module's part of the router: GET /me, and the global rate limiter counts requests
// with a valid access token per user. Remove this file with the auth module.
func init() {
	tokenValidator = func(c *container.Container) middleware.AccessTokenValidator {
		return c.Auth.Jwt
	}
	registerRoutes(func(_ *echo.Echo, api *echo.Group, c *container.Container) {
		api.GET("/me", c.Auth.Handler.Me, c.Auth.Guard.RequireAuth(), middleware.NoStore())
	})
}
