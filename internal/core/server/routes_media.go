package server

import (
	"os"
	"strconv"

	"github.com/labstack/echo/v4"

	"new_project/internal/core/container"
	"new_project/internal/core/middleware"
	// >>> module: access
	"new_project/internal/modules/access"
	// <<< module: access
	"new_project/internal/modules/auth"
	"new_project/internal/modules/media"
)

// Upload limits per user: one upload per two seconds on average, bursts of five.
const (
	uploadRPS   = 0.5
	uploadBurst = 5
)

// The media module's routes. Remove this file with the module.
func init() {
	registerRoutes(func(e *echo.Echo, api *echo.Group, c *container.Container) {
		// Uploaded files: never sniffed as HTML or script.
		e.GET(media.URLPrefix+"/*", echo.StaticDirectoryHandler(os.DirFS(c.Config.UploadDir), false), middleware.NoSniff())

		perUser := middleware.KeyedRateLimit(uploadRPS, uploadBurst, func(ctx echo.Context) string {
			if user, ok := auth.CurrentUser(ctx); ok {
				return strconv.FormatInt(user.ID, 10)
			}
			return ""
		})
		api.POST("/media/upload", c.Media.Handler.Upload,
			c.Auth.Guard.RequireAuth(),
			// >>> module: access
			// With the default roles this admits every role; without the access module RequireAuth alone does the same.
			access.RequireRoles(auth.RoleUser, auth.RoleAdmin),
			// <<< module: access
			perUser,
			media.LimitUploads(media.MaxConcurrentUploads, media.UploadWait),
		)
	})
}
