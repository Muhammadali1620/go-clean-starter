package auth

import (
	"errors"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"new_project/internal/core/clock"
	"new_project/internal/core/config"
)

// TokenType tells an access token from a refresh token; each is refused where the other is
// expected.
type TokenType string

// The token types.
const (
	TokenAccess  TokenType = "access"
	TokenRefresh TokenType = "refresh"
)

// ErrInvalidToken is every token failure: malformed, forged, expired, wrong type. Callers answer
// one uniform 401 for it.
var ErrInvalidToken = errors.New("invalid or expired token")

// Claims are the token claims: the standard ones (sub is the user id, jti a random id), the token
// type, the session (sid, both tokens) and, in a refresh token, the session's generation (gen).
type Claims struct {
	jwt.RegisteredClaims
	Type       TokenType `json:"typ"`
	SessionID  int64     `json:"sid"`
	Generation int       `json:"gen,omitempty"`
}

// AccessClaims are what an access token proves, and until when (UTC).
type AccessClaims struct {
	UserID    int64
	SessionID int64
	ExpiresAt time.Time
}

// RefreshClaims are what a refresh token proves.
type RefreshClaims struct {
	UserID     int64
	SessionID  int64
	Generation int
}

// JwtService issues and checks HS256 tokens signed with JWT_SECRET.
type JwtService struct {
	secret     []byte
	accessTTL  time.Duration
	refreshTTL time.Duration
	now        func() time.Time
}

// NewJwtService returns the token service of the validated configuration.
//
// @inject
func NewJwtService(cfg *config.Config) *JwtService {
	return &JwtService{
		secret:     []byte(cfg.JWT.Secret),
		accessTTL:  time.Duration(cfg.JWT.AccessExpiryMinutes) * time.Minute,
		refreshTTL: time.Duration(cfg.JWT.RefreshExpiryDays) * 24 * time.Hour,
		now:        clock.NowUTC,
	}
}

// RefreshTTL is how long a refresh token (and so an idle session) lives.
func (s *JwtService) RefreshTTL() time.Duration { return s.refreshTTL }

// IssuePair issues an access token and a refresh token of generation for the session sessionID of
// userID.
func (s *JwtService) IssuePair(userID, sessionID int64, generation int) (TokenPair, error) {
	if userID < 1 || sessionID < 1 || generation < 1 {
		return TokenPair{}, errors.New("issue tokens: user, session and generation must be positive")
	}
	now := s.now()
	access, accessExp, err := s.issue(userID, sessionID, 0, TokenAccess, now, s.accessTTL)
	if err != nil {
		return TokenPair{}, err
	}
	refresh, refreshExp, err := s.issue(userID, sessionID, generation, TokenRefresh, now, s.refreshTTL)
	if err != nil {
		return TokenPair{}, err
	}
	return TokenPair{AccessToken: access, AccessExpiresAt: accessExp, RefreshToken: refresh, RefreshExpiresAt: refreshExp}, nil
}

func (s *JwtService) issue(userID, sessionID int64, generation int, typ TokenType, now time.Time, ttl time.Duration) (string, time.Time, error) {
	exp := now.Add(ttl)
	claims := Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   strconv.FormatInt(userID, 10),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(exp),
			ID:        uuid.NewString(),
		},
		Type:       typ,
		SessionID:  sessionID,
		Generation: generation,
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.secret)
	if err != nil {
		return "", time.Time{}, err
	}
	return token, exp, nil
}

// ValidateAccess checks an access token and returns its user id (the global rate limiter's view;
// RequireAuth uses ParseAccess and checks the session too). A refresh token is refused.
func (s *JwtService) ValidateAccess(token string) (int64, error) {
	c, err := s.ParseAccess(token)
	return c.UserID, err
}

// ParseAccess checks an access token and returns its user and session. A refresh token is refused.
func (s *JwtService) ParseAccess(token string) (AccessClaims, error) {
	claims, userID, err := s.validate(token, TokenAccess)
	if err != nil || claims.SessionID < 1 {
		return AccessClaims{}, ErrInvalidToken
	}
	return AccessClaims{UserID: userID, SessionID: claims.SessionID, ExpiresAt: claims.ExpiresAt.UTC()}, nil
}

// ValidateRefresh checks a refresh token and returns its user, session and generation. An access
// token is refused.
func (s *JwtService) ValidateRefresh(token string) (RefreshClaims, error) {
	claims, userID, err := s.validate(token, TokenRefresh)
	if err != nil || claims.SessionID < 1 || claims.Generation < 1 {
		return RefreshClaims{}, ErrInvalidToken
	}
	return RefreshClaims{UserID: userID, SessionID: claims.SessionID, Generation: claims.Generation}, nil
}

func (s *JwtService) validate(token string, want TokenType) (Claims, int64, error) {
	var claims Claims
	parsed, err := jwt.ParseWithClaims(token, &claims, func(*jwt.Token) (any, error) { return s.secret, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(s.now),
	)
	if err != nil || !parsed.Valid || claims.Type != want {
		return Claims{}, 0, ErrInvalidToken
	}
	userID, err := strconv.ParseInt(claims.Subject, 10, 64)
	if err != nil || userID < 1 {
		return Claims{}, 0, ErrInvalidToken
	}
	return claims, userID, nil
}
