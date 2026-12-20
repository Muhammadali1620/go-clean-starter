package access

import (
	"context"
	"time"

	"github.com/uptrace/bun"

	"new_project/internal/core/database"
	"new_project/internal/modules/auth"
)

// SuperAdminLockNS is the advisory lock class (key 0) of every change to the set of super admins: the
// first-super-admin command and a role change take it in their transaction, so "no super admin yet"
// and "not the last super admin" are decided one at a time.
const SuperAdminLockNS int32 = 0x53555041 // "SUPA"

// Repository reads and writes the permissions and the grants.
type Repository interface {
	// HasActivePermission reports whether adminID holds an active grant of code.
	HasActivePermission(ctx context.Context, adminID int64, code PermissionCode) (bool, error)
	// ListPermissions returns every permission, sorted by code.
	ListPermissions(ctx context.Context) ([]Permission, error)
	// FindPermission returns the permission of code; no row is NotFound.
	FindPermission(ctx context.Context, code PermissionCode) (*Permission, error)
	// ActiveCodesOf returns the codes adminID holds, sorted.
	ActiveCodesOf(ctx context.Context, adminID int64) ([]PermissionCode, error)
	// Grant makes adminID's grant of permissionID active (inserting it when new).
	Grant(ctx context.Context, adminID, permissionID, by int64, at time.Time) error
	// Revoke makes adminID's grant of permissionID inactive; no grant is no change.
	Revoke(ctx context.Context, adminID, permissionID, by int64, at time.Time) error
	// RevokeAllOf makes every grant of adminID inactive.
	RevokeAllOf(ctx context.Context, adminID, by int64, at time.Time) error
	// LockSuperAdmins takes the SuperAdminLockNS advisory lock until the transaction ends.
	LockSuperAdmins(ctx context.Context) error
	// CountActiveSuperAdminsExcept counts the active, not deleted super admins other than userID.
	CountActiveSuperAdminsExcept(ctx context.Context, userID int64) (int, error)
	// AnySuperAdmin reports whether any super admin row exists, inactive and deleted ones included.
	AnySuperAdmin(ctx context.Context) (bool, error)
}

type repository struct {
	db *bun.DB
}

// NewRepository returns the access repository.
//
// @inject
func NewRepository(db *bun.DB) Repository {
	return &repository{db: db}
}

func (r *repository) HasActivePermission(ctx context.Context, adminID int64, code PermissionCode) (bool, error) {
	ok, err := database.IDB(ctx, r.db).NewSelect().Model((*AdminPermission)(nil)).
		Join("JOIN permissions AS p ON p.id = ap.permission_id").
		Where("ap.admin_id = ?", adminID).
		Where("ap.is_active").
		Where("p.code = ?", code).
		Exists(ctx)
	if err != nil {
		return false, database.MapDBError(err)
	}
	return ok, nil
}

func (r *repository) ListPermissions(ctx context.Context) ([]Permission, error) {
	var out []Permission
	if err := database.IDB(ctx, r.db).NewSelect().Model(&out).Order("p.code").Scan(ctx); err != nil {
		return nil, database.MapDBError(err)
	}
	return out, nil
}

func (r *repository) FindPermission(ctx context.Context, code PermissionCode) (*Permission, error) {
	var p Permission
	if err := database.IDB(ctx, r.db).NewSelect().Model(&p).Where("p.code = ?", code).Scan(ctx); err != nil {
		return nil, database.MapDBError(err)
	}
	return &p, nil
}

func (r *repository) ActiveCodesOf(ctx context.Context, adminID int64) ([]PermissionCode, error) {
	var codes []PermissionCode
	err := database.IDB(ctx, r.db).NewSelect().Model((*AdminPermission)(nil)).
		ColumnExpr("p.code").
		Join("JOIN permissions AS p ON p.id = ap.permission_id").
		Where("ap.admin_id = ?", adminID).
		Where("ap.is_active").
		Order("p.code").
		Scan(ctx, &codes)
	if err != nil {
		return nil, database.MapDBError(err)
	}
	return codes, nil
}

func (r *repository) Grant(ctx context.Context, adminID, permissionID, by int64, at time.Time) error {
	row := &AdminPermission{AdminID: adminID, PermissionID: permissionID, IsActive: true,
		CreatedAt: at, UpdatedAt: at, CreatedBy: by, UpdatedBy: by}
	_, err := database.IDB(ctx, r.db).NewInsert().Model(row).
		On("CONFLICT (admin_id, permission_id) DO UPDATE").
		Set("is_active = EXCLUDED.is_active").
		Set("updated_at = EXCLUDED.updated_at").
		Set("updated_by = EXCLUDED.updated_by").
		Exec(ctx)
	return database.MapDBError(err)
}

func (r *repository) Revoke(ctx context.Context, adminID, permissionID, by int64, at time.Time) error {
	_, err := database.IDB(ctx, r.db).NewUpdate().Model((*AdminPermission)(nil)).
		Set("is_active = false").
		Set("updated_at = ?", at).
		Set("updated_by = ?", by).
		Where("admin_id = ?", adminID).
		Where("permission_id = ?", permissionID).
		Where("is_active").
		Exec(ctx)
	return database.MapDBError(err)
}

func (r *repository) RevokeAllOf(ctx context.Context, adminID, by int64, at time.Time) error {
	_, err := database.IDB(ctx, r.db).NewUpdate().Model((*AdminPermission)(nil)).
		Set("is_active = false").
		Set("updated_at = ?", at).
		Set("updated_by = ?", by).
		Where("admin_id = ?", adminID).
		Where("is_active").
		Exec(ctx)
	return database.MapDBError(err)
}

func (r *repository) LockSuperAdmins(ctx context.Context) error {
	_, err := database.IDB(ctx, r.db).ExecContext(ctx, "SELECT pg_advisory_xact_lock(?, 0)", SuperAdminLockNS)
	return database.MapDBError(err)
}

func (r *repository) CountActiveSuperAdminsExcept(ctx context.Context, userID int64) (int, error) {
	n, err := database.IDB(ctx, r.db).NewSelect().Model((*auth.User)(nil)).
		Where("u.role = ?", auth.RoleSuperAdmin).
		Where("u.is_active").
		Where("u.id <> ?", userID).
		Count(ctx)
	if err != nil {
		return 0, database.MapDBError(err)
	}
	return n, nil
}

func (r *repository) AnySuperAdmin(ctx context.Context) (bool, error) {
	ok, err := database.IDB(ctx, r.db).NewSelect().Model((*auth.User)(nil)).
		WhereAllWithDeleted().
		Where("u.role = ?", auth.RoleSuperAdmin).
		Exists(ctx)
	if err != nil {
		return false, database.MapDBError(err)
	}
	return ok, nil
}
