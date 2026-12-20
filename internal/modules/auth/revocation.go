package auth

import (
	"context"
	"sync"
)

// SessionRevocation names the sessions a committed revocation ended: one session (SessionID), or
// every session of the user (SessionID 0) except KeepSessionID (0 keeps none).
type SessionRevocation struct {
	UserID        int64
	SessionID     int64
	KeepSessionID int64
}

// Covers reports whether the revocation ended session sessionID of user userID.
func (r SessionRevocation) Covers(userID, sessionID int64) bool {
	if r.UserID != userID {
		return false
	}
	if r.SessionID != 0 {
		return r.SessionID == sessionID
	}
	return r.KeepSessionID != sessionID // 0 keeps none: session ids start at 1
}

// RevocationNotifier hears about sessions that stopped being valid, AFTER the change committed (the
// WebSocket module closes their connections). It returns nothing on purpose: the revocation is stored
// and RequireAuth already refuses the session; a notifier that fails logs it, and its own backstop
// (the WebSocket session re-check, the token expiry) catches what it missed. A notifier never blocks.
type RevocationNotifier interface {
	SessionsRevoked(ctx context.Context, r SessionRevocation)
	// UserDeactivated: the user can no longer authenticate (a project's deactivation flow calls it
	// after its commit, through RevocationHooks.UserDeactivated).
	UserDeactivated(ctx context.Context, userID int64)
}

// RevocationHooks is the list of notifiers the auth flows call after every committed revocation.
// Empty, it does nothing: the default. A module adds its notifier once, at start (a ready hook in
// internal/app), before anything is served.
type RevocationHooks struct {
	mu        sync.RWMutex
	notifiers []RevocationNotifier
}

// NewRevocationHooks returns the empty list.
//
// @inject
func NewRevocationHooks() *RevocationHooks { return &RevocationHooks{} }

// Add registers a notifier.
func (h *RevocationHooks) Add(n RevocationNotifier) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.notifiers = append(h.notifiers, n)
}

func (h *RevocationHooks) list() []RevocationNotifier {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return append([]RevocationNotifier(nil), h.notifiers...)
}

// SessionsRevoked tells every notifier; call it only after the revocation committed.
func (h *RevocationHooks) SessionsRevoked(ctx context.Context, r SessionRevocation) {
	for _, n := range h.list() {
		n.SessionsRevoked(ctx, r)
	}
}

// UserDeactivated tells every notifier that userID can no longer authenticate; a project's
// deactivation flow calls it after its commit.
func (h *RevocationHooks) UserDeactivated(ctx context.Context, userID int64) {
	for _, n := range h.list() {
		n.UserDeactivated(ctx, userID)
	}
}
