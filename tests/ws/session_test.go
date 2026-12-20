package ws_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/dto"
	"new_project/internal/modules/auth"
	"new_project/internal/modules/ws"
	"new_project/tests/internal/testutil"
)

// stillServes proves cl is open and served: a push to its user reaches it.
func (wc *wsCase) stillServes(t *testing.T, cl *client, userID int64, text string) {
	t.Helper()
	wc.sendTo(t, userID, text)
	assert.Equal(t, text, payloadText(t, cl.next(t)))
}

// A logout closes the connections of that session with 4001 (through the revocation hook: the
// re-check is an hour away) and only those: another session of the same user stays open.
func TestWSRevocation_LogoutClosesOnlyThatSession(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	tokenA, tokenB := wc.app.Token(t, user), wc.app.Token(t, user)
	a1, a2 := wc.dialToken(t, tokenA), wc.dialTicket(t, wc.ticket(t, tokenA))
	b := wc.dialToken(t, tokenB)
	waitFor(t, "three connections", func() bool { return wc.hub.Connections() == 3 })

	resp := wc.srv.Do(t, http.MethodPost, "/api/v1/auth/logout", tokenA, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	a1.expectClose(t, ws.CloseAuthEnded)
	a2.expectClose(t, ws.CloseAuthEnded)
	wc.stillServes(t, b, user.ID, "b stays")
}

// Logout of every session closes every connection of the user; another user's stays.
func TestWSRevocation_LogoutAllClosesEverySession(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	tokenA := wc.app.Token(t, user)
	a, b := wc.dialToken(t, tokenA), wc.dialToken(t, wc.app.Token(t, user))
	other, otherToken := wc.userWithToken(t)
	o := wc.dialToken(t, otherToken)

	resp := wc.srv.Do(t, http.MethodPost, "/api/v1/auth/logout-all", tokenA, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	a.expectClose(t, ws.CloseAuthEnded)
	b.expectClose(t, ws.CloseAuthEnded)
	wc.stillServes(t, o, other.ID, "other user stays")
}

// A password change ends every other session's connections; the current session's stays.
func TestWSRevocation_ChangePasswordKeepsCurrent(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	current := wc.app.Token(t, user)
	keep, gone := wc.dialToken(t, current), wc.dialToken(t, wc.app.Token(t, user))

	resp := wc.srv.Do(t, http.MethodPost, "/api/v1/auth/change-password", current,
		map[string]string{"old_password": testutil.DefaultUserPassword, "new_password": "brand-new-pass-1"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	gone.expectClose(t, ws.CloseAuthEnded)
	wc.stillServes(t, keep, user.ID, "current stays")
}

// A refresh-token reuse revokes the session: its connections close with 4001.
func TestWSRevocation_RefreshReuseClosesSession(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	pair, _ := wc.app.Session(t, user)
	cl := wc.dialToken(t, pair.AccessToken)

	refresh := func(token string) *testutil.Response {
		return wc.srv.Do(t, http.MethodPost, "/api/v1/auth/refresh", "", map[string]string{"refresh_token": token})
	}
	r2 := refresh(pair.RefreshToken)
	require.Equal(t, http.StatusOK, r2.StatusCode, string(r2.Body))
	var second dto.BaseResponse[auth.TokenPair]
	r2.JSON(t, &second)
	r3 := refresh(second.Data.RefreshToken)
	require.Equal(t, http.StatusOK, r3.StatusCode, string(r3.Body))
	wc.stillServes(t, cl, user.ID, "rotations keep the session")

	reuse := refresh(pair.RefreshToken) // two generations old: a reuse
	require.Equal(t, http.StatusUnauthorized, reuse.StatusCode, string(reuse.Body))
	cl.expectClose(t, ws.CloseAuthEnded)
}

// A project's deactivation flow calls UserDeactivated after its commit: every connection closes.
func TestWSRevocation_UserDeactivated(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user, token := wc.userWithToken(t)
	cl := wc.dialToken(t, token)
	_, err := wc.app.DB.ExecContext(context.Background(), "UPDATE users SET is_active = false WHERE id = ?", user.ID)
	require.NoError(t, err)
	wc.app.Container.Auth.RevocationHooks.UserDeactivated(context.Background(), user.ID)
	cl.expectClose(t, ws.CloseAuthEnded)
}

// The periodic re-check closes the connections of an inactive user, a revoked and an expired session
// (here made in SQL, with no hook call), in one query for 50 connections; the live ones stay.
func TestWSRecheck_ClosesDeadSessionsInOneQuery(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	ctx := context.Background()
	var live []*client
	var liveUsers []int64
	for u := 0; u < 10; u++ {
		user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
		for s := 0; s < 5; s++ {
			live = append(live, wc.dialToken(t, wc.app.Token(t, user)))
			liveUsers = append(liveUsers, user.ID)
		}
	}
	waitFor(t, "50 connections", func() bool { return wc.hub.Connections() == 50 })

	m := testutil.AssertMaxQueries(t, wc.app.TestDB, 1, wc.hub.Recheck)
	assert.Equal(t, 1, m.Count(), "one query for 50 connections")
	assert.Zero(t, wc.hub.CloseCount(ws.CloseAuthEnded), "every session is live")

	inactive := live[0:5]
	_, err := wc.app.DB.ExecContext(ctx, "UPDATE users SET is_active = false WHERE id = ?", liveUsers[0])
	require.NoError(t, err)
	revokedUser, revokedToken := wc.userWithToken(t)
	revoked := wc.dialToken(t, revokedToken)
	expiredUser, expiredToken := wc.userWithToken(t)
	expired := wc.dialToken(t, expiredToken)
	_, err = wc.app.DB.ExecContext(ctx,
		"UPDATE user_sessions SET revoked_at = now(), revoke_reason = ? WHERE user_id = ?", auth.RevokeLogout, revokedUser.ID)
	require.NoError(t, err)
	_, err = wc.app.DB.ExecContext(ctx, "UPDATE user_sessions SET expires_at = now() - interval '1 second' WHERE user_id = ?", expiredUser.ID)
	require.NoError(t, err)
	waitFor(t, "52 connections", func() bool { return wc.hub.Connections() == 52 })

	require.NoError(t, wc.hub.Recheck(ctx))
	dead := append(append([]*client{}, inactive...), revoked, expired) // a copy: inactive shares live's array
	for _, cl := range dead {
		cl.expectClose(t, ws.CloseAuthEnded)
	}
	wc.stillServes(t, live[5], liveUsers[5], "a live session stays")
}

// A database failure during the re-check closes nothing (it is unknown, not revoked).
func TestWSRecheck_DatabaseErrorClosesNothing(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user, token := wc.userWithToken(t)
	cl := wc.dialToken(t, token)
	waitFor(t, "the connection", func() bool { return wc.hub.Connections() == 1 })
	_, err := wc.app.DB.ExecContext(context.Background(), "ALTER TABLE user_sessions RENAME TO user_sessions_moved")
	require.NoError(t, err)
	assert.Error(t, wc.hub.Recheck(context.Background()))
	assert.Zero(t, wc.hub.CloseCount(ws.CloseAuthEnded))
	wc.stillServes(t, cl, user.ID, "still open")
}

// A connection closes with 4001 when its access token expires (the client reconnects with a fresh
// token or ticket).
func TestWSSession_TokenExpiryCloses4001(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	token, _ := wc.app.ShortLivedToken(t, user, 3*time.Second)
	cl := wc.dialToken(t, token)
	wc.stillServes(t, cl, user.ID, "before expiry")
	cl.expectClose(t, ws.CloseAuthEnded)
}

// Upgrades of a session racing its logout: when everything settled, no connection of the session is
// open. Each one was refused (401) or closed with 4001, also when its check passed just before the
// logout and its registration came after (the hub's revocation record).
func TestWSRevocation_ConcurrentRevokeAndConnect(t *testing.T) {
	t.Parallel()
	const n = 10
	// The cap above the dials: a replaced connection (4003) is closed for another reason than the logout.
	wc := newWSCase(t, enableWS(func(w *config.WSConfig) { w.MaxConnectionsPerUser = n }))
	user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	token := wc.app.Token(t, user)
	clients := make([]*client, n)
	errs := testutil.RunConcurrently(n, func(i int) error {
		if i == 0 {
			resp, err := wc.srv.TryDo(http.MethodPost, "/api/v1/auth/logout", token, nil, nil)
			if err == nil && resp.StatusCode != http.StatusOK {
				return assert.AnError
			}
			return err
		}
		c, resp, err := wc.dialRaw(t, "", tokenProtocols(token), nil)
		if err != nil {
			if resp != nil && resp.StatusCode == http.StatusUnauthorized {
				return nil
			}
			return err
		}
		clients[i] = &client{conn: c}
		return nil
	})
	for _, err := range errs {
		require.NoError(t, err)
	}
	for _, cl := range clients {
		if cl == nil {
			continue
		}
		started := startClient(t, cl.conn)
		started.expectClose(t, ws.CloseAuthEnded)
	}
}
