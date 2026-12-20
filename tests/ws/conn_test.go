package ws_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/core/server"
	"new_project/internal/models"
	"new_project/internal/modules/auth"
	"new_project/internal/modules/ws"
	"new_project/tests/internal/testutil"
)

// registerTestHandlers fills the registry the way a project does at start.
func registerTestHandlers(r *ws.Registry) {
	r.Register("echo", func(_ context.Context, s *ws.Session, env ws.Envelope) error {
		return s.Send(ws.Envelope{Type: "echo", ID: env.ID, Payload: env.Payload})
	})
	r.Register("refuse", func(context.Context, *ws.Session, ws.Envelope) error {
		return models.NewAppError(models.ErrorTypeValidation, models.ErrCodeValidationFailed, "field 'x' is wrong")
	})
	r.Register("fail", func(context.Context, *ws.Session, ws.Envelope) error {
		return errors.New("a server-side failure")
	})
	r.Register("crash", func(context.Context, *ws.Session, ws.Envelope) error {
		panic("a handler bug")
	})
}

// Handler errors, panics and unknown types are answered with error envelopes carrying the client's id;
// the connection stays open throughout.
func TestWSReader_ErrorEnvelopesNeverClose(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	registerTestHandlers(wc.app.Container.Ws.Registry)
	_, token := wc.userWithToken(t)
	cl := wc.dialToken(t, token)

	cl.send(t, `{"type":"nope","id":"a1"}`)
	env := cl.next(t)
	assert.Equal(t, "a1", env.ID)
	assert.Equal(t, ws.ErrCodeUnknownType, errorOf(t, env).Code)

	cl.send(t, `{"type":"refuse","id":"a2"}`)
	env = cl.next(t)
	assert.Equal(t, "a2", env.ID)
	assert.Equal(t, ws.ErrorCode(models.ErrCodeValidationFailed), errorOf(t, env).Code)
	assert.Equal(t, "field 'x' is wrong", errorOf(t, env).Message)

	for _, typ := range []string{"fail", "crash"} {
		cl.send(t, `{"type":"`+typ+`","id":"`+typ+`"}`)
		env = cl.next(t)
		assert.Equal(t, typ, env.ID)
		assert.Equal(t, ws.ErrCodeInternalError, errorOf(t, env).Code, typ)
	}

	cl.send(t, `{"type":"echo","id":"a3","payload":{"n":1}}`)
	env = cl.next(t)
	assert.Equal(t, ws.MessageType("echo"), env.Type)
	assert.JSONEq(t, `{"n":1}`, string(env.Payload))
	assert.True(t, cl.open())
}

// A malformed envelope closes with 1007 at once; a binary message with 1003.
func TestWSReader_MalformedAndBinary(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	_, token := wc.userWithToken(t)
	for _, text := range []string{
		`{not json`,
		`{"type":"echo","extra":1}`,
		`{"id":"1"}`,
		`{"type":"Upper"}`,
		`{"type":"echo","id":"` + strings.Repeat("i", ws.MaxEnvelopeIDBytes+1) + `"}`,
		`{"type":"echo"} {"type":"echo"}`,
		`[]`,
	} {
		cl := wc.dialToken(t, token)
		cl.send(t, text)
		cl.expectClose(t, ws.CloseInvalidPayload)
	}
	cl := wc.dialToken(t, token)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	require.NoError(t, cl.conn.Write(ctx, websocket.MessageBinary, []byte(`{"type":"echo"}`)))
	cl.expectClose(t, ws.CloseUnsupportedData)
}

// A client that never reads is closed with 1008 once its queue is full, while another user's client
// keeps receiving every message: a send never blocks on a slow connection. (A dropped slow client
// cannot read its 1008, so the hub's record of it is asserted.)
func TestWSQueue_SlowClientClosed1008OthersServed(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t, enableWS(func(w *config.WSConfig) {
		w.WriteTimeoutSeconds = 600 // the writer stays blocked: only the queue bound can end it
		w.SendQueue = 8
	}))
	slowUser, slowToken := wc.userWithToken(t)
	slowConn, resp, err := wc.dialRaw(t, "", tokenProtocols(slowToken), nil) // no reader: it never reads
	require.NoError(t, err, refusal(resp))
	t.Cleanup(func() { closeQuietly(slowConn) })
	fastUser, fastToken := wc.userWithToken(t)
	fast := wc.dialToken(t, fastToken)
	waitFor(t, "both connections", func() bool { return wc.hub.Connections() == 2 })

	big := note(strings.Repeat("x", 60<<10))
	sent := make(chan error, 1)
	go func() {
		// Until the slow connection is closed: its kernel buffers fill, then its queue. Every round also
		// reaches the fast client, which must get it while the slow one is still unread.
		for i := 0; i < 20000 && wc.hub.CloseCount(ws.CloseSlowClient) == 0; i++ {
			if err := wc.hub.SendToUser(context.Background(), slowUser.ID, big); err != nil {
				sent <- err
				return
			}
			if err := wc.hub.SendToUser(context.Background(), fastUser.ID, note(fmt.Sprint(i))); err != nil {
				sent <- err
				return
			}
			select {
			case data := <-fast.msgs:
				var env ws.Envelope
				if err := json.Unmarshal(data, &env); err != nil || string(env.Payload) != fmt.Sprintf("%q", fmt.Sprint(i)) {
					sent <- fmt.Errorf("round %d: the fast client got %s", i, data)
					return
				}
			case <-time.After(wait):
				sent <- fmt.Errorf("round %d: the fast client got nothing: a send blocked", i)
				return
			}
		}
		sent <- nil
	}()
	select {
	case err := <-sent:
		require.NoError(t, err)
	case <-time.After(2 * wait):
		t.Fatal("the sends did not finish: a send blocked on the slow client")
	}
	assert.Equal(t, int64(1), wc.hub.CloseCount(ws.CloseSlowClient))
	assert.True(t, fast.open())
	wc.sendTo(t, fastUser.ID, "after")
	assert.Equal(t, "after", payloadText(t, fast.next(t)))
}

// The per-user cap: the sixth connection of a user on this process closes the oldest with 4003; the
// five others still receive.
func TestWSCap_SixthClosesOldest(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	clients := make([]*client, 0, 6)
	for i := 0; i < 6; i++ {
		clients = append(clients, wc.dialToken(t, wc.app.Token(t, user)))
		if i < 5 {
			waitFor(t, "the connection to attach", func() bool { return wc.hub.Connections() == i+1 })
		}
	}
	clients[0].expectClose(t, ws.CloseReplaced)
	wc.sendTo(t, user.ID, "five")
	for _, cl := range clients[1:] {
		assert.Equal(t, "five", payloadText(t, cl.next(t)))
	}
	assert.Equal(t, int64(1), wc.hub.CloseCount(ws.CloseReplaced))
}

// Twelve connections of one user at once: exactly five stay, seven are closed with 4003.
func TestWSCap_ConcurrentConnectsKeepCap(t *testing.T) {
	t.Parallel()
	wc := newWSCase(t)
	user, token := wc.userWithToken(t)
	const n = 12
	conns := make([]*websocket.Conn, n)
	errs := testutil.RunConcurrently(n, func(i int) error {
		c, _, err := wc.dialRaw(t, "", tokenProtocols(token), nil)
		conns[i] = c
		return err
	})
	clients := make([]*client, 0, n)
	for i, err := range errs {
		require.NoError(t, err)
		clients = append(clients, startClient(t, conns[i]))
	}
	waitFor(t, "seven replaced", func() bool { return wc.hub.CloseCount(ws.CloseReplaced) == n-5 })
	waitFor(t, "five connections", func() bool { return wc.hub.Connections() == 5 })
	wc.sendTo(t, user.ID, "kept")
	open := 0
	for _, cl := range clients {
		select {
		case <-cl.done:
			assert.Equal(t, websocket.StatusCode(ws.CloseReplaced), websocket.CloseStatus(cl.err))
		case data := <-cl.msgs:
			assert.Contains(t, string(data), "kept")
			open++
		case <-time.After(wait):
			t.Fatal("a client neither closed nor received")
		}
	}
	assert.Equal(t, 5, open)
}

// A connection outlives the HTTP server's read and write timeouts: Go clears the hijacked connection's
// deadlines (net/http hijackLocked), the module relies on it, and this test pins it. The server here is
// the production http.Server set up by ConfigureHTTPServer with 1 s timeouts.
func TestWSDeadlines_OutlivesServerTimeouts(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t, enableWS(func(w *config.WSConfig) {
		w.PingIntervalSeconds = 1
		w.ReadTimeoutSeconds = 3
	}))
	registerTestHandlers(app.Container.Ws.Registry)
	e := server.NewRouter(app.Container, server.RouterOptions{})
	httpSrv := &http.Server{Handler: e}
	server.ConfigureHTTPServer(httpSrv, config.HTTPTimeoutsConfig{
		ReadHeaderTimeoutSeconds: 1, ReadTimeoutSeconds: 1, WriteTimeoutSeconds: 1, IdleTimeoutSeconds: 1,
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() { served <- httpSrv.Serve(ln) }()
	t.Cleanup(func() {
		assert.NoError(t, httpSrv.Close())
		assert.ErrorIs(t, <-served, http.ErrServerClosed)
	})
	runHub(t, app)
	user := testutil.CreateUser(t, app.DB, auth.RoleUser)
	url := "ws://" + ln.Addr().String() + "/api/v1/ws"
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{Subprotocols: tokenProtocols(app.Token(t, user))})
	require.NoError(t, err, refusal(resp))
	cl := startClient(t, c)

	// Four seconds, four times the write and read timeouts: idle (pings flowing) and echoing.
	start := time.Now()
	for i := 0; time.Since(start) < 4*time.Second; i++ {
		time.Sleep(500 * time.Millisecond)
		cl.send(t, fmt.Sprintf(`{"type":"echo","id":"%d"}`, i))
		assert.Equal(t, fmt.Sprint(i), cl.next(t).ID)
	}
	assert.True(t, cl.open())
}

// rawUpgrade opens a WebSocket by hand (to send frames the library would refuse to build): it returns
// the TCP connection after the 101.
func rawUpgrade(t *testing.T, wc *wsCase, token string) net.Conn {
	t.Helper()
	addr := strings.TrimPrefix(wc.srv.URL, "http://")
	conn, err := net.DialTimeout("tcp", addr, wait)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	req := "GET /api/v1/ws HTTP/1.1\r\nHost: " + addr + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Protocol: " + ws.AppProtocol + ", " + ws.BearerProtocolPrefix + token + "\r\n\r\n"
	_, err = conn.Write([]byte(req))
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(wait)))
	var head []byte
	one := make([]byte, 1)
	for !strings.HasSuffix(string(head), "\r\n\r\n") {
		_, err := conn.Read(one)
		require.NoError(t, err)
		head = append(head, one[0])
	}
	require.True(t, strings.HasPrefix(string(head), "HTTP/1.1 101"), string(head))
	return conn
}

// A frame declaring 1 GiB, then 8 MiB really streamed: the server refuses at the limit with 1009 and
// allocates a bounded amount, never the declared or the sent length. The library never trusts the
// declared length (it reads into the caller's buffer); the read limit stops the read at limit+1 bytes.
// Not parallel: it measures the process's allocations. The client streams from one reused buffer.
func TestWSReader_OversizeClosed1009BeforeAllocation(t *testing.T) {
	wc := newWSCase(t)
	_, token := wc.userWithToken(t)
	conn := rawUpgrade(t, wc, token)

	header := []byte{0x81, 0x80 | 127, 0, 0, 0, 0x40, 0, 0, 0, 0, 0, 0, 0, 0} // FIN text, masked, 1 GiB, zero mask
	chunk := make([]byte, 32<<10)
	const streamed = 8 << 20

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	written := make(chan int64, 1)
	go func() {
		n := int64(0)
		if _, err := conn.Write(header); err == nil {
			for n < streamed {
				m, err := conn.Write(chunk)
				n += int64(m)
				if err != nil {
					break // the server dropped the connection after its 1009: expected
				}
			}
		}
		written <- n
	}()
	frame := make([]byte, 4)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(wait)))
	_, err := readFull(conn, frame)
	require.NoError(t, err, "no close frame")
	sent := <-written

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("oversize: client sent %d bytes, server process allocated %d bytes", sent, allocated)

	assert.Equal(t, byte(0x88), frame[0], "a close frame")
	assert.Equal(t, uint16(ws.CloseTooBig), uint16(frame[2])<<8|uint16(frame[3]), "close 1009")
	assert.Less(t, allocated, uint64(1<<20), "allocations bounded by the limit, not by the frame")
	assert.Equal(t, int64(1), wc.hub.CloseCount(ws.CloseTooBig))
}

func readFull(c net.Conn, b []byte) (int, error) {
	n := 0
	for n < len(b) {
		m, err := c.Read(b[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// N idle connections stay under a fixed number of bytes each (heap and stacks, client and server in
// this one process): nothing is preallocated to the message size. Not parallel: it measures the
// process's memory.
func TestWSMemory_IdleConnectionsUnderBound(t *testing.T) {
	const n = 200
	const perPairBound = 96 << 10
	wc := newWSCase(t, enableWS(func(w *config.WSConfig) {
		w.PingIntervalSeconds = 300
		w.ReadTimeoutSeconds = 600
		w.MaxConnectionsPerUser = n
	}))
	_, token := wc.userWithToken(t)
	conns := make([]*websocket.Conn, 0, n)
	t.Cleanup(func() {
		for _, c := range conns {
			closeQuietly(c)
		}
	})
	measure := func() uint64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc + m.StackInuse
	}
	// One connection first, so the one-time costs (pools, the first upgrade) are in the baseline.
	c, resp, err := wc.dialRaw(t, "", tokenProtocols(token), nil)
	require.NoError(t, err, refusal(resp))
	conns = append(conns, c)
	waitFor(t, "the first connection", func() bool { return wc.hub.Connections() == 1 })
	before := measure()
	for i := 0; i < n; i++ {
		c, resp, err := wc.dialRaw(t, "", tokenProtocols(token), nil)
		require.NoError(t, err, refusal(resp))
		conns = append(conns, c)
	}
	waitFor(t, "every connection", func() bool { return wc.hub.Connections() == n+1 })
	after := measure()
	perPair := int64(after) - int64(before)
	perPair /= n
	t.Logf("idle memory: %d bytes per connection pair (client and server), bound %d", perPair, perPairBound)
	assert.Less(t, perPair, int64(perPairBound))
}
