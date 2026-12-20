-- The init migration's down script: drops everything the up script creates, in reverse order,
-- every statement idempotent (IF EXISTS).

-- >>> module: access
DROP INDEX IF EXISTS admin_permissions_perm_idx;
DROP INDEX IF EXISTS admin_permissions_admin_perm_key;
DROP TABLE IF EXISTS admin_permissions;
DROP INDEX IF EXISTS permissions_code_key;
DROP TABLE IF EXISTS permissions;
-- <<< module: access

-- >>> module: auth
DROP INDEX IF EXISTS user_sessions_user_active_idx;
DROP TABLE IF EXISTS user_sessions;
DROP INDEX IF EXISTS users_login_key;
DROP INDEX IF EXISTS users_role_idx;
DROP TABLE IF EXISTS users;
-- <<< module: auth
