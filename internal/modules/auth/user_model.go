// Package auth is the authentication module: users, tokens and the RequireAuth middleware. Its
// table is the "auth" block of the init migration. The core never imports it; the container,
// the route files and the test harness's single seam (tests/internal/testutil/auth_seam_testutil.go)
// do. Login and registration flows are a project's own (phone and SMS, email, ...).
package auth

import (
	"github.com/uptrace/bun"

	"new_project/internal/models"
)

// Role is a user's role. The users.role CHECK constraint lists the same values.
type Role string

// The roles. SUPER_ADMIN passes every role check.
const (
	RoleSuperAdmin Role = "SUPER_ADMIN"
	RoleAdmin      Role = "ADMIN"
	RoleUser       Role = "USER"
)

// User is an account. Times are UTC (TIMESTAMPTZ).
type User struct {
	bun.BaseModel `bun:"table:users,alias:u"`
	models.AuditModel

	Role     Role `bun:"role,notnull" json:"role" example:"USER"`
	IsActive bool `bun:"is_active,notnull" json:"is_active" example:"true"`
}
