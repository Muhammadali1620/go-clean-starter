package access

// PermissionCode is a permission code of the permissions table. Every code a caller passes to
// CheckAccess or RequirePermission is one of the generated constants (permission_code_gen.go); a guard
// test fails on a literal or a code missing from the seed.
type PermissionCode string
