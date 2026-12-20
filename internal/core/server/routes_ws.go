package server

import (
	"github.com/labstack/echo/v4"

	"new_project/internal/core/container"
	"new_project/internal/core/middleware"
)

// The WebSocket module's part of the router, mounted only when WS_ENABLED=true: the upgrade (it
// authenticates the request itself, a token in its subprotocol list or a one-time ticket) and the
// ticket route behind RequireAuth (no-store: it carries a credential). Remove this file with the ws
// module.
func init() {
	registerRoutes(func(_ *echo.Echo, api *echo.Group, c *container.Container) {
		if !c.Config.WS.Enabled {
			return
		}
		h := c.Ws.Handler
		api.GET("/ws", h.Upgrade)
		api.POST("/ws/ticket", h.Ticket, c.Auth.Guard.RequireAuth(), middleware.NoStore())
	})
}
