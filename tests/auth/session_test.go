package auth_test

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/models"
	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

// Logout ends the current session only: its access and refresh tokens stop at once; another session
// of the user goes on. A second logout with the dead token is a 401.
func TestAuth_LogoutEndsOnlyTheCurrentSession(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	current, sid := c.app.Session(t, user)
	other, _ := c.app.Session(t, user)

	resp := c.post(t, "/api/v1/auth/logout", current.AccessToken, "", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	assert.Equal(t, http.StatusUnauthorized, c.me(t, current.AccessToken).StatusCode)
	assert.Equal(t, http.StatusUnauthorized, c.refresh(t, current.RefreshToken).StatusCode)
	assert.Equal(t, http.StatusOK, c.me(t, other.AccessToken).StatusCode)
	for _, row := range sessionsOf(t, c.app, user.ID) {
		if row.ID == sid {
			assert.Equal(t, string(auth.RevokeLogout), row.RevokeReason)
		} else {
			assert.False(t, row.Revoked)
		}
	}
	assert.Equal(t, http.StatusUnauthorized, c.post(t, "/api/v1/auth/logout", current.AccessToken, "", nil).StatusCode)
	assert.Equal(t, http.StatusUnauthorized, c.post(t, "/api/v1/auth/logout", "", "", nil).StatusCode)
}

// Logout-all ends every session of the user, the current one included; another user's sessions stay.
func TestAuth_LogoutAllEndsEverySession(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	stranger := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	a, _ := c.app.Session(t, user)
	b, _ := c.app.Session(t, user)
	s, _ := c.app.Session(t, stranger)

	require.Equal(t, http.StatusOK, c.post(t, "/api/v1/auth/logout-all", a.AccessToken, "", nil).StatusCode)
	for _, p := range []auth.TokenPair{a, b} {
		assert.Equal(t, http.StatusUnauthorized, c.me(t, p.AccessToken).StatusCode)
		assert.Equal(t, http.StatusUnauthorized, c.refresh(t, p.RefreshToken).StatusCode)
	}
	for _, row := range sessionsOf(t, c.app, user.ID) {
		assert.Equal(t, string(auth.RevokeLogoutAll), row.RevokeReason)
	}
	assert.Equal(t, http.StatusOK, c.me(t, s.AccessToken).StatusCode, "another user's session stays")
}

// Change password: the new password works, the old one no longer does; every other session ends
// (PASSWORD_CHANGED) and the current one stays; a bad new password or a wrong current one changes
// nothing, and wrong current passwords are limited per user.
func TestAuth_ChangePassword(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	current, sid := c.app.Session(t, user)
	other, _ := c.app.Session(t, user)
	path := "/api/v1/auth/change-password"

	resp := c.post(t, path, current.AccessToken, "", map[string]string{"old_password": testutil.DefaultUserPassword, "new_password": "short"})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, "a bad new password: %s", resp.Body)
	resp = c.post(t, path, current.AccessToken, "", map[string]string{"old_password": "wrong-pass-1", "new_password": "brand-new-pass-1"})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, string(models.ErrCodeInvalidCredentials), errCode(t, resp))
	assert.Equal(t, http.StatusOK, c.me(t, other.AccessToken).StatusCode, "nothing changed yet")

	resp = c.post(t, path, current.AccessToken, "", map[string]string{"old_password": testutil.DefaultUserPassword, "new_password": "brand-new-pass-1"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	assert.Equal(t, http.StatusOK, c.me(t, current.AccessToken).StatusCode, "the current session stays")
	assert.Equal(t, http.StatusUnauthorized, c.me(t, other.AccessToken).StatusCode, "every other session ends")
	assert.Equal(t, http.StatusUnauthorized, c.refresh(t, other.RefreshToken).StatusCode)
	for _, row := range sessionsOf(t, c.app, user.ID) {
		if row.ID != sid {
			assert.Equal(t, string(auth.RevokePasswordChanged), row.RevokeReason)
		}
	}
	assert.Equal(t, http.StatusUnauthorized, c.login(t, string(user.Login), testutil.DefaultUserPassword, "").StatusCode)
	assert.Equal(t, http.StatusOK, c.login(t, string(user.Login), "brand-new-pass-1", "").StatusCode)

	// The success cleared the counter: five new failures lock the check.
	for i := 0; i < auth.LoginMaxFailures; i++ {
		resp := c.post(t, path, current.AccessToken, "", map[string]string{"old_password": "wrong-pass-1", "new_password": "another-pass-1"})
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, "failure %d", i+1)
	}
	resp = c.post(t, path, current.AccessToken, "", map[string]string{"old_password": "brand-new-pass-1", "new_password": "another-pass-1"})
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode, "5 wrong current passwords lock the check: %s", resp.Body)
}

// RequireAuth reads the user and the token's session in ONE statement.
func TestAuth_RequireAuthIsOneQuery(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	token := c.app.Token(t, user)
	m := testutil.CountQueries(t, c.app.TestDB, func(context.Context) error {
		require.Equal(t, http.StatusOK, c.me(t, token).StatusCode)
		return nil
	})
	assert.Equal(t, 1, m.Count(), m.String())
}

// lockedBuffer is a log sink shared with the server goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// No password, token or password hash ever reaches a log line, through every flow with the
// production middleware (the request log) on. Not parallel: it owns the process's log output.
func TestAuth_NoSecretInLogs(t *testing.T) {
	sink := &lockedBuffer{}
	prev := log.Writer()
	log.SetOutput(sink)
	t.Cleanup(func() { log.SetOutput(prev) })

	app := testutil.NewApp(t)
	c := authCase{app: app, srv: testutil.NewHTTPServer(t, app, testutil.WithProductionMiddleware())}
	password, newPassword := "log-probe-pass-1", "log-probe-pass-2"
	reg := authBody(t, c.register(t, "+15550007777", password, ""))
	login := authBody(t, c.login(t, "+15550007777", password, ""))
	require.Equal(t, http.StatusUnauthorized, c.login(t, "+15550007777", "log-probe-wrong-9", "").StatusCode)
	rotated := pairBody(t, c.refresh(t, login.Tokens.RefreshToken))
	require.Equal(t, http.StatusOK, c.post(t, "/api/v1/auth/change-password", rotated.AccessToken, "",
		map[string]string{"old_password": password, "new_password": newPassword}).StatusCode)
	require.Equal(t, http.StatusConflict, c.refresh(t, login.Tokens.RefreshToken).StatusCode, "the previous token inside the grace")
	rotated2 := pairBody(t, c.refresh(t, rotated.RefreshToken))
	require.Equal(t, http.StatusUnauthorized, c.refresh(t, login.Tokens.RefreshToken).StatusCode, "a reuse (two generations back), logged or not")
	user, err := app.Container.Auth.UserRepository.FindByID(context.Background(), reg.User.ID)
	require.NoError(t, err)

	out := sink.String()
	require.NotEmpty(t, out, "the request log ran")
	for name, secret := range map[string]string{
		"password": password, "new password": newPassword, "wrong password": "log-probe-wrong-9",
		"access token": reg.Tokens.AccessToken, "refresh token": login.Tokens.RefreshToken,
		"rotated refresh": rotated.RefreshToken, "second rotated refresh": rotated2.RefreshToken,
		"rotated access": rotated2.AccessToken, "password hash": user.PasswordHash,
	} {
		assert.False(t, strings.Contains(out, secret), "the %s reached a log line", name)
	}
}
