package auth_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/models"
	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

// Registration: a valid login and password create a USER with a working session; the login is
// stored normalised and the password only as a bcrypt hash; the answer never carries the hash.
func TestRegister_CreatesUserAndSession(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	resp := c.register(t, "+1 (555) 000-1234", "fresh-pass-1", "")
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(resp.Body))
	assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
	assert.NotContains(t, string(resp.Body), "password")
	body := authBody(t, resp)
	assert.Equal(t, auth.LoginID("+15550001234"), body.User.Login, "spaces, dashes and brackets are dropped")
	assert.Equal(t, auth.RoleUser, body.User.Role)

	user, err := c.app.Container.Auth.UserRepository.FindByID(context.Background(), body.User.ID)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(user.PasswordHash, "$2"), "a bcrypt hash")
	assert.NotContains(t, user.PasswordHash, "fresh-pass-1")
	assert.True(t, user.IsActive)

	require.Equal(t, http.StatusOK, c.me(t, body.Tokens.AccessToken).StatusCode)
	rows := sessionsOf(t, c.app, body.User.ID)
	require.Len(t, rows, 1)
	assert.Equal(t, 1, rows[0].Generation)
}

// The input limits: a bad login or a password outside 8 characters .. 72 bytes (or without a letter
// and a digit) is a 400 naming the field, and creates nothing.
func TestRegister_InputLimits(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	for name, tc := range map[string]struct{ login, password, field string }{
		"login without plus":     {"15550001234", "fresh-pass-1", "login"},
		"login too short":        {"+1555000", "fresh-pass-1", "login"},
		"login too long":         {"+1555000123456789", "fresh-pass-1", "login"},
		"login with letters":     {"+1555abc1234", "fresh-pass-1", "login"},
		"login over 254 bytes":   {"+" + strings.Repeat("1", 254), "fresh-pass-1", "login"},
		"password of 7":          {"+15550001235", "short-1", "password"},
		"password of 73 bytes":   {"+15550001236", strings.Repeat("a", 72) + "1", "password"},
		"password without digit": {"+15550001237", "no-digits-here", "password"},
	} {
		resp := c.register(t, tc.login, tc.password, "")
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, "%s: %s", name, resp.Body)
		assert.Contains(t, strings.ToLower(string(resp.Body)), tc.field, name)
	}
	resp := c.register(t, "+15550001238", strings.Repeat("a", 71)+"1", "")
	assert.Equal(t, http.StatusCreated, resp.StatusCode, "72 bytes is the edge: %s", resp.Body)
	resp = c.register(t, "+15550001239", "abcdef1x", "")
	assert.Equal(t, http.StatusCreated, resp.StatusCode, "8 characters is the edge: %s", resp.Body)

	var n int
	require.NoError(t, c.app.DB.NewRaw("SELECT count(*) FROM users").Scan(context.Background(), &n))
	assert.Equal(t, 2, n, "only the two edge registrations")
}

// A registered login is one neutral 409, also when the existing account is inactive, and it costs a
// per-IP slot like every attempt; the second registration creates nothing.
func TestRegister_DuplicateLoginIsNeutral(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	active := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	inactive := testutil.CreateUser(t, c.app.DB, auth.RoleUser, testutil.WithInactive())
	var bodies []string
	for _, u := range []*auth.User{active, inactive} {
		resp := c.register(t, string(u.Login), "fresh-pass-1", "")
		require.Equal(t, http.StatusConflict, resp.StatusCode, string(resp.Body))
		assert.Equal(t, string(models.ErrCodeLoginUnavailable), errCode(t, resp))
		bodies = append(bodies, string(resp.Body))
	}
	assert.Equal(t, bodies[0], bodies[1], "an inactive account answers exactly like an active one")
	assert.Empty(t, sessionsOf(t, c.app, active.ID))
}

// Two registrations of one login at once: exactly one wins, the other is the neutral 409 (the unique
// index decides, never a 500).
func TestRegister_ConcurrentSameLogin(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	codes := make([]int, 4)
	errs := testutil.RunConcurrently(len(codes), func(i int) error {
		resp, err := c.srv.TryDo(http.MethodPost, "/api/v1/auth/register", "", nil,
			map[string]string{"login": "+15550009999", "password": "fresh-pass-1"})
		if err != nil {
			return err
		}
		codes[i] = resp.StatusCode
		return nil
	})
	for _, err := range errs {
		require.NoError(t, err)
	}
	created := 0
	for _, code := range codes {
		if code == http.StatusCreated {
			created++
		} else {
			assert.Equal(t, http.StatusConflict, code)
		}
	}
	assert.Equal(t, 1, created, "codes %v", codes)
}

// The per-IP registration budget counts every attempt (refused ones too) per client network; an
// IPv6 address counts as its /64. Closed registration is a 403 before anything else.
func TestRegister_IPBudgetAndClosed(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t, testutil.WithConfig(func(cfg *config.Config) { cfg.Auth.RegisterIPPerHour = 2 }))
	ipA := "2001:db8:aa:1::1"
	ipSameNet := "2001:db8:aa:1:ffff::2"
	assert.Equal(t, http.StatusBadRequest, c.register(t, "bad", "fresh-pass-1", ipA).StatusCode, "a refused attempt counts")
	assert.Equal(t, http.StatusCreated, c.register(t, "+15550002001", "fresh-pass-1", ipSameNet).StatusCode)
	resp := c.register(t, "+15550002002", "fresh-pass-1", ipA)
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, "the third attempt of one /64: %s", resp.Body)
	assert.Equal(t, http.StatusCreated, c.register(t, "+15550002003", "fresh-pass-1", "2001:db8:aa:2::1").StatusCode,
		"another /64 has its own budget")

	closed := newAuthCase(t, testutil.WithConfig(func(cfg *config.Config) { cfg.Auth.RegistrationDisabled = true }))
	resp = closed.register(t, "+15550002004", "fresh-pass-1", "")
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Equal(t, string(models.ErrCodeForbidden), errCode(t, resp))
}
