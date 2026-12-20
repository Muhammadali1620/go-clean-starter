package ws_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"new_project/internal/modules/auth"
	"new_project/internal/modules/ws"
	"new_project/tests/internal/testutil"
)

// The ws module over Redis (the redis module; remove this file with it): the ticket's expiry in Redis,
// and the hub across processes (two app instances share one database and one miniredis, each with its
// server and its hub).

// A ticket expires after TicketTTL in Redis (miniredis's clock).
func TestWSTicket_ExpiredInRedis(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	_, token := wc.userWithToken(t)
	ticket := wc.ticket(t, token)
	wc.app.Redis().FastForward(ws.TicketTTL + time.Second)
	status, _ := wc.refusedStatus(t, "ticket="+ticket, []string{ws.AppProtocol}, nil)
	require.Equal(t, http.StatusUnauthorized, status)
}

func twoInstances(t *testing.T) (a, b *wsCase) {
	t.Helper()
	appA := testutil.NewApp(t, enableWS())
	a = startWS(t, appA, nil)
	b = startWS(t, appA.NewInstance(t), nil)
	waitFor(t, "both subscriptions", func() bool { return appA.Redis().PubSubNumSub(a.hub.Channel())[a.hub.Channel()] == 2 })
	return a, b
}

// A send, a broadcast and a revocation on one instance reach the connections of the other.
func TestWSHubRedis_SendAcrossInstances(t *testing.T) {
	t.Parallel()
	a, b := twoInstances(t)
	user := testutil.CreateUser(t, a.app.DB, auth.RoleUser)
	token := a.app.Token(t, user)
	onB := b.dialToken(t, token)
	waitFor(t, "the connection on B", func() bool { return b.hub.Connections() == 1 })

	a.sendTo(t, user.ID, "from A")
	require.Equal(t, "from A", payloadText(t, onB.next(t)))
	require.NoError(t, a.hub.Broadcast(context.Background(), note("everyone")))
	require.Equal(t, "everyone", payloadText(t, onB.next(t)))

	resp := a.srv.Do(t, http.MethodPost, "/api/v1/auth/logout", token, nil) // the logout is served by A
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	onB.expectClose(t, ws.CloseAuthEnded)
}

// A Redis outage: local sends keep working and no connection is closed; when Redis comes back the
// subscriptions recover and cross-instance sends flow again.
func TestWSHubRedis_OutageKeepsLocalAndRecovers(t *testing.T) {
	t.Parallel()
	a, b := twoInstances(t)
	user := testutil.CreateUser(t, a.app.DB, auth.RoleUser)
	onA := a.dialToken(t, a.app.Token(t, user))
	onB := b.dialToken(t, a.app.Token(t, user))
	waitFor(t, "both connections", func() bool { return a.hub.Connections() == 1 && b.hub.Connections() == 1 })

	mr := a.app.Redis()
	mr.Close()
	a.sendTo(t, user.ID, "local during the outage")
	require.Equal(t, "local during the outage", payloadText(t, onA.next(t)))
	require.True(t, onB.open())

	require.NoError(t, mr.Restart())
	waitFor(t, "both subscriptions back", func() bool { return mr.PubSubNumSub(a.hub.Channel())[a.hub.Channel()] == 2 })
	// From B, whose circuit never opened (A's opens and closes in TestWSHub_PublishCircuitBreaker): the
	// message crosses the recovered subscription to A.
	b.sendTo(t, user.ID, "after")
	require.Equal(t, "after", payloadText(t, onB.next(t)))
	require.Equal(t, "after", payloadText(t, onA.next(t)), "the outage's message was lost (best-effort); this one arrives")
}
