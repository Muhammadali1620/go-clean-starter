package access

import (
	"time"

	"github.com/uptrace/bun"
)

// Permission is one permission code (the seed inserts them; codes are never deleted).
type Permission struct {
	bun.BaseModel `bun:"table:permissions,alias:p"`

	ID          int64             `bun:"id,pk,autoincrement" json:"id" example:"7"`
	Code        PermissionCode    `bun:"code,notnull" json:"code" example:"ADMIN_PERMISSION_READ"`
	Description map[string]string `bun:"description,type:jsonb,notnull" json:"description"`
	CreatedAt   time.Time         `bun:"created_at,notnull" json:"created_at" example:"2026-01-01T12:00:00Z"`
}

// AdminPermission grants one permission to one ADMIN. A revoke sets IsActive false (the row stays as
// the audit of who granted and revoked it).
type AdminPermission struct {
	bun.BaseModel `bun:"table:admin_permissions,alias:ap"`

	ID           int64     `bun:"id,pk,autoincrement"`
	AdminID      int64     `bun:"admin_id,notnull"`
	PermissionID int64     `bun:"permission_id,notnull"`
	IsActive     bool      `bun:"is_active,notnull"`
	CreatedAt    time.Time `bun:"created_at,notnull"`
	UpdatedAt    time.Time `bun:"updated_at,notnull"`
	CreatedBy    int64     `bun:"created_by,nullzero"`
	UpdatedBy    int64     `bun:"updated_by,nullzero"`
}
