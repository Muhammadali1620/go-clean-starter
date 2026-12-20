package ws_test

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/models"
	"new_project/internal/modules/auth"
	"new_project/internal/modules/ws"
	"new_project/internal/repositories"
	"new_project/tests/internal/testutil"
)

const unauthorized = string(models.ErrCodeUnauthorized)

// Off by default: without WS_ENABLED neither route is mounted.
func TestWSRoutes_OffByDefault(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	srv := testutil.NewHTTPServer(t, app)
	user := testutil.CreateUser(t, app.DB, auth.RoleUser)
	token := app.Token(t, user)
	assert.Equal(t, http.StatusNotFound, srv.Do(t, http.MethodGet, "/api/v1/ws", token, nil).StatusCode)
	assert.Equal(t, http.StatusNotFound, srv.Do(t, http.MethodPost, "/api/v1/ws/ticket", token, nil).StatusCode)
}

// The access token in the subprotocol list: the server selects ONLY app.v1 and the token appears in no
// response header; the connection serves (an unknown type is answered, not closed).
func TestWSUpgrade_ProtocolTokenNotEchoed(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	_, token := wc.userWithToken(t)
	c, resp, err := wc.dialRaw(t, "", tokenProtocols(token), nil)
	require.NoError(t, err, refusal(resp))
	cl := startClient(t, c)
	assert.Equal(t, ws.AppProtocol, resp.Header.Get("Sec-WebSocket-Protocol"))
	assert.Equal(t, ws.AppProtocol, c.Subprotocol())
	for name, values := range resp.Header {
		for _, v := range values {
			assert.NotContains(t, v, token, "header %s", name)
		}
	}
	cl.send(t, `{"type":"hello","id":"1"}`)
	assert.Equal(t, ws.ErrCodeUnknownType, errorOf(t, cl.next(t)).Code)
}

// An expired token and a revoked session are refused before the upgrade with the 401 of every other
// route; they are never upgraded and then closed.
func TestWSUpgrade_ExpiredOrRevokedIs401(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	expired, _ := wc.app.ShortLivedToken(t, user, -time.Minute)
	status, code := wc.refusedStatus(t, "", tokenProtocols(expired), nil)
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Equal(t, unauthorized, code)

	pair, sessionID := wc.app.Session(t, user)
	_, err := wc.app.DB.ExecContext(context.Background(),
		"UPDATE user_sessions SET revoked_at = now(), revoke_reason = ? WHERE id = ?", auth.RevokeLogout, sessionID)
	require.NoError(t, err)
	status, code = wc.refusedStatus(t, "", tokenProtocols(pair.AccessToken), nil)
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Equal(t, unauthorized, code)

	inactive := testutil.CreateUser(t, wc.app.DB, auth.RoleUser, testutil.WithInactive())
	status, _ = wc.refusedStatus(t, "", tokenProtocols(wc.app.Token(t, inactive)), nil)
	assert.Equal(t, http.StatusUnauthorized, status, "an inactive user")
}

// A database failure during the check is a 503 before the upgrade, NEVER a 401 or a 4001: an outage
// must not tell clients their credentials are bad. Both credential paths.
func TestWSUpgrade_DatabaseErrorIs503(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	_, token := wc.userWithToken(t)
	ticket := wc.ticket(t, token)
	_, err := wc.app.DB.ExecContext(context.Background(), "ALTER TABLE user_sessions RENAME TO user_sessions_moved")
	require.NoError(t, err)

	status, code := wc.refusedStatus(t, "", tokenProtocols(token), nil)
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, string(models.ErrCodeServiceUnavailable), code)
	status, code = wc.refusedStatus(t, "ticket="+ticket, []string{ws.AppProtocol}, nil)
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, string(models.ErrCodeServiceUnavailable), code)
	assert.Zero(t, wc.hub.CloseCount(ws.CloseAuthEnded))
}

// An access token is never read from the URL: with it in the query the request has no credentials.
func TestWSUpgrade_QueryTokenRefused(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	_, token := wc.userWithToken(t)
	for _, name := range []string{"access_token", "token", "bearer", "authorization"} {
		status, code := wc.refusedStatus(t, name+"="+url.QueryEscape(token), []string{ws.AppProtocol}, nil)
		assert.Equal(t, http.StatusUnauthorized, status, name)
		assert.Equal(t, unauthorized, code, name)
	}
	header := http.Header{"Authorization": {"Bearer " + token}}
	status, _ := wc.refusedStatus(t, "", []string{ws.AppProtocol}, header)
	assert.Equal(t, http.StatusUnauthorized, status, "the upgrade reads only its own two credentials")
}

// No credentials is 401; an ambiguous offer is 400.
func TestWSUpgrade_CredentialShapes(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	_, token := wc.userWithToken(t)
	ticket := wc.ticket(t, token)
	bad := string(models.ErrCodeInvalidInput)
	for _, tc := range []struct {
		name      string
		query     string
		protocols []string
		status    int
		code      string
	}{
		{"nothing", "", nil, http.StatusUnauthorized, unauthorized},
		{"app protocol only", "", []string{ws.AppProtocol}, http.StatusUnauthorized, unauthorized},
		{"empty ticket", "ticket=", []string{ws.AppProtocol}, http.StatusUnauthorized, unauthorized},
		{"malformed ticket", "ticket=short", []string{ws.AppProtocol}, http.StatusUnauthorized, unauthorized},
		{"bearer without app.v1", "", []string{ws.BearerProtocolPrefix + token}, http.StatusBadRequest, bad},
		{"two bearer entries", "", []string{ws.AppProtocol, ws.BearerProtocolPrefix + token, ws.BearerProtocolPrefix + token}, http.StatusBadRequest, bad},
		{"token and ticket", "ticket=" + ticket, tokenProtocols(token), http.StatusBadRequest, bad},
		{"two tickets", "ticket=" + ticket + "&ticket=" + ticket, []string{ws.AppProtocol}, http.StatusBadRequest, bad},
	} {
		status, code := wc.refusedStatus(t, tc.query, tc.protocols, nil)
		assert.Equal(t, tc.status, status, tc.name)
		assert.Equal(t, tc.code, code, tc.name)
	}
	// None of the refusals above consumed the ticket.
	wc.dialTicket(t, ticket)
}

// A ticket works once; a second use is the 401 of every refused credential.
func TestWSTicket_SingleUse(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user, token := wc.userWithToken(t)
	ticket := wc.ticket(t, token)
	assert.Len(t, ticket, 43)
	cl := wc.dialTicket(t, ticket)
	wc.sendTo(t, user.ID, "via ticket")
	assert.Equal(t, "via ticket", payloadText(t, cl.next(t)))

	status, code := wc.refusedStatus(t, "ticket="+ticket, []string{ws.AppProtocol}, nil)
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Equal(t, unauthorized, code)
}

// A session revoked after the ticket was issued is refused at the upgrade (the ticket's expiry in
// Redis is in hub_redis_test.go; in the memory store below).
func TestWSTicket_RevokedAfterIssue(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	pair, sessionID := wc.app.Session(t, user)
	ticket := wc.ticket(t, pair.AccessToken)
	_, err := wc.app.DB.ExecContext(context.Background(),
		"UPDATE user_sessions SET revoked_at = now(), revoke_reason = ? WHERE id = ?", auth.RevokeLogout, sessionID)
	require.NoError(t, err)
	status, code := wc.refusedStatus(t, "ticket="+ticket, []string{ws.AppProtocol}, nil)
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Equal(t, unauthorized, code)
}

// The ticket store over the bounded memory store (no redis module or REDIS_HOST empty): single use,
// expired after TicketTTL by the store's clock.
func TestWSTicket_MemoryStore(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	store := ws.NewTicketStore(repositories.NewMemoryCacheRepositoryWith(100, clk))
	ctx := context.Background()
	claims := ws.TicketClaims{UserID: 7, SessionID: 9, ExpiresAt: now.Add(time.Hour)}

	ticket, err := store.Issue(ctx, claims)
	require.NoError(t, err)
	got, err := store.Consume(ctx, ticket)
	require.NoError(t, err)
	assert.Equal(t, claims, got)
	_, err = store.Consume(ctx, ticket)
	assert.True(t, models.IsErrorType(err, models.ErrorTypeUnauthorized), "used twice: %v", err)

	ticket, err = store.Issue(ctx, claims)
	require.NoError(t, err)
	mu.Lock()
	now = now.Add(ws.TicketTTL)
	mu.Unlock()
	_, err = store.Consume(ctx, ticket)
	assert.True(t, models.IsErrorType(err, models.ErrorTypeUnauthorized), "expired: %v", err)
}

// The ticket route's role matrix: anonymous 401; every role 200 with a no-store answer.
func TestWSTicket_RoleMatrix(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	resp := wc.srv.Do(t, http.MethodPost, "/api/v1/ws/ticket", "", nil)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	for _, role := range auth.Roles {
		user := testutil.CreateUser(t, wc.app.DB, role)
		resp := wc.srv.Do(t, http.MethodPost, "/api/v1/ws/ticket", wc.app.Token(t, user), nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, "%s: %s", role, resp.Body)
		assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"), string(role))
	}
}

// Origin: the same origin, a listed pattern and a client without Origin are allowed; a foreign
// origin is refused with the library's 403.
func TestWSOrigin_ForeignRefused(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t, enableWS(func(w *config.WSConfig) { w.OriginPatterns = []string{"*.example.com"} }))
	_, token := wc.userWithToken(t)
	host := strings.TrimPrefix(wc.srv.URL, "http://")
	for _, origin := range []string{"", "http://" + host, "https://app.example.com"} {
		header := http.Header{}
		if origin != "" {
			header.Set("Origin", origin)
		}
		c, resp, err := wc.dialRaw(t, "", tokenProtocols(token), header)
		require.NoError(t, err, "origin %q: %s", origin, refusal(resp))
		closeQuietly(c)
	}
	for _, origin := range []string{"https://evil.test", "https://evilexample.com", "null"} {
		status, _ := wc.refusedStatus(t, "", tokenProtocols(token), http.Header{"Origin": {origin}})
		assert.Equal(t, http.StatusForbidden, status, origin)
	}
}

// syncBuffer is a log sink safe for concurrent writers.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// The log never carries a ticket or a token: the request line has the path only, and the module logs
// no credential. Not parallel: it owns the log output.
func TestWSUpgrade_LogCarriesNoCredential(t *testing.T) {
	sink := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(sink)
	t.Cleanup(func() { log.SetOutput(prev) })
	app := testutil.NewApp(t, enableWS())
	wc := startWS(t, app, testutil.NewHTTPServer(t, app, testutil.WithProductionMiddleware()))
	_, token := wc.userWithToken(t)
	ticket := wc.ticket(t, token)
	byTicket := wc.dialTicket(t, ticket)
	byToken := wc.dialToken(t, token)
	refused := ws.BearerProtocolPrefix + "x" + token[1:]
	wc.refusedStatus(t, "", []string{ws.AppProtocol, refused}, nil)
	closeQuietly(byTicket.conn)
	closeQuietly(byToken.conn)
	waitFor(t, "both connections to end", func() bool { return wc.hub.Connections() == 0 })
	waitFor(t, "the request lines", func() bool { return strings.Count(sink.String(), "request GET /api/v1/ws ") >= 3 })

	out := sink.String()
	assert.False(t, testutil.LogHasToken(out, ticket), "the ticket is in the log")
	assert.False(t, testutil.LogHasToken(out, token), "the token is in the log")
	assert.NotContains(t, out, "ticket=")
	assert.Contains(t, out, "request GET /api/v1/ws 101")
}
