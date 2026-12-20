package auth_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/dto"
	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

// authCase is one app with its HTTP server.
type authCase struct {
	app *testutil.App
	srv *testutil.HTTPServer
}

func newAuthCase(t *testing.T, opts ...testutil.AppOption) authCase {
	t.Helper()
	app := testutil.NewApp(t, opts...)
	return authCase{app: app, srv: testutil.NewHTTPServer(t, app)}
}

// post sends a JSON body from the client IP ip (X-Real-IP; the test server's loopback peer is a trusted
// proxy).
func (c authCase) post(t *testing.T, path, token, ip string, body any) *testutil.Response {
	t.Helper()
	headers := map[string]string{}
	if ip != "" {
		headers["X-Real-IP"] = ip
	}
	return c.srv.DoWithHeaders(t, http.MethodPost, path, token, headers, body)
}

func (c authCase) register(t *testing.T, login, password, ip string) *testutil.Response {
	t.Helper()
	return c.post(t, "/api/v1/auth/register", "", ip, map[string]string{"login": login, "password": password})
}

func (c authCase) login(t *testing.T, login, password, ip string) *testutil.Response {
	t.Helper()
	return c.post(t, "/api/v1/auth/login", "", ip, map[string]string{"login": login, "password": password})
}

func (c authCase) refresh(t *testing.T, refreshToken string) *testutil.Response {
	t.Helper()
	return c.post(t, "/api/v1/auth/refresh", "", "", map[string]string{"refresh_token": refreshToken})
}

func (c authCase) me(t *testing.T, token string) *testutil.Response {
	t.Helper()
	return c.srv.Do(t, http.MethodGet, "/api/v1/me", token, nil)
}

func authBody(t *testing.T, r *testutil.Response) auth.AuthResponse {
	t.Helper()
	var body dto.BaseResponse[auth.AuthResponse]
	r.JSON(t, &body)
	require.True(t, body.Success)
	require.NotEmpty(t, body.Data.Tokens.AccessToken)
	require.NotEmpty(t, body.Data.Tokens.RefreshToken)
	return body.Data
}

func pairBody(t *testing.T, r *testutil.Response) auth.TokenPair {
	t.Helper()
	var body dto.BaseResponse[auth.TokenPair]
	r.JSON(t, &body)
	require.True(t, body.Success)
	return body.Data
}

func errCode(t *testing.T, r *testutil.Response) string {
	t.Helper()
	var body dto.ErrorResponse
	r.JSON(t, &body)
	assert.False(t, body.Success)
	return body.Code
}

// sessionRow is a session as the database holds it.
type sessionRow struct {
	ID           int64  `bun:"id"`
	UserID       int64  `bun:"user_id"`
	Generation   int    `bun:"generation"`
	Revoked      bool   `bun:"revoked"`
	RevokeReason string `bun:"revoke_reason"`
}

func sessionsOf(t *testing.T, app *testutil.App, userID int64) []sessionRow {
	t.Helper()
	var rows []sessionRow
	require.NoError(t, app.DB.NewRaw(`SELECT id, user_id, generation, revoked_at IS NOT NULL AS revoked,
		COALESCE(revoke_reason, '') AS revoke_reason FROM user_sessions WHERE user_id = ? ORDER BY id`, userID).
		Scan(context.Background(), &rows))
	return rows
}

// ageSessionRotation moves a session's last rotation back by seconds (the grace window is measured
// from updated_at; the test sets the past instead of sleeping).
func ageSessionRotation(t *testing.T, app *testutil.App, sessionID int64, seconds int) {
	t.Helper()
	_, err := app.DB.ExecContext(context.Background(),
		"UPDATE user_sessions SET updated_at = updated_at - make_interval(secs => ?) WHERE id = ?", seconds, sessionID)
	require.NoError(t, err)
}
