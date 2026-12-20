package ws_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/modules/auth"
	"new_project/internal/modules/ws"
	"new_project/tests/internal/testutil"
)

// SendToUser reaches every connection of that user and no other; Broadcast reaches everyone.
func TestWSHub_SendToUserAndBroadcast(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	u1 := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	a, b := wc.dialToken(t, wc.app.Token(t, u1)), wc.dialToken(t, wc.app.Token(t, u1))
	_, token2 := wc.userWithToken(t)
	c := wc.dialToken(t, token2)
	waitFor(t, "three connections", func() bool { return wc.hub.Connections() == 3 })

	wc.sendTo(t, u1.ID, "to u1")
	assert.Equal(t, "to u1", payloadText(t, a.next(t)))
	assert.Equal(t, "to u1", payloadText(t, b.next(t)))
	require.NoError(t, wc.hub.Broadcast(context.Background(), note("all")))
	for _, cl := range []*client{a, b, c} {
		assert.Equal(t, "all", payloadText(t, cl.next(t)), "u2's first message is the broadcast")
	}
}

// A message over WS_MAX_MESSAGE_BYTES is refused to the caller, never sent.
func TestWSHub_OversizeSendRefused(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	err := wc.hub.SendToUser(context.Background(), 1, note(strings.Repeat("x", 64<<10)))
	assert.ErrorIs(t, err, ws.ErrMessageTooBig)
	assert.ErrorIs(t, wc.hub.Broadcast(context.Background(), note(strings.Repeat("x", 64<<10))), ws.ErrMessageTooBig)
}

// Shutdown: every connection gets 1001, Run returns only after every connection goroutine ended (the
// hub owns none any more at that moment) and a new upgrade is refused with 503.
func TestWSShutdown_ClosesAllWith1001AndJoins(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	clients := make([]*client, 0, 3)
	for i := 0; i < 3; i++ {
		_, token := wc.userWithToken(t)
		clients = append(clients, wc.dialToken(t, token))
	}
	waitFor(t, "three connections", func() bool { return wc.hub.Connections() == 3 })
	require.Positive(t, wc.hub.LiveGoroutines())

	require.NoError(t, wc.stop())
	assert.Zero(t, wc.hub.LiveGoroutines(), "Run returned with a goroutine of the hub still running")
	assert.Zero(t, wc.hub.Connections())
	for _, cl := range clients {
		cl.expectClose(t, ws.CloseGoingAway)
	}
	_, token := wc.userWithToken(t)
	status, _ := wc.refusedStatus(t, "", tokenProtocols(token), nil)
	assert.Equal(t, http.StatusServiceUnavailable, status)
}

// Many goroutines send to one user while its connections come and go (run under -race): no send
// fails or blocks, and the hub ends with no connection and keeps serving a new one.
func TestWSHub_ConcurrentSendsWhileConnecting(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	tokens := make([]string, 8)
	for i := range tokens {
		tokens[i] = wc.app.Token(t, user)
	}
	const n = 24
	errs := testutil.RunConcurrently(n, func(i int) error {
		if i%3 == 0 {
			for round := 0; round < 3; round++ {
				c, _, err := wc.dialRaw(t, "", tokenProtocols(tokens[i%len(tokens)]), nil)
				if err != nil {
					return err
				}
				closeQuietly(c)
			}
			return nil
		}
		for round := 0; round < 20; round++ {
			if err := wc.hub.SendToUser(context.Background(), user.ID, note(fmt.Sprint(i, round))); err != nil {
				return err
			}
			if round%5 == 0 {
				if err := wc.hub.Broadcast(context.Background(), note("b")); err != nil {
					return err
				}
			}
		}
		return nil
	})
	require.NoError(t, errors.Join(errs...))
	waitFor(t, "every connection to end", func() bool { return wc.hub.Connections() == 0 })
	cl := wc.dialToken(t, tokens[0])
	waitFor(t, "the new connection", func() bool { return wc.hub.Connections() == 1 })
	wc.stillServes(t, cl, user.ID, "after the storm")
}
