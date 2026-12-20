package auth

import (
	"time"

	"github.com/uptrace/bun"
)

// RevokeReason is why a session ended. The user_sessions.revoke_reason CHECK constraint lists the same
// values.
type RevokeReason string

// The revoke reasons.
const (
	RevokeLogout          RevokeReason = "LOGOUT"
	RevokeLogoutAll       RevokeReason = "LOGOUT_ALL"
	RevokePasswordChanged RevokeReason = "PASSWORD_CHANGED"
	// RevokeTokenReused: a refresh token that had been rotated away came back (a stolen copy, or the
	// owner's after the thief refreshed): the whole session ends.
	RevokeTokenReused RevokeReason = "TOKEN_REUSED"
)

// UserSession is one login: one family of refresh tokens. Only the SHA-256 of the current refresh
// token is stored; each refresh replaces it and increments Generation. Times are UTC.
//
// @no-permissions
type UserSession struct {
	bun.BaseModel `bun:"table:user_sessions,alias:us"`

	ID           int64        `bun:"id,pk,autoincrement"`
	UserID       int64        `bun:"user_id,notnull"`
	TokenHash    []byte       `bun:"token_hash,notnull"`
	Generation   int          `bun:"generation,notnull"`
	ExpiresAt    time.Time    `bun:"expires_at,notnull"`
	RevokedAt    time.Time    `bun:"revoked_at,nullzero"`
	RevokeReason RevokeReason `bun:"revoke_reason,nullzero"`
	UserAgent    string       `bun:"user_agent,notnull"`
	IP           string       `bun:"ip,notnull"`
	CreatedAt    time.Time    `bun:"created_at,notnull"`
	UpdatedAt    time.Time    `bun:"updated_at,notnull"`
}
