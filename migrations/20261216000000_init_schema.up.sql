-- The init migration. Until the first server holds real data, this file is the whole schema,
-- written in its final form: a column goes into its table's one CREATE TABLE, an index right
-- after its table. Never ALTER TABLE, never a DO block (tests/schema fails on either). Every
-- statement is idempotent, so a second run changes nothing. Each module's objects sit between its
-- markers. Every time column is TIMESTAMPTZ (UTC).

-- >>> module: auth
CREATE TABLE IF NOT EXISTS users (
    id          BIGSERIAL PRIMARY KEY,
    role        TEXT        NOT NULL CONSTRAINT users_role_check CHECK (role IN ('SUPER_ADMIN', 'ADMIN', 'USER')),
    is_active   BOOLEAN     NOT NULL DEFAULT TRUE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at  TIMESTAMPTZ,
    created_by  BIGINT,
    updated_by  BIGINT
);
CREATE INDEX IF NOT EXISTS users_role_idx ON users (role) WHERE deleted_at IS NULL;
-- <<< module: auth
