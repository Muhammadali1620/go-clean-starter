package ws

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"new_project/internal/core/clock"
	"new_project/internal/core/config"
	"new_project/internal/modules/auth"
	"new_project/internal/repositories"
)

// HubChannelPrefix starts the PubSub channel of the hub's cross-process messages; the channel is
// "ws:hub:<REDIS_DB>". Redis pub/sub ignores the selected database, so the number in the name gives two
// deployments on one Redis server with different REDIS_DB values the separation their keys already have.
const HubChannelPrefix = "ws:hub"

// Timings of the hub.
const (
	// ShutdownGrace: how long Shutdown waits for the connections to finish their 1001 handshake
	// before it drops the rest (below the HTTP runner's 10 s shutdown bound).
	ShutdownGrace = 5 * time.Second
	// shutdownDrop bounds the wait for the dropped connections' goroutines.
	shutdownDrop = 3 * time.Second
	// publishTimeout bounds one publish to the PubSub (a local send never waits for it).
	publishTimeout = 2 * time.Second
	// recheckTimeout bounds one session re-check.
	recheckTimeout = 10 * time.Second
	// kickRingSize: the revocations remembered for the upgrades in flight (see attach).
	kickRingSize = 1024
)

// PublishProbeInterval: once a publish failed (the circuit is open), at most one publish per interval
// tries the PubSub again (the probe); every other publish is skipped at once, so an outage never makes
// a caller (a logout, a send) wait more than one probe per interval. A skipped message is lost:
// delivery is best-effort, and a lost kick is caught by the session re-check.
const PublishProbeInterval = time.Second

var (
	errShuttingDown = errors.New("ws: the server is shutting down")
	// ErrMessageTooBig: an outgoing message over WS_MAX_MESSAGE_BYTES.
	ErrMessageTooBig = errors.New("ws: the message is over WS_MAX_MESSAGE_BYTES")
)

// hubKind is the kind of a cross-process hub message.
type hubKind string

const (
	hubToUser hubKind = "user"
	hubToAll  hubKind = "all"
	hubKick   hubKind = "kick"
)

// hubMessage is what the hub publishes. Origin is the publishing process: it already delivered
// locally and ignores its own message.
type hubMessage struct {
	Origin    string          `json:"o"`
	Kind      hubKind         `json:"k"`
	UserID    int64           `json:"u,omitempty"`
	SessionID int64           `json:"s,omitempty"`
	Keep      int64           `json:"keep,omitempty"`
	Data      json.RawMessage `json:"d,omitempty"`
}

type kickRecord struct {
	seq uint64
	rev auth.SessionRevocation
}

// Hub holds this process's connections: per user, in connect order. A send delivers locally first
// (a non-blocking enqueue per connection: a send never blocks and never waits for Redis), then
// publishes to the other processes through the PubSub (Redis with the redis module, otherwise
// nothing leaves the process). Delivery is best-effort. The hub is the auth module's revocation
// notifier when the module is on (internal/app/ws_runner.go).
type Hub struct {
	cfg     config.WSConfig
	pubsub  repositories.PubSub
	guard   *auth.Guard
	origin  string
	channel string
	now     func() time.Time

	mu      sync.RWMutex
	users   map[int64][]*conn  // the connections a send reaches, per user, oldest first
	served  map[*conn]struct{} // every connection whose serve runs (a replaced one too, until it ends)
	seq     uint64
	closing bool
	drained chan struct{} // closed when closing and the last connection ended
	kicks   [kickRingSize]kickRecord
	kickSeq uint64

	// live counts the goroutines the hub owns (each connection's serve, writer and pinger, and the
	// subscription loop): zero once Shutdown and Run returned.
	live    atomic.Int64
	breaker publishBreaker
	// ClockForTests replaces the publish breaker's clock (nil: clock.NowUTC).
	ClockForTests func() time.Time
	// closes counts the closes the server decided, per code (CloseCount).
	closes map[CloseCode]*atomic.Int64
}

// allCloseCodes are the codes the server decides (closes counts each).
var allCloseCodes = []CloseCode{CloseGoingAway, CloseUnsupportedData, CloseInvalidPayload, CloseSlowClient,
	CloseTooBig, CloseInternal, CloseAuthEnded, CloseReplaced}

// NewHub returns the hub. It starts nothing: Run (the HTTP mode's background job) subscribes and
// re-checks the sessions.
//
// @inject
func NewHub(cfg *config.Config, pubsub repositories.PubSub, guard *auth.Guard) (*Hub, error) {
	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	return &Hub{
		cfg: cfg.WS, pubsub: pubsub, guard: guard, origin: hex.EncodeToString(id), now: clock.NowUTC,
		channel: fmt.Sprintf("%s:%d", HubChannelPrefix, cfg.Redis.DB),
		users:   map[int64][]*conn{}, served: map[*conn]struct{}{}, drained: make(chan struct{}),
		closes: newCloseCounters(),
	}, nil
}

func newCloseCounters() map[CloseCode]*atomic.Int64 {
	m := make(map[CloseCode]*atomic.Int64, len(allCloseCodes))
	for _, code := range allCloseCodes {
		m[code] = &atomic.Int64{}
	}
	return m
}

// CloseCount is how many connections the server decided to close with code since start (a dropped
// slow client cannot read its 1008, so the count is the server's record of it).
func (h *Hub) CloseCount(code CloseCode) int64 {
	if n, ok := h.closes[code]; ok {
		return n.Load()
	}
	return 0
}

// Channel is the hub's PubSub channel.
func (h *Hub) Channel() string { return h.channel }

// LiveGoroutines is the number of goroutines the hub owns now.
func (h *Hub) LiveGoroutines() int64 { return h.live.Load() }

// Closing reports whether Shutdown started (new upgrades are refused with 503).
func (h *Hub) Closing() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.closing
}

// Connections is the number of this process's open connections.
func (h *Hub) Connections() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.served)
}

// publishBreaker is the circuit of the PubSub publishes (PublishProbeInterval).
type publishBreaker struct {
	mu        sync.Mutex
	open      bool
	nextProbe time.Time
	skipped   int64
}

func (h *Hub) breakerNow() time.Time {
	if h.ClockForTests != nil {
		return h.ClockForTests()
	}
	return clock.NowUTC()
}

// publishAllowed reports whether a publish may try the PubSub now: always while the circuit is closed;
// while it is open, once per PublishProbeInterval (that call claims the probe).
func (h *Hub) publishAllowed() bool {
	b := &h.breaker
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.open {
		return true
	}
	now := h.breakerNow()
	if now.Before(b.nextProbe) {
		b.skipped++
		return false
	}
	b.nextProbe = now.Add(PublishProbeInterval)
	return true
}

// publishDone records a publish's outcome: a failure opens the circuit, the first success closes it. Each
// transition is logged once; a skipped message never is.
func (h *Hub) publishDone(err error) {
	b := &h.breaker
	b.mu.Lock()
	wasOpen, skipped := b.open, b.skipped
	if err != nil {
		b.open = true
		b.nextProbe = h.breakerNow().Add(PublishProbeInterval)
	} else {
		b.open, b.skipped = false, 0
	}
	b.mu.Unlock()
	switch {
	case err != nil && !wasOpen:
		log.Printf("ws: hub publish failed, circuit open: sends reach only this process, one probe per %s: %v", PublishProbeInterval, err)
	case err == nil && wasOpen:
		log.Printf("ws: hub publish restored, circuit closed (%d messages skipped meanwhile)", skipped)
	}
}

func (h *Hub) marshal(env Envelope) ([]byte, error) {
	data, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	if len(data) > h.cfg.MaxMessageBytes {
		return nil, ErrMessageTooBig
	}
	return data, nil
}

func errorEnvelope(id string, code ErrorCode, message string) Envelope {
	payload, err := json.Marshal(ErrorPayload{Code: code, Message: message})
	if err != nil { // two strings always encode
		payload = nil
	}
	return Envelope{Type: TypeError, ID: id, Payload: payload}
}

// kickMark returns the revocation counter before an upgrade's authentication: attach closes the new
// connection if a revocation after the mark covers its session (the race between the check and the
// registration).
func (h *Hub) kickMark() uint64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.kickSeq
}

// attach registers an accepted connection. A revocation since mark that covers its session closes it
// with 4001 at once; a connection over the cap (counting only connections not already closing) closes
// the user's oldest with 4003. While the hub shuts down it refuses (errShuttingDown).
func (h *Hub) attach(c *conn, mark uint64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing {
		return errShuttingDown
	}
	// More than kickRingSize revocations during one upgrade cannot be checked here: the periodic
	// re-check catches such a session.
	if h.kickSeq-mark <= kickRingSize {
		for s := mark + 1; s <= h.kickSeq; s++ {
			if rec := h.kicks[s%kickRingSize]; rec.seq == s && rec.rev.Covers(c.userID, c.sessionID) {
				c.requestClose(CloseAuthEnded, "session revoked")
				break
			}
		}
	}
	h.seq++
	c.seq = h.seq
	// Only the connections still served count toward the cap and receive sends: a closing one (a kick,
	// a slow client, a handshake still running) leaves the user's list now, and stays in served until it
	// ends.
	list := make([]*conn, 0, len(h.users[c.userID])+1)
	for _, other := range h.users[c.userID] {
		if !other.closing() {
			list = append(list, other)
		}
	}
	if !c.closing() {
		list = append(list, c)
	}
	for len(list) > h.cfg.MaxConnectionsPerUser {
		list[0].requestClose(CloseReplaced, "replaced by a newer connection")
		list = list[1:]
	}
	if len(list) == 0 {
		delete(h.users, c.userID)
	} else {
		h.users[c.userID] = list
	}
	h.served[c] = struct{}{}
	h.live.Add(1) // the connection's serve, released by detach
	return nil
}

// detach removes a connection whose serve ended (it may already be off its user's list: replaced).
func (h *Hub) detach(c *conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	list := h.users[c.userID]
	for i, other := range list {
		if other == c {
			list = append(list[:i:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(h.users, c.userID)
	} else {
		h.users[c.userID] = list
	}
	delete(h.served, c)
	h.live.Add(-1)
	if h.closing && len(h.served) == 0 {
		close(h.drained)
	}
}

// SendToUser delivers env to every connection of userID on this process, then publishes it to the
// other processes. It returns an error only for a message it cannot send at all (encoding, over
// WS_MAX_MESSAGE_BYTES); a PubSub failure is logged once per outage and the local delivery stands.
func (h *Hub) SendToUser(ctx context.Context, userID int64, env Envelope) error {
	data, err := h.marshal(env)
	if err != nil {
		return err
	}
	h.deliverUser(userID, data)
	h.publish(ctx, hubMessage{Origin: h.origin, Kind: hubToUser, UserID: userID, Data: data})
	return nil
}

// Broadcast delivers env to every connection, on this process and (through the PubSub) the others.
func (h *Hub) Broadcast(ctx context.Context, env Envelope) error {
	data, err := h.marshal(env)
	if err != nil {
		return err
	}
	h.deliverAll(data)
	h.publish(ctx, hubMessage{Origin: h.origin, Kind: hubToAll, Data: data})
	return nil
}

// SessionsRevoked closes, with 4001, the connections of the revoked sessions here and on the other
// processes (auth.RevocationNotifier; called after the revocation committed).
func (h *Hub) SessionsRevoked(ctx context.Context, r auth.SessionRevocation) {
	h.kickLocal(r)
	h.publish(ctx, hubMessage{Origin: h.origin, Kind: hubKick, UserID: r.UserID, SessionID: r.SessionID, Keep: r.KeepSessionID})
}

// UserDeactivated closes every connection of the user, everywhere (auth.RevocationNotifier).
func (h *Hub) UserDeactivated(ctx context.Context, userID int64) {
	h.SessionsRevoked(ctx, auth.SessionRevocation{UserID: userID})
}

func (h *Hub) deliverUser(userID int64, data []byte) {
	m := &outbound{data: data}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, c := range h.users[userID] {
		c.enqueue(m)
	}
}

func (h *Hub) deliverAll(data []byte) {
	m := &outbound{data: data}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, list := range h.users {
		for _, c := range list {
			c.enqueue(m)
		}
	}
}

func (h *Hub) kickLocal(r auth.SessionRevocation) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.kickSeq++
	h.kicks[h.kickSeq%kickRingSize] = kickRecord{seq: h.kickSeq, rev: r}
	for _, c := range h.users[r.UserID] {
		if r.Covers(c.userID, c.sessionID) {
			c.requestClose(CloseAuthEnded, "session revoked")
		}
	}
}

// publish sends m to the other processes, through the breaker (PublishProbeInterval). A failure never
// touches a connection.
func (h *Hub) publish(ctx context.Context, m hubMessage) {
	payload, err := json.Marshal(m)
	if err != nil {
		log.Printf("ws: encode a hub message: %v", err)
		return
	}
	if !h.publishAllowed() {
		return
	}
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
	err = h.pubsub.Publish(pctx, h.channel, payload)
	cancel()
	h.publishDone(err)
}

// receive handles one message of another process (the PubSub handler: it never blocks).
func (h *Hub) receive(payload []byte) {
	var m hubMessage
	if err := json.Unmarshal(payload, &m); err != nil {
		log.Printf("ws: ignored a malformed hub message: %v", err)
		return
	}
	if m.Origin == h.origin {
		return
	}
	if len(m.Data) > h.cfg.MaxMessageBytes {
		log.Printf("ws: ignored a hub message over WS_MAX_MESSAGE_BYTES (%d bytes)", len(m.Data))
		return
	}
	switch m.Kind {
	case hubToUser:
		if m.UserID > 0 && len(m.Data) > 0 {
			h.deliverUser(m.UserID, m.Data)
		}
	case hubToAll:
		if len(m.Data) > 0 {
			h.deliverAll(m.Data)
		}
	case hubKick:
		if m.UserID > 0 {
			h.kickLocal(auth.SessionRevocation{UserID: m.UserID, SessionID: m.SessionID, KeepSessionID: m.Keep})
		}
	default:
		log.Printf("ws: ignored a hub message of unknown kind %q", m.Kind)
	}
}

// Recheck checks, in batched queries (auth.LiveSessionsChunk ids each), that the sessions of this
// process's connections are still live, and closes with 4001 the connections of every session that
// is proven revoked, expired or of an inactive user. A database error closes nothing: it is returned
// (Run logs it) and the next interval tries again.
func (h *Hub) Recheck(ctx context.Context) error {
	h.mu.RLock()
	bySession := map[int64][]*conn{}
	for _, list := range h.users {
		for _, c := range list {
			bySession[c.sessionID] = append(bySession[c.sessionID], c)
		}
	}
	h.mu.RUnlock()
	if len(bySession) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(bySession))
	for id := range bySession {
		ids = append(ids, id)
	}
	live, err := h.guard.LiveSessions(ctx, ids)
	if err != nil {
		return err
	}
	alive := make(map[int64]bool, len(live))
	for _, id := range live {
		alive[id] = true
	}
	for id, conns := range bySession {
		if alive[id] {
			continue
		}
		for _, c := range conns {
			c.requestClose(CloseAuthEnded, "session ended")
		}
	}
	return nil
}

// Run is the hub's work while the HTTP mode serves: one PubSub subscription for the process (in one
// goroutine, joined here) and the session re-check every WS_SESSION_RECHECK_SECONDS. When ctx ends it
// shuts down: every connection closes with 1001 and Run returns after their goroutines ended.
func (h *Hub) Run(ctx context.Context) error {
	subCtx, stop := context.WithCancel(ctx)
	defer stop()
	var subErr error
	var wg sync.WaitGroup
	wg.Add(1)
	h.live.Add(1)
	go func() {
		defer h.live.Add(-1)
		defer wg.Done()
		subErr = h.pubsub.Subscribe(subCtx, h.channel, h.receive)
	}()

	ticker := time.NewTicker(time.Duration(h.cfg.SessionRecheckSeconds) * time.Second)
	defer ticker.Stop()
	for running := true; running; {
		select {
		case <-ctx.Done():
			running = false
		case <-ticker.C:
			rctx, cancel := context.WithTimeout(ctx, recheckTimeout)
			if err := h.Recheck(rctx); err != nil && ctx.Err() == nil {
				log.Printf("ws: session re-check failed, nothing closed: %v", err)
			}
			cancel()
		}
	}
	stop()
	wg.Wait()
	return errors.Join(subErr, h.Shutdown())
}

// Shutdown refuses new connections, closes every connection with 1001, waits ShutdownGrace for their
// handshakes, drops the rest and returns once every connection goroutine ended (an error if they did
// not within the drop bound). A second call returns at once.
func (h *Hub) Shutdown() error {
	h.mu.Lock()
	if h.closing {
		h.mu.Unlock()
		return nil
	}
	h.closing = true
	if len(h.served) == 0 {
		close(h.drained)
	}
	all := h.snapshotLocked()
	h.mu.Unlock()

	for _, c := range all {
		c.requestClose(CloseGoingAway, "server shutting down")
	}
	grace := time.NewTimer(ShutdownGrace)
	defer grace.Stop()
	select {
	case <-h.drained:
		return nil
	case <-grace.C:
	}
	// The drop bound covers the drops themselves: a drop that blocked (a close handshake no deadline
	// ends) would otherwise push Shutdown past the HTTP runner's own bound unnoticed.
	dropBy := clock.NowUTC().Add(shutdownDrop)
	drop := time.NewTimer(shutdownDrop)
	defer drop.Stop()
	h.mu.RLock()
	rest := h.snapshotLocked()
	h.mu.RUnlock()
	for _, c := range rest {
		c.closeNow()
	}
	select {
	case <-h.drained:
		if late := clock.NowUTC().Sub(dropBy); late > 0 {
			return fmt.Errorf("ws: the connections ended %s after the shutdown bound", late.Round(time.Millisecond))
		}
		return nil
	case <-drop.C:
		return fmt.Errorf("ws: %d connections did not end within the shutdown bound", h.Connections())
	}
}

// snapshotLocked lists every connection still served (replaced ones included). Callers hold mu.
func (h *Hub) snapshotLocked() []*conn {
	out := make([]*conn, 0, len(h.served))
	for c := range h.served {
		out = append(out, c)
	}
	return out
}
