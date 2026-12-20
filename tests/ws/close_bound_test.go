package ws_test

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/modules/auth"
	"new_project/internal/modules/ws"
	"new_project/tests/internal/testutil"
)

// stallMidFrame makes the server's close handshake read the rest of a partial frame: the client sends the
// header of a text frame of 60,000 bytes and 100 of them; once the server's close frame arrives (its Close
// started) it sends 4 KiB more. They complete the reader's pending read (the library reads a payload with
// io.ReadFull into io.ReadAll's first 512-byte chunk), so the read lock passes to the waiting handshake,
// which then reads the rest of the frame byte by byte with no deadline of its own, while the client stays
// silent with the TCP connection open.
func stallMidFrame(t *testing.T, conn net.Conn, trigger func()) uint16 {
	t.Helper()
	header := []byte{0x81, 0x80 | 126, 0xEA, 0x60, 0, 0, 0, 0} // FIN text, masked, 60,000 bytes, zero mask
	_, err := conn.Write(append(header, make([]byte, 100)...))
	require.NoError(t, err)
	trigger()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(wait)))
	frame := make([]byte, 4)
	_, err = io.ReadFull(conn, frame)
	require.NoError(t, err, "no close frame")
	require.Equal(t, byte(0x88), frame[0], "a close frame")
	// The server's writer now waits for the read lock its reader holds; completing the reader's pending read
	// hands the lock over.
	time.Sleep(200 * time.Millisecond) // ordering of the reproduction, not a wait for a result
	_, err = conn.Write(make([]byte, 4096))
	require.NoError(t, err)
	return uint16(frame[2])<<8 | uint16(frame[3])
}

// A client that stalls a close handshake mid-frame cannot keep its connection: the raw connection's
// deadline (CloseHandshakeBound) ends the handshake, the connection leaves the hub and its goroutines end.
func TestWSClose_StalledHandshakeIsBounded(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	pair, sessionID := wc.app.Session(t, user)
	waitFor(t, "the subscription goroutine only", func() bool { return wc.hub.LiveGoroutines() == 1 })
	conn := rawUpgrade(t, wc, pair.AccessToken)
	waitFor(t, "the connection", func() bool { return wc.hub.Connections() == 1 })

	code := stallMidFrame(t, conn, func() {
		wc.hub.SessionsRevoked(context.Background(), auth.SessionRevocation{UserID: user.ID, SessionID: sessionID})
	})
	assert.Equal(t, uint16(ws.CloseAuthEnded), code)
	waitFor(t, "the stalled connection to end", func() bool { return wc.hub.Connections() == 0 })
	waitFor(t, "its goroutines to end", func() bool { return wc.hub.LiveGoroutines() == 1 })
}

// Shutdown drops a connection whose close handshake is stalled mid-frame within its own bounds.
func TestWSShutdown_DropsAStalledHandshake(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	conn := rawUpgrade(t, wc, wc.app.Token(t, user))
	waitFor(t, "the connection", func() bool { return wc.hub.Connections() == 1 })

	stopped := make(chan error, 1)
	code := stallMidFrame(t, conn, func() { go func() { stopped <- wc.stop() }() })
	assert.Equal(t, uint16(ws.CloseGoingAway), code)
	select {
	case err := <-stopped:
		require.NoError(t, err, "Shutdown ends within its bounds")
	case <-time.After(wait):
		t.Fatal("Shutdown did not return")
	}
	assert.Zero(t, wc.hub.LiveGoroutines())
	assert.Zero(t, wc.hub.Connections())
}

// A connection already closing does not count toward the per-user cap: with four open connections and a
// fifth whose close handshake still runs, a new connection replaces nobody.
func TestWSCap_ClosingConnectionsDoNotCount(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	healthy := make([]*client, 0, 5)
	for i := 0; i < 4; i++ {
		healthy = append(healthy, wc.dialToken(t, wc.app.Token(t, user)))
	}
	pair, sessionID := wc.app.Session(t, user)
	conn := rawUpgrade(t, wc, pair.AccessToken) // never answers a close: its handshake runs for seconds
	waitFor(t, "five connections", func() bool { return wc.hub.Connections() == 5 })
	wc.hub.SessionsRevoked(context.Background(), auth.SessionRevocation{UserID: user.ID, SessionID: sessionID})
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(wait)))
	frame := make([]byte, 2)
	_, err := io.ReadFull(conn, frame)
	require.NoError(t, err)
	require.Equal(t, byte(0x88), frame[0], "its close started")

	healthy = append(healthy, wc.dialToken(t, wc.app.Token(t, user)))
	wc.stillServes(t, healthy[0], user.ID, "nobody replaced")
	for _, cl := range healthy[1:] {
		assert.Equal(t, "nobody replaced", payloadText(t, cl.next(t)))
	}
	assert.Zero(t, wc.hub.CloseCount(ws.CloseReplaced))
}
