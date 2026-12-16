package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/core/server"
	"new_project/internal/dto"
	"new_project/internal/models"
	"new_project/internal/modules/access"
	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

func errorBody(t *testing.T, r *testutil.Response) dto.ErrorResponse {
	t.Helper()
	var body dto.ErrorResponse
	r.JSON(t, &body)
	assert.False(t, body.Success)
	return body
}

// GET /me: every token failure is the same 401; a valid access token answers the user with its
// times in UTC (RFC3339 with Z) and no-store.
func TestMe_TokensAndUTCTimes(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	srv := testutil.NewHTTPServer(t, app)
	user := testutil.CreateUser(t, app.DB, auth.RoleUser)
	inactive := testutil.CreateUser(t, app.DB, auth.RoleUser, testutil.WithInactive())

	for name, token := range map[string]string{
		"no token":      "",
		"garbage":       "not-a-token",
		"refresh token": app.RefreshToken(t, user),
		"inactive user": app.Token(t, inactive),
	} {
		resp := srv.Do(t, http.MethodGet, "/api/v1/me", token, nil)
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, name)
		body := errorBody(t, resp)
		assert.Equal(t, string(models.ErrCodeUnauthorized), body.Code, name)
		assert.Equal(t, "invalid or expired token", body.Message, "%s: one uniform answer", name)
	}

	resp := srv.Do(t, http.MethodGet, "/api/v1/me", app.Token(t, user), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	assert.Equal(t, "no-store", resp.Header.Get(echo.HeaderCacheControl))
	var raw struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	resp.JSON(t, &raw)
	var created string
	require.NoError(t, json.Unmarshal(raw.Data["created_at"], &created))
	assert.True(t, strings.HasSuffix(created, "Z"), "times are written as RFC3339 with Z: %s", created)
	_, err := time.Parse(time.RFC3339, created)
	assert.NoError(t, err)
	assert.Equal(t, `"USER"`, string(raw.Data["role"]))
}

// A deleted user's token is refused; a database failure while loading the user is a 503 (never a
// 401: an outage must not log users out).
func TestMe_DeletedUserAndDatabaseFailure(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	srv := testutil.NewHTTPServer(t, app)
	gone := testutil.CreateUser(t, app.DB, auth.RoleUser)
	token := app.Token(t, gone)
	require.NoError(t, app.Container.Auth.User.Delete(context.Background(), gone.ID, gone.ID))
	assert.Equal(t, http.StatusUnauthorized, srv.Do(t, http.MethodGet, "/api/v1/me", token, nil).StatusCode)

	user := testutil.CreateUser(t, app.DB, auth.RoleUser)
	token = app.Token(t, user)
	_, err := app.DB.ExecContext(context.Background(), "ALTER TABLE users RENAME TO users_moved")
	require.NoError(t, err)
	resp := srv.Do(t, http.MethodGet, "/api/v1/me", token, nil)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(resp.Body))
	assert.Equal(t, string(models.ErrCodeServiceUnavailable), errorBody(t, resp).Code)
}

// The role matrix of access.RequireRoles: no user 401, a role outside the list 403, a listed role
// and SUPER_ADMIN pass.
func TestRequireRoles_Matrix(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	e := server.NewRouter(app.Container, server.RouterOptions{})
	e.GET("/probe/admin-only", func(c echo.Context) error { return c.NoContent(http.StatusNoContent) },
		app.Container.Auth.Guard.RequireAuth(), access.RequireRoles(auth.RoleAdmin))
	e.GET("/probe/roles-without-auth", func(c echo.Context) error { return c.NoContent(http.StatusNoContent) },
		access.RequireRoles(auth.RoleAdmin))
	hs := httptest.NewServer(e)
	t.Cleanup(hs.Close)
	srv := &testutil.HTTPServer{Server: hs, Echo: e}

	cases := []struct {
		role auth.Role
		want int
	}{{auth.RoleUser, http.StatusForbidden}, {auth.RoleAdmin, http.StatusNoContent}, {auth.RoleSuperAdmin, http.StatusNoContent}}
	for _, tc := range cases {
		u := testutil.CreateUser(t, app.DB, tc.role)
		resp := srv.Do(t, http.MethodGet, "/probe/admin-only", app.Token(t, u), nil)
		assert.Equal(t, tc.want, resp.StatusCode, tc.role)
	}
	assert.Equal(t, http.StatusUnauthorized, srv.Do(t, http.MethodGet, "/probe/admin-only", "", nil).StatusCode)
	assert.Equal(t, http.StatusUnauthorized, srv.Do(t, http.MethodGet, "/probe/roles-without-auth", "", nil).StatusCode,
		"RequireRoles without an authenticated user is a 401, never a pass")
}

// Unknown paths and methods are JSON errors with their own codes; an oversized body is a 413.
func TestRouter_NotFoundMethodAndBodyLimit(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t, testutil.WithConfig(func(cfg *config.Config) { cfg.Server.MaxBodySize = "1K" }))
	srv := testutil.NewHTTPServer(t, app)

	resp := srv.Do(t, http.MethodGet, "/api/v1/no-such-route", "", nil)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, string(models.ErrCodeNotFound), errorBody(t, resp).Code)

	resp = srv.Do(t, http.MethodGet, "/no-such-page", "", nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "never a basic-auth challenge or an HTML page")

	resp = srv.Do(t, http.MethodDelete, "/api/v1/me", "", nil)
	require.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
	assert.Equal(t, string(models.ErrCodeMethodNotAllowed), errorBody(t, resp).Code)

	resp = srv.DoRaw(t, http.MethodPost, "/api/v1/me", "", echo.MIMEApplicationJSON, make([]byte, 4096))
	require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, "the body limit answers before routing")
	assert.Equal(t, string(models.ErrCodePayloadTooLarge), errorBody(t, resp).Code)
}
