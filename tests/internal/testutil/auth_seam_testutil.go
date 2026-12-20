package testutil

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"new_project/internal/models"
	"new_project/internal/modules/auth"
)

// The auth seam: the only harness file that imports the auth module (a guard holds it). Tokens,
// sessions and user fixtures reach the module through here.

// DefaultUserPassword is the password of every CreateUser fixture (WithPassword changes it).
const DefaultUserPassword = "fixture-pass-1"

// Session opens a session of user directly in the database (never through the production service)
// and returns its token pair (generation 1) and the session id.
func (a *App) Session(t testing.TB, user *auth.User) (auth.TokenPair, int64) {
	t.Helper()
	ctx := context.Background()
	var id int64
	if err := a.DB.NewRaw("SELECT nextval(pg_get_serial_sequence('user_sessions', 'id'))").Scan(ctx, &id); err != nil {
		t.Fatalf("testutil: failed to reserve a session id: %v", err)
	}
	pair, err := a.Container.Auth.JwtService.IssuePair(user.ID, id, 1)
	if err != nil {
		t.Fatalf("testutil: failed to issue a token: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	sum := sha256.Sum256([]byte(pair.RefreshToken))
	Insert(t, a.DB, &auth.UserSession{
		ID: id, UserID: user.ID, TokenHash: sum[:], Generation: 1, ExpiresAt: pair.RefreshExpiresAt,
		UserAgent: "testutil", IP: "127.0.0.1", CreatedAt: now, UpdatedAt: now,
	})
	return pair, id
}

// Token mints a valid access token for user, of a new session.
func (a *App) Token(t testing.TB, user *auth.User) string {
	t.Helper()
	pair, _ := a.Session(t, user)
	return pair.AccessToken
}

// RefreshToken mints a valid refresh token for user, of a new session.
func (a *App) RefreshToken(t testing.TB, user *auth.User) string {
	t.Helper()
	pair, _ := a.Session(t, user)
	return pair.RefreshToken
}

// UserOption customises CreateUser.
type UserOption func(*auth.User)

// WithInactive creates the user deactivated.
func WithInactive() UserOption { return func(u *auth.User) { u.IsActive = false } }

// WithLogin creates the user with this (normalised) login.
func WithLogin(login string) UserOption { return func(u *auth.User) { u.Login = auth.LoginID(login) } }

// WithPassword creates the user with this password (hashed at the harness's fast cost).
func WithPassword(t testing.TB, password string) UserOption {
	hash := PasswordHash(t, password)
	return func(u *auth.User) { u.PasswordHash = hash }
}

// fixtureLogins numbers the fixture logins of the process (each test database is a fresh clone).
var fixtureLogins atomic.Int64

// NextLogin returns a fresh valid login (+1555 and 7 digits).
func NextLogin() string {
	return fmt.Sprintf("+1555%07d", fixtureLogins.Add(1))
}

// CreateUser inserts an active user with role, a fresh login and DefaultUserPassword.
func CreateUser(t testing.TB, db bun.IDB, role auth.Role, opts ...UserOption) *auth.User {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	u := &auth.User{
		AuditModel:   models.AuditModel{CreatedAt: now, UpdatedAt: now},
		Login:        auth.LoginID(NextLogin()),
		PasswordHash: PasswordHash(t, DefaultUserPassword),
		Role:         role,
		IsActive:     true,
	}
	for _, opt := range opts {
		opt(u)
	}
	Insert(t, db, u)
	return u
}
