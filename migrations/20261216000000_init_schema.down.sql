-- The init migration's down script: drops everything the up script creates, in reverse order,
-- every statement idempotent (IF EXISTS).

-- >>> module: auth
DROP INDEX IF EXISTS users_role_idx;
DROP TABLE IF EXISTS users;
-- <<< module: auth
