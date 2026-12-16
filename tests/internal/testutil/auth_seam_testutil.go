package testutil

import (
	"testing"
	"time"

	"github.com/uptrace/bun"

	"new_project/internal/models"
	"new_project/internal/modules/auth"
)

// The auth seam: the only harness file that imports the auth module (a guard holds it). Tokens
// and user fixtures reach the module through here.

// Token mints a valid access token for user with the app's real JWT service.
func (a *App) Token(t testing.TB, user *auth.User) string {
	t.Helper()
	pair, err := a.Container.Auth.Jwt.IssuePair(user.ID)
	if err != nil {
		t.Fatalf("testutil: failed to issue a token: %v", err)
	}
	return pair.AccessToken
}

// RefreshToken mints a valid refresh token for user.
func (a *App) RefreshToken(t testing.TB, user *auth.User) string {
	t.Helper()
	pair, err := a.Container.Auth.Jwt.IssuePair(user.ID)
	if err != nil {
		t.Fatalf("testutil: failed to issue a token: %v", err)
	}
	return pair.RefreshToken
}

// UserOption customises CreateUser.
type UserOption func(*auth.User)

// WithInactive creates the user deactivated.
func WithInactive() UserOption { return func(u *auth.User) { u.IsActive = false } }

// CreateUser inserts an active user with role.
func CreateUser(t testing.TB, db bun.IDB, role auth.Role, opts ...UserOption) *auth.User {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	u := &auth.User{
		AuditModel: models.AuditModel{CreatedAt: now, UpdatedAt: now},
		Role:       role,
		IsActive:   true,
	}
	for _, opt := range opts {
		opt(u)
	}
	Insert(t, db, u)
	return u
}
