package access

// PermissionResponse is one permission code with its descriptions (by language).
type PermissionResponse struct {
	Code        PermissionCode    `json:"code" example:"ADMIN_PERMISSION_READ"`
	Description map[string]string `json:"description" example:"en:ADMIN PERMISSION READ"`
}

// AdminPermissionsResponse is the codes a user holds.
type AdminPermissionsResponse struct {
	UserID int64            `json:"user_id" example:"42"`
	Codes  []PermissionCode `json:"codes" example:"ADMIN_PERMISSION_READ,USER_READ"`
}

// SetRoleRequest is the body of a role change: SUPER_ADMIN, ADMIN or USER.
type SetRoleRequest struct {
	Role string `json:"role" validate:"required,max=32" example:"ADMIN"`
}
