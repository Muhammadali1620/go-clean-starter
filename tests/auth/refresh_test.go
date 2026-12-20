package auth_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/models"
	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

// Refresh rotates: a new pair, generation + 1, the new tokens work; the old refresh token is then a
// replaced one (the grace window and reuse tests below).
func TestAuthRefresh_Rotates(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	first, sid := c.app.Session(t, user)

	resp := c.refresh(t, first.RefreshToken)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
	second := pairBody(t, resp)
	assert.NotEqual(t, first.RefreshToken, second.RefreshToken)
	require.Equal(t, http.StatusOK, c.me(t, second.AccessToken).StatusCode)
	rows := sessionsOf(t, c.app, user.ID)
	require.Len(t, rows, 1)
	assert.Equal(t, sid, rows[0].ID, "the same session (family)")
	assert.Equal(t, 2, rows[0].Generation)
	assert.False(t, rows[0].Revoked)

	resp = c.refresh(t, second.RefreshToken)
	require.Equal(t, http.StatusOK, resp.StatusCode, "the new token rotates again: %s", resp.Body)
	assert.Equal(t, 3, sessionsOf(t, c.app, user.ID)[0].Generation)

	for name, token := range map[string]string{"garbage": "x.y.z", "an access token": second.AccessToken} {
		resp := c.refresh(t, token)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, name)
	}
	assert.False(t, sessionsOf(t, c.app, user.ID)[0].Revoked, "a token that is not this session's refresh token revokes nothing")
}

// The previous token within the grace window: 409, nothing issued, nothing revoked; the current token
// keeps working.
func TestAuthRefresh_PreviousTokenWithinGraceIs409(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	first, sid := c.app.Session(t, user)
	second := pairBody(t, c.refresh(t, first.RefreshToken))
	ageSessionRotation(t, c.app, sid, 9)

	resp := c.refresh(t, first.RefreshToken)
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(resp.Body))
	assert.Equal(t, string(models.ErrCodeRefreshAlreadyRotated), errCode(t, resp))
	assert.NotContains(t, string(resp.Body), "access_token", "nothing is issued")
	rows := sessionsOf(t, c.app, user.ID)
	assert.False(t, rows[0].Revoked)
	assert.Equal(t, 2, rows[0].Generation, "nothing was written")
	require.Equal(t, http.StatusOK, c.me(t, second.AccessToken).StatusCode)
	assert.Equal(t, http.StatusOK, c.refresh(t, second.RefreshToken).StatusCode, "the family is alive")
}

// The previous token after the grace window is a reuse: the whole session is revoked (committed), the
// current tokens die too, and no token is issued.
func TestAuthRefresh_PreviousTokenAfterGraceRevokesFamily(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	first, sid := c.app.Session(t, user)
	second := pairBody(t, c.refresh(t, first.RefreshToken))
	ageSessionRotation(t, c.app, sid, 11)

	resp := c.refresh(t, first.RefreshToken)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(resp.Body))
	assert.NotContains(t, string(resp.Body), "access_token")
	rows := sessionsOf(t, c.app, user.ID)
	assert.True(t, rows[0].Revoked)
	assert.Equal(t, string(auth.RevokeTokenReused), rows[0].RevokeReason)
	assert.Equal(t, http.StatusUnauthorized, c.refresh(t, second.RefreshToken).StatusCode, "the current refresh token dies")
	assert.Equal(t, http.StatusUnauthorized, c.me(t, second.AccessToken).StatusCode, "and its access token")
}

// A token two generations back is a reuse even inside the grace window.
func TestAuthRefresh_TwoGenerationsBackRevokesFamily(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	first, _ := c.app.Session(t, user)
	second := pairBody(t, c.refresh(t, first.RefreshToken))
	third := pairBody(t, c.refresh(t, second.RefreshToken))

	resp := c.refresh(t, first.RefreshToken)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(resp.Body))
	rows := sessionsOf(t, c.app, user.ID)
	assert.True(t, rows[0].Revoked)
	assert.Equal(t, string(auth.RevokeTokenReused), rows[0].RevokeReason)
	assert.Equal(t, http.StatusUnauthorized, c.refresh(t, third.RefreshToken).StatusCode)
}

// A reuse revokes the family and the revocation is committed (a later read sees it); a refresh of a
// revoked session issues nothing; another session of the same user is untouched.
func TestAuthRefresh_ReuseRevokesFamily(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	first, sid := c.app.Session(t, user)
	otherPair, otherID := c.app.Session(t, user)
	require.Equal(t, http.StatusOK, c.refresh(t, first.RefreshToken).StatusCode)
	ageSessionRotation(t, c.app, sid, 60)

	require.Equal(t, http.StatusUnauthorized, c.refresh(t, first.RefreshToken).StatusCode)
	var revoked bool
	require.NoError(t, c.app.DB.NewRaw("SELECT revoked_at IS NOT NULL FROM user_sessions WHERE id = ?", sid).
		Scan(context.Background(), &revoked))
	assert.True(t, revoked, "the revocation was committed before the 401")
	assert.Equal(t, http.StatusUnauthorized, c.refresh(t, first.RefreshToken).StatusCode, "still nothing issued")

	for _, row := range sessionsOf(t, c.app, user.ID) {
		if row.ID == otherID {
			assert.False(t, row.Revoked, "another session of the user is untouched")
		}
	}
	assert.Equal(t, http.StatusOK, c.refresh(t, otherPair.RefreshToken).StatusCode)
}

// An inactive or deleted user cannot refresh; an expired session cannot refresh.
func TestAuthRefresh_InactiveUserAndExpiredSession(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	ctx := context.Background()
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	pair, _ := c.app.Session(t, user)
	_, err := c.app.DB.ExecContext(ctx, "UPDATE users SET is_active = false WHERE id = ?", user.ID)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, c.refresh(t, pair.RefreshToken).StatusCode)

	gone := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	pair, _ = c.app.Session(t, gone)
	require.NoError(t, c.app.Container.Auth.UserRepository.Delete(ctx, gone.ID, gone.ID))
	assert.Equal(t, http.StatusUnauthorized, c.refresh(t, pair.RefreshToken).StatusCode)

	expired := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	pair, sid := c.app.Session(t, expired)
	_, err = c.app.DB.ExecContext(ctx, "UPDATE user_sessions SET expires_at = now() - interval '1 second' WHERE id = ?", sid)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, c.refresh(t, pair.RefreshToken).StatusCode)
	assert.Equal(t, http.StatusUnauthorized, c.me(t, pair.AccessToken).StatusCode, "an expired session ends its access tokens")
}

// A database failure during refresh is a 503, never a 401 (an outage must not log users out).
func TestAuthRefresh_DatabaseFailureIs503(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	pair, _ := c.app.Session(t, user)
	_, err := c.app.DB.ExecContext(context.Background(), "ALTER TABLE user_sessions RENAME TO user_sessions_moved")
	require.NoError(t, err)
	resp := c.refresh(t, pair.RefreshToken)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(resp.Body))
	assert.Equal(t, string(models.ErrCodeServiceUnavailable), errCode(t, resp))
}

// Two refreshes with the same token at once: the row lock serialises them; exactly one gets the new
// pair, the other the 409 of the grace window; the family stays alive (the winner's token refreshes).
func TestAuthRefresh_ConcurrentSameTokenOneWinsOneConflict(t *testing.T) {
	t.Parallel()
	c := newAuthCase(t)
	user := testutil.CreateUser(t, c.app.DB, auth.RoleUser)
	first, _ := c.app.Session(t, user)
	resps := make([]*testutil.Response, 2)
	errs := testutil.RunConcurrently(2, func(i int) error {
		resp, err := c.srv.TryDo(http.MethodPost, "/api/v1/auth/refresh", "", nil, map[string]string{"refresh_token": first.RefreshToken})
		resps[i] = resp
		return err
	})
	for _, err := range errs {
		require.NoError(t, err)
	}
	var winner *testutil.Response
	conflicts := 0
	for _, r := range resps {
		switch r.StatusCode {
		case http.StatusOK:
			require.Nil(t, winner, "two winners")
			winner = r
		case http.StatusConflict:
			conflicts++
			assert.Equal(t, string(models.ErrCodeRefreshAlreadyRotated), errCode(t, r))
		default:
			t.Fatalf("unexpected status %d: %s", r.StatusCode, r.Body)
		}
	}
	require.NotNil(t, winner)
	assert.Equal(t, 1, conflicts)
	rows := sessionsOf(t, c.app, user.ID)
	assert.False(t, rows[0].Revoked, "the family stays alive")
	assert.Equal(t, 2, rows[0].Generation)
	assert.Equal(t, http.StatusOK, c.refresh(t, pairBody(t, winner).RefreshToken).StatusCode)
}
