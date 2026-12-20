package auth_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/models"
	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

// Login: the right password opens a new session; a wrong password and an unknown login are the same
// 401; an inactive account is 403 only after the right password.
func TestLogin_Answers(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	inactive := testutil.CreateUser(t, c.app.DB, auth.RoleUser, testutil.WithInactive())

	resp := c.login(t, string(user.Login), testutil.DefaultUserPassword, "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	body := authBody(t, resp)
	assert.Equal(t, user.ID, body.User.ID)
	require.Equal(t, http.StatusOK, c.me(t, body.Tokens.AccessToken).StatusCode)
	require.Len(t, sessionsOf(t, c.app, user.ID), 1)

	wrong := c.login(t, string(user.Login), "wrong-pass-1", "")
	unknown := c.login(t, "+15559990000", "wrong-pass-1", "")
	require.Equal(t, http.StatusUnauthorized, wrong.StatusCode)
	require.Equal(t, http.StatusUnauthorized, unknown.StatusCode)
	assert.Equal(t, string(wrong.Body), string(unknown.Body), "an unknown login answers exactly like a wrong password")
	assert.Equal(t, string(models.ErrCodeInvalidCredentials), errCode(t, wrong))

	resp = c.login(t, string(inactive.Login), "wrong-pass-1", "")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "an inactive account with a wrong password says nothing more")
	resp = c.login(t, string(inactive.Login), testutil.DefaultUserPassword, "")
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Equal(t, string(models.ErrCodeAccountBlocked), errCode(t, resp))
	assert.Empty(t, sessionsOf(t, c.app, inactive.ID), "no session for an inactive account")

	resp = c.login(t, "not-a-phone", "whatever-1", "")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

// The per-login limit: the 5th failure locks the login (the 6th attempt is 429 even with the right
// password); a success before the limit clears the failures. Another login is not affected.
func TestLogin_PerLoginLimitBoundary(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	other := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	login := string(user.Login)

	for i := 0; i < auth.LoginMaxFailures-1; i++ {
		require.Equal(t, http.StatusUnauthorized, c.login(t, login, "wrong-pass-1", "").StatusCode, "failure %d", i+1)
	}
	require.Equal(t, http.StatusOK, c.login(t, login, testutil.DefaultUserPassword, "").StatusCode, "4 failures: still open")
	for i := 0; i < auth.LoginMaxFailures-1; i++ {
		require.Equal(t, http.StatusUnauthorized, c.login(t, login, "wrong-pass-1", "").StatusCode,
			"the success cleared the counter: failure %d", i+1)
	}
	require.Equal(t, http.StatusUnauthorized, c.login(t, login, "wrong-pass-1", "").StatusCode, "the 5th failure")
	resp := c.login(t, login, testutil.DefaultUserPassword, "")
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, "locked, even with the right password: %s", resp.Body)
	assert.Equal(t, http.StatusOK, c.login(t, string(other.Login), testutil.DefaultUserPassword, "").StatusCode)

	// >>> module: redis
	// The lock ends (Redis's clock moved; the memory store's own expiry is covered in tests/repositories).
	c.app.Redis().FastForward(auth.LoginLockout)
	assert.Equal(t, http.StatusOK, c.login(t, login, testutil.DefaultUserPassword, "").StatusCode, "the lock ends")
	// <<< module: redis
}

// The per-IP backstop: failures from one network (an IPv6 /64 counts as one) close it for every
// login; another network is not affected.
func TestLogin_PerIPLimitIPv6Slash64(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t, testutil.WithConfig(func(cfg *config.Config) { cfg.Auth.LoginIPMaxFailures = 3 }))
	users := []*auth.User{
		testutil.CreateUser(t, c.app.DB, auth.RoleUser),
		testutil.CreateUser(t, c.app.DB, auth.RoleUser),
		testutil.CreateUser(t, c.app.DB, auth.RoleUser),
	}
	same64 := []string{"2001:db8:5:6::1", "2001:db8:5:6:aaaa::2", "2001:db8:5:6:ffff:ffff:ffff:fffe"}
	for i, u := range users {
		require.Equal(t, http.StatusUnauthorized, c.login(t, string(u.Login), "wrong-pass-1", same64[i]).StatusCode)
	}
	fresh := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	resp := c.login(t, string(fresh.Login), testutil.DefaultUserPassword, "2001:db8:5:6::99")
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, "the /64 is closed: %s", resp.Body)
	assert.Equal(t, http.StatusOK, c.login(t, string(fresh.Login), testutil.DefaultUserPassword, "2001:db8:5:7::1").StatusCode,
		"another /64 is open")
	assert.Equal(t, http.StatusOK, c.login(t, string(fresh.Login), testutil.DefaultUserPassword, "203.0.113.7").StatusCode,
		"an IPv4 client is its own address")
}

// Concurrent wrong passwords for one login: the reservation bounds the password checks, so at most
// LoginMaxFailures of them are 401 and the rest are 429 (never more failures than the limit).
func TestAuthLimiter_ConcurrentLoginsNeverExceedBudget(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	const n = 12
	codes := make([]int, n)
	errs := testutil.RunConcurrently(n, func(i int) error {
		resp, err := c.srv.TryDo(http.MethodPost, "/api/v1/auth/login", "", nil,
			map[string]string{"login": string(user.Login), "password": "wrong-pass-1"})
		if err != nil {
			return err
		}
		codes[i] = resp.StatusCode
		return nil
	})
	for _, err := range errs {
		require.NoError(t, err)
	}
	unauthorized := 0
	for _, code := range codes {
		switch code {
		case http.StatusUnauthorized:
			unauthorized++
		case http.StatusTooManyRequests:
		default:
			t.Errorf("unexpected status %d", code)
		}
	}
	assert.LessOrEqual(t, unauthorized, auth.LoginMaxFailures, "codes %v", codes)
	assert.Positive(t, unauthorized)
	assert.Equal(t, http.StatusTooManyRequests, c.login(t, string(user.Login), testutil.DefaultUserPassword, "").StatusCode)
}
