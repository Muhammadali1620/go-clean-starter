// Package ws is the optional WebSocket module: one authenticated route (GET /api/v1/ws), a one-time
// ticket route, a JSON envelope with a handler registry a project fills, and a hub that pushes to a
// user's connections or to everyone (across processes through Redis when the redis module is
// present). It is OFF unless WS_ENABLED=true. Pushes are best-effort: a project that needs delivery
// guarantees builds acks and replay on top. CONTRIBUTING.md "WebSocket module" is the reference.
package ws

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
)

// AppProtocol is the subprotocol the server selects. A client authenticating with its access token
// offers it together with one BearerProtocolPrefix entry: the server selects ONLY AppProtocol, so the
// token entry is never echoed back.
const (
	AppProtocol          = "app.v1"
	BearerProtocolPrefix = "bearer."
)

// CloseCode is a WebSocket close status the module sends. CONTRIBUTING.md "WebSocket module" keeps
// the table. 4001 and 4003 tell a client not to retry with the same credentials; they are sent only
// on a proven fact, never on a database, cache or Redis error.
type CloseCode int

// The close codes.
const (
	// CloseGoingAway: the server shuts down; reconnect (another process serves).
	CloseGoingAway CloseCode = 1001
	// CloseUnsupportedData: a binary message (the protocol is JSON text).
	CloseUnsupportedData CloseCode = 1003
	// CloseInvalidPayload: a malformed envelope.
	CloseInvalidPayload CloseCode = 1007
	// CloseSlowClient: the connection's send queue was full (the client does not read).
	CloseSlowClient CloseCode = 1008
	// CloseTooBig: a message over WS_MAX_MESSAGE_BYTES (the library sends it at the limit).
	CloseTooBig CloseCode = 1009
	// CloseInternal: the server could not serve the connection (its own failure).
	CloseInternal CloseCode = 1011
	// CloseAuthEnded: the access token expired, or the session was proven revoked, expired or its
	// user inactive. Reconnect with a fresh token or ticket.
	CloseAuthEnded CloseCode = 4001
	// CloseReplaced: the user opened more than WS_MAX_CONNECTIONS_PER_USER connections on this
	// process; the oldest is closed.
	CloseReplaced CloseCode = 4003
)

// MessageType is the type of an envelope: a lower-case name a project registers (Registry.Register).
type MessageType string

// TypeError is the server's answer to a message it could not handle (unknown type, a handler error).
// It is reserved: a project cannot register it.
const TypeError MessageType = "error"

// ErrorCode is the code of an error envelope's payload.
type ErrorCode string

// The error envelope codes of the module itself; a handler's AppError keeps its own code.
const (
	ErrCodeUnknownType   ErrorCode = "UNKNOWN_TYPE"
	ErrCodeInternalError ErrorCode = "INTERNAL_ERROR"
)

// Envelope is every message in both directions: {"type": ..., "id": ..., "payload": ...}. ID is the
// client's correlation id (echoed in the answer), at most MaxEnvelopeIDBytes.
type Envelope struct {
	Type    MessageType     `json:"type"`
	ID      string          `json:"id,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// ErrorPayload is the payload of a TypeError envelope.
type ErrorPayload struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
}

// MaxEnvelopeIDBytes bounds an envelope's id.
const MaxEnvelopeIDBytes = 64

// messageTypePattern is the shape of a message type: a lower-case letter, then up to 63 of a-z, 0-9,
// "_" and ".".
var messageTypePattern = regexp.MustCompile(`^[a-z][a-z0-9_.]{0,63}$`)

// ValidMessageType reports whether t has the shape of a message type.
func ValidMessageType(t MessageType) bool { return messageTypePattern.MatchString(string(t)) }

var errMalformedEnvelope = errors.New("ws: malformed envelope")

// decodeEnvelope reads one client message strictly: a JSON object with only type, id and payload, a
// type of the right shape and an id within its bound. Anything else is malformed (close 1007).
func decodeEnvelope(data []byte) (Envelope, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var env Envelope
	if err := dec.Decode(&env); err != nil {
		return Envelope{}, errMalformedEnvelope
	}
	if dec.More() {
		return Envelope{}, errMalformedEnvelope
	}
	if !ValidMessageType(env.Type) || len(env.ID) > MaxEnvelopeIDBytes {
		return Envelope{}, errMalformedEnvelope
	}
	return env, nil
}
