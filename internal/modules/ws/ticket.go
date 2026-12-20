package ws

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"new_project/internal/models"
	"new_project/internal/repositories"
)

// TicketTTL is how long a ticket can be used (once).
const TicketTTL = 30 * time.Second

// ticketBytes is the ticket's randomness; ticketChars its base64url length (no padding).
const (
	ticketBytes     = 32
	ticketChars     = 43
	ticketKeyPrefix = "ws:ticket:"
)

const msgInvalidTicket = "invalid, used or expired ticket"

// TicketClaims is what a ticket stands for: the user and session of the access token that asked for
// it, and that token's expiry (the connection closes with 4001 then, as it would with the token).
type TicketClaims struct {
	UserID    int64
	SessionID int64
	ExpiresAt time.Time
}

// TicketStore issues and consumes the one-time tickets of the WebSocket upgrade. A ticket is 32
// random bytes; only its SHA-256 is stored, through the cache (Redis when the redis module is
// present; otherwise the bounded per-process memory store, so a ticket works only on the process
// that issued it), for TicketTTL. Consuming it deletes it in the same atomic step: a ticket used
// twice, or after its TTL, is refused.
type TicketStore struct {
	cache repositories.CacheRepository
}

// NewTicketStore returns the ticket store over the cache.
//
// @inject
func NewTicketStore(cache repositories.CacheRepository) *TicketStore {
	return &TicketStore{cache: cache}
}

func ticketKey(ticket string) string {
	sum := sha256.Sum256([]byte(ticket))
	return ticketKeyPrefix + hex.EncodeToString(sum[:])
}

// Issue stores a new ticket for claims and returns it. A cache failure is a 503.
func (s *TicketStore) Issue(ctx context.Context, claims TicketClaims) (string, error) {
	raw := make([]byte, ticketBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	ticket := base64.RawURLEncoding.EncodeToString(raw)
	value := fmt.Sprintf("%d:%d:%d", claims.UserID, claims.SessionID, claims.ExpiresAt.Unix())
	stored, err := s.cache.SetIfAbsent(ctx, ticketKey(ticket), value, TicketTTL)
	if err != nil {
		return "", unavailable(err)
	}
	if !stored { // 256 random bits never collide: a server bug, never a silent success
		return "", models.NewAppError(models.ErrorTypeInternal, models.ErrCodeInternalError, "a new ticket collided")
	}
	return ticket, nil
}

// Consume returns the claims of ticket and deletes it. A malformed, unknown, used or expired ticket
// is the 401 of every refused credential; a cache failure is a 503, never a 401.
func (s *TicketStore) Consume(ctx context.Context, ticket string) (TicketClaims, error) {
	if !validTicketShape(ticket) {
		return TicketClaims{}, unauthorizedTicket()
	}
	value, found, err := s.cache.GetDelete(ctx, ticketKey(ticket))
	if err != nil {
		return TicketClaims{}, unavailable(err)
	}
	if !found {
		return TicketClaims{}, unauthorizedTicket()
	}
	claims, err := parseTicketValue(value)
	if err != nil {
		return TicketClaims{}, err
	}
	return claims, nil
}

func validTicketShape(ticket string) bool {
	if len(ticket) != ticketChars {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(ticket)
	return err == nil
}

// parseTicketValue reads what Issue stored; anything else is a server bug (500).
func parseTicketValue(value string) (TicketClaims, error) {
	parts := strings.Split(value, ":")
	bad := models.NewAppError(models.ErrorTypeInternal, models.ErrCodeInternalError, "a stored ticket is malformed")
	if len(parts) != 3 {
		return TicketClaims{}, bad
	}
	nums := make([]int64, 3)
	for i, p := range parts {
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil || n < 1 {
			return TicketClaims{}, errors.Join(bad, err)
		}
		nums[i] = n
	}
	return TicketClaims{UserID: nums[0], SessionID: nums[1], ExpiresAt: time.Unix(nums[2], 0).UTC()}, nil
}

func unauthorizedTicket() error {
	return models.NewAppError(models.ErrorTypeUnauthorized, models.ErrCodeUnauthorized, msgInvalidTicket)
}

// unavailable maps an infrastructure failure (the cache, Redis) to 503; an AppError that is not a
// 500 (the full memory store's 503) is returned as it is.
func unavailable(err error) error {
	var appErr *models.AppError
	if errors.As(err, &appErr) && appErr.Type != models.ErrorTypeInternal {
		return err
	}
	return &models.AppError{Type: models.ErrorTypeServiceUnavailable, Code: models.ErrCodeServiceUnavailable,
		Message: "the WebSocket service is temporarily unavailable, please retry", Err: err}
}
