package server

import (
	"github.com/labstack/echo/v4"

	"new_project/internal/core/container"
	"new_project/internal/modules/access"
)

// The access module's part of the router: the admin routes of roles and permissions. Reading needs a
// permission code; every change is SUPER_ADMIN only (an ADMIN who could grant could grant himself).
// Remove this file with the access module.
func init() {
	registerRoutes(func(_ *echo.Echo, api *echo.Group, c *container.Container) {
		h, svc, guard := c.Access.Handler, c.Access.Service, c.Auth.Guard
		admin := api.Group("/admin", guard.RequireAuth())
		superAdmin := access.RequireRoles()
		admin.GET("/permissions", h.ListPermissions, svc.RequirePermission(access.PermPermissionRead))
		admin.GET("/users/:id/permissions", h.AdminPermissions, svc.RequirePermission(access.PermAdminPermissionRead))
		admin.PUT("/users/:id/permissions/:code", h.Grant, superAdmin)
		admin.DELETE("/users/:id/permissions/:code", h.Revoke, superAdmin)
		admin.PUT("/users/:id/role", h.SetRole, superAdmin)
	})
}
