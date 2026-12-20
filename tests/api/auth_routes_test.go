package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/models"
	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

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
	require.NoError(t, app.Container.Auth.UserRepository.Delete(context.Background(), gone.ID, gone.ID))
	assert.Equal(t, http.StatusUnauthorized, srv.Do(t, http.MethodGet, "/api/v1/me", token, nil).StatusCode)

	user := testutil.CreateUser(t, app.DB, auth.RoleUser)
	token = app.Token(t, user)
	_, err := app.DB.ExecContext(context.Background(), "ALTER TABLE users RENAME TO users_moved")
	require.NoError(t, err)
	resp := srv.Do(t, http.MethodGet, "/api/v1/me", token, nil)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(resp.Body))
	assert.Equal(t, string(models.ErrCodeServiceUnavailable), errorBody(t, resp).Code)
}
