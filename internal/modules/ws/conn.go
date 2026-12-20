package ws

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	"github.com/coder/websocket"

	"new_project/internal/core/clock"
	"new_project/internal/core/config"
	"new_project/internal/models"
)

// HandlerTimeout bounds one message handler (config.WSHandlerTimeoutSeconds: the pong wait is validated
// to be longer).
const HandlerTimeout = config.WSHandlerTimeoutSeconds * time.Second

// CloseHandshakeBound is the hard deadline of a close handshake on the raw connection. The library's
// handshake reads the rest of a partial frame with no deadline of its own (Go cleared the server's at
// the hijack): without this bound a client that stalls mid-frame would hold the connection for ever.
const CloseHandshakeBound = 10 * time.Second

// ErrConnectionClosed: the connection is closing or closed (Session.Send).
var ErrConnectionClosed = errors.New("ws: the connection is closed")

// outbound is one queued message; recipients of one hub send share its bytes.
type outbound struct {
	data []byte
}

// conn is one WebSocket connection. Three goroutines serve it, all joined by serve: the reader (the
// HTTP handler goroutine itself), the writer and the pinger. Nothing is preallocated to the message
// size: the reader allocates per message, up to its real size.
type conn struct {
	hub       *Hub
	ws        *websocket.Conn
	raw       net.Conn // the hijacked connection (connCapture): the module bounds and drops it itself
	userID    int64
	sessionID int64
	expiresAt time.Time
	seq       uint64 // connect order within the hub (the per-user cap closes the oldest)

	queue      chan *outbound
	closeOnce  sync.Once
	closeReq   chan struct{} // closed by requestClose
	closeCode  CloseCode     // set once, before closeReq is closed
	closeWhy   string
	readerDone chan struct{}
}

func (h *Hub) newConn(ws *websocket.Conn, raw net.Conn, userID, sessionID int64, expiresAt time.Time) *conn {
	return &conn{
		hub: h, ws: ws, raw: raw, userID: userID, sessionID: sessionID, expiresAt: expiresAt,
		queue:      make(chan *outbound, h.cfg.SendQueue),
		closeReq:   make(chan struct{}),
		readerDone: make(chan struct{}),
	}
}

// requestClose asks the writer to close the connection with code; the first request wins. It never
// blocks.
func (c *conn) requestClose(code CloseCode, why string) {
	c.closeOnce.Do(func() {
		c.closeCode, c.closeWhy = code, why
		if n, ok := c.hub.closes[code]; ok {
			n.Add(1)
		}
		close(c.closeReq)
	})
}

func (c *conn) closing() bool {
	select {
	case <-c.closeReq:
		return true
	default:
		return false
	}
}

// enqueue queues m without ever blocking: a full queue closes the connection with 1008 (a slow
// client) and the message is dropped. It reports whether m was queued.
func (c *conn) enqueue(m *outbound) bool {
	if c.closing() {
		return false
	}
	select {
	case c.queue <- m:
		return true
	default:
		c.requestClose(CloseSlowClient, "slow client: the send queue is full")
		return false
	}
}

// setRawDeadline sets the deadline of every read and write on the raw connection, the library's own
// included. A connection that is already closed has nothing left to bound.
func (c *conn) setRawDeadline(t time.Time) {
	if c.raw == nil {
		return
	}
	if err := c.raw.SetDeadline(t); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Printf("ws: set the connection's deadline: %v", err)
	}
}

// boundClose gives a close handshake its hard deadline (CloseHandshakeBound).
func (c *conn) boundClose() {
	c.setRawDeadline(clock.NowUTC().Add(CloseHandshakeBound)) // a socket deadline: the real clock
}

// closeNow drops the TCP connection without a close handshake (a dead peer, the end of shutdown). A
// deadline in the past first ends every blocked read and write at once, a close handshake in progress
// too: the library's CloseNow alone only waits while a Close runs.
func (c *conn) closeNow() {
	c.setRawDeadline(time.Unix(1, 0))
	if err := c.ws.CloseNow(); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Printf("ws: drop connection: %v", err)
	}
}

// serve runs the connection until it ends: the writer and the pinger in their own goroutines, the
// reader here. It returns only after both goroutines returned.
func (c *conn) serve(registry *Registry) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.ws.SetReadLimit(int64(c.hub.cfg.MaxMessageBytes))

	writerDone := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	c.hub.live.Add(2)
	go func() {
		defer c.hub.live.Add(-1)
		defer wg.Done()
		defer close(writerDone)
		c.writeLoop(ctx)
	}()
	go func() {
		defer c.hub.live.Add(-1)
		defer wg.Done()
		c.pingLoop(ctx)
	}()

	c.readLoop(ctx, registry)
	close(c.readerDone)
	// The writer finishes a close handshake it started (it never uses ctx for it); only then ctx ends,
	// so no write is cut in the middle of the close frame.
	<-writerDone
	cancel()
	wg.Wait()
	c.closeNow()
}

// readLoop reads messages until the connection fails or closes. Once a close was requested it keeps
// reading (and discards) so the close handshake can complete.
func (c *conn) readLoop(ctx context.Context, registry *Registry) {
	session := &Session{c: c}
	for {
		typ, data, err := c.ws.Read(ctx)
		if err != nil {
			if errors.Is(err, websocket.ErrMessageTooBig) {
				// The library already sent 1009 at the limit, before reading more: drop the rest.
				c.requestClose(CloseTooBig, "message too big")
				c.closeNow()
			}
			return
		}
		if c.closing() {
			continue
		}
		if typ != websocket.MessageText {
			c.requestClose(CloseUnsupportedData, "binary messages are not supported")
			continue
		}
		env, err := decodeEnvelope(data)
		if err != nil {
			c.requestClose(CloseInvalidPayload, "malformed envelope")
			continue
		}
		c.dispatch(ctx, registry, session, env)
	}
}

// dispatch runs the handler of env inside HandlerTimeout; an unknown type, a handler error or a
// handler panic is answered with an error envelope, never a close.
func (c *conn) dispatch(ctx context.Context, registry *Registry, session *Session, env Envelope) {
	h, ok := registry.lookup(env.Type)
	if !ok {
		c.sendError(env.ID, ErrCodeUnknownType, "unknown message type")
		return
	}
	hctx, cancel := context.WithTimeout(ctx, HandlerTimeout)
	defer cancel()
	if err := callHandler(hctx, h, session, env); err != nil {
		var appErr *models.AppError
		if errors.As(err, &appErr) && appErr.Type != models.ErrorTypeInternal {
			c.sendError(env.ID, ErrorCode(appErr.Code), appErr.Message)
			return
		}
		log.Printf("ws: handler of %s failed: %v", env.Type, err)
		c.sendError(env.ID, ErrCodeInternalError, "internal error")
	}
}

// callHandler runs h and turns a panic into an error.
func callHandler(ctx context.Context, h HandlerFunc, s *Session, env Envelope) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("ws: handler panicked: %v", r)
		}
	}()
	return h(ctx, s, env)
}

// sendError queues an error envelope; a failure to encode the server's own envelope closes with 1011.
func (c *conn) sendError(id string, code ErrorCode, message string) {
	data, err := c.hub.marshal(errorEnvelope(id, code, message))
	if err != nil {
		log.Printf("ws: encode an error envelope: %v", err)
		c.requestClose(CloseInternal, "internal error")
		return
	}
	c.enqueue(&outbound{data: data})
}

// writeLoop writes queued messages, closes on request and at the token's expiry.
func (c *conn) writeLoop(ctx context.Context) {
	var expiry <-chan time.Time
	if !c.expiresAt.IsZero() {
		timer := time.NewTimer(max(c.expiresAt.Sub(c.hub.now()), 0))
		defer timer.Stop()
		expiry = timer.C
	}
	writeTimeout := time.Duration(c.hub.cfg.WriteTimeoutSeconds) * time.Second
	for {
		select {
		case m := <-c.queue:
			wctx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := c.ws.Write(wctx, websocket.MessageText, m.data)
			cancel()
			if err != nil {
				// A peer that does not take a message within the timeout is gone or too slow: drop it.
				c.closeNow()
				return
			}
		case <-c.closeReq:
			// The library allows about 5 s to write and 5 s to hear the answer, but reads the rest of a
			// partial frame without any bound: the raw connection's deadline bounds the whole handshake.
			c.boundClose()
			if err := c.ws.Close(websocket.StatusCode(c.closeCode), c.closeWhy); err != nil {
				c.closeNow() // the peer did not complete the handshake: nothing more to say to it
			}
			return
		case <-expiry:
			c.requestClose(CloseAuthEnded, "access token expired")
		case <-c.readerDone:
			return
		}
	}
}

// pingLoop pings every PingInterval; a ping not answered within ReadTimeout minus PingInterval drops
// the peer, so nothing heard for about ReadTimeout means a dead connection.
func (c *conn) pingLoop(ctx context.Context) {
	interval := time.Duration(c.hub.cfg.PingIntervalSeconds) * time.Second
	pongWait := time.Duration(c.hub.cfg.ReadTimeoutSeconds)*time.Second - interval
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pctx, cancel := context.WithTimeout(ctx, pongWait)
			err := c.ws.Ping(pctx)
			cancel()
			if err != nil {
				if ctx.Err() == nil && !c.closing() {
					c.closeNow()
				}
				return
			}
		}
	}
}
