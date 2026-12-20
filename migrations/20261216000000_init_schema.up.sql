-- The init migration. Until the freeze (migrations/migrations.sum, written once on the first-install
-- day) this file is the whole schema, written in its final form: a column goes into its table's one CREATE TABLE, an index right
-- after its table. Never ALTER TABLE, never a DO block (tests/schema fails on either). Every
-- statement is idempotent, so a second run changes nothing. Each module's objects sit between its
-- markers. Every time column is TIMESTAMPTZ (UTC).

-- >>> module: auth
-- login: the normalised login identifier (auth.ParseLoginID decides its format; no CHECK here, so
-- the format lives in one place). password_hash: bcrypt.
CREATE TABLE IF NOT EXISTS users (
    id            BIGSERIAL PRIMARY KEY,
    login         TEXT        NOT NULL,
    password_hash TEXT        NOT NULL,
    role          TEXT        NOT NULL CONSTRAINT users_role_check CHECK (role IN ('SUPER_ADMIN', 'ADMIN', 'USER')),
    is_active     BOOLEAN     NOT NULL DEFAULT TRUE,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at    TIMESTAMPTZ,
    created_by    BIGINT,
    updated_by    BIGINT
);
CREATE INDEX IF NOT EXISTS users_role_idx ON users (role) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS users_login_key ON users (login) WHERE deleted_at IS NULL;

-- One row per login session: one family of refresh tokens. Only the SHA-256 of the current refresh
-- token is stored; each refresh replaces it and increments generation. A session is revoked, never
-- deleted (revoked_at and revoke_reason, both or neither).
CREATE TABLE IF NOT EXISTS user_sessions (
    id            BIGSERIAL PRIMARY KEY,
    user_id       BIGINT      NOT NULL REFERENCES users (id),
    token_hash    BYTEA       NOT NULL CONSTRAINT user_sessions_hash_len CHECK (octet_length(token_hash) = 32),
    generation    INT         NOT NULL CONSTRAINT user_sessions_gen_pos CHECK (generation >= 1),
    expires_at    TIMESTAMPTZ NOT NULL,
    revoked_at    TIMESTAMPTZ,
    revoke_reason TEXT        CONSTRAINT user_sessions_reason_check
                              CHECK (revoke_reason IN ('LOGOUT', 'LOGOUT_ALL', 'PASSWORD_CHANGED', 'TOKEN_REUSED')),
    user_agent    TEXT        NOT NULL,
    ip            TEXT        NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT user_sessions_revoked_pair CHECK ((revoked_at IS NULL) = (revoke_reason IS NULL))
);
CREATE INDEX IF NOT EXISTS user_sessions_user_active_idx ON user_sessions (user_id) WHERE revoked_at IS NULL;
-- <<< module: auth

-- >>> module: access
-- The permission codes: permgen's repeatable seed (migrations/repeatable/permissions_seed.sql) inserts
-- them on every migrator up; a code is never deleted.
CREATE TABLE IF NOT EXISTS permissions (
    id          BIGSERIAL PRIMARY KEY,
    code        TEXT        NOT NULL CONSTRAINT permissions_code_check CHECK (code ~ '^[A-Z][A-Z0-9_]{0,99}$'),
    description JSONB       NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS permissions_code_key ON permissions (code);

-- One row per (ADMIN, permission) ever granted; a revoke sets is_active false (the row is the audit).
CREATE TABLE IF NOT EXISTS admin_permissions (
    id            BIGSERIAL PRIMARY KEY,
    admin_id      BIGINT      NOT NULL REFERENCES users (id),
    permission_id BIGINT      NOT NULL REFERENCES permissions (id),
    is_active     BOOLEAN     NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    created_by    BIGINT,
    updated_by    BIGINT
);
CREATE UNIQUE INDEX IF NOT EXISTS admin_permissions_admin_perm_key ON admin_permissions (admin_id, permission_id);
CREATE INDEX IF NOT EXISTS admin_permissions_perm_idx ON admin_permissions (permission_id);
-- <<< module: access
