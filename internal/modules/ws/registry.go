package ws

import (
	"context"
	"fmt"
	"sync"
)

// HandlerFunc handles one client message of its type. It runs on the connection's reader, inside
// HandlerTimeout: keep it short (the connection reads nothing else meanwhile, pongs included); longer
// work is an asynq task. A returned AppError becomes an error envelope with its code and message;
// any other error an INTERNAL_ERROR envelope (and a log line). A handler error never closes the
// connection.
type HandlerFunc func(ctx context.Context, s *Session, env Envelope) error

// Registry maps message types to handlers. A project registers its types once, at start (a ready
// hook or its routes file), before the server accepts connections.
type Registry struct {
	mu       sync.RWMutex
	handlers map[MessageType]HandlerFunc
}

// NewRegistry returns the empty registry: with no type registered every client message is answered
// with an UNKNOWN_TYPE error envelope.
//
// @inject
func NewRegistry() *Registry {
	return &Registry{handlers: map[MessageType]HandlerFunc{}}
}

// Register adds the handler of type t. A malformed, reserved or already registered type is a
// programming error found at start: it panics.
func (r *Registry) Register(t MessageType, h HandlerFunc) {
	if !ValidMessageType(t) || t == TypeError || h == nil {
		panic(fmt.Sprintf("ws: cannot register message type %q", t))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.handlers[t]; ok {
		panic(fmt.Sprintf("ws: message type %q registered twice", t))
	}
	r.handlers[t] = h
}

func (r *Registry) lookup(t MessageType) (HandlerFunc, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	h, ok := r.handlers[t]
	return h, ok
}

// Session is a handler's view of its connection.
type Session struct {
	c *conn
}

// UserID is the authenticated user of the connection.
func (s *Session) UserID() int64 { return s.c.userID }

// SessionID is the auth session of the connection's token or ticket.
func (s *Session) SessionID() int64 { return s.c.sessionID }

// Send queues env for this connection only. A message over WS_MAX_MESSAGE_BYTES is refused; a full
// queue closes the connection with 1008 (ErrConnectionClosed).
func (s *Session) Send(env Envelope) error {
	data, err := s.c.hub.marshal(env)
	if err != nil {
		return err
	}
	if !s.c.enqueue(&outbound{data: data}) {
		return ErrConnectionClosed
	}
	return nil
}
