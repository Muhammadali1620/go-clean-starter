// Package auth is the authentication module: users, registration, login, sessions with rotating
// refresh tokens, the login limits and the RequireAuth middleware. Its tables are the "auth" block of
// the init migration. The core never imports it; the container, the route files and the test
// harness's single seam (tests/internal/testutil/auth_seam_testutil.go) do. CONTRIBUTING.md "Auth"
// describes the flows.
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

// Roles lists every role (the users.role CHECK constraint lists the same).
var Roles = []Role{RoleSuperAdmin, RoleAdmin, RoleUser}

// ParseRole returns the role named raw; any other value is a 400 naming the field.
func ParseRole(raw string) (Role, error) {
	for _, r := range Roles {
		if string(r) == raw {
			return r, nil
		}
	}
	return "", models.NewAppError(models.ErrorTypeValidation, models.ErrCodeValidationFailed,
		"field 'role' must be one of [SUPER_ADMIN ADMIN USER]")
}

// User is an account. Times are UTC (TIMESTAMPTZ).
type User struct {
	bun.BaseModel `bun:"table:users,alias:u"`
	models.AuditModel

	Login        LoginID `bun:"login,notnull" json:"login" example:"+998901234567"`
	PasswordHash string  `bun:"password_hash,notnull" json:"-"`
	Role         Role    `bun:"role,notnull" json:"role" example:"USER"`
	IsActive     bool    `bun:"is_active,notnull" json:"is_active" example:"true"`
}
