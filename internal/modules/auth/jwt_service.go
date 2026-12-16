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

// Claims are the token claims: the standard ones (sub is the user id, jti a random id) and the
// token type.
type Claims struct {
	jwt.RegisteredClaims
	Type TokenType `json:"typ"`
}

// TokenPair is an access and a refresh token with their expiry times (UTC).
type TokenPair struct {
	AccessToken      string    `json:"access_token" example:"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9..."`
	AccessExpiresAt  time.Time `json:"access_expires_at" example:"2026-01-01T12:30:00Z"`
	RefreshToken     string    `json:"refresh_token" example:"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9..."`
	RefreshExpiresAt time.Time `json:"refresh_expires_at" example:"2026-01-31T12:00:00Z"`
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

// IssuePair issues an access and a refresh token for userID.
func (s *JwtService) IssuePair(userID int64) (TokenPair, error) {
	now := s.now()
	access, accessExp, err := s.issue(userID, TokenAccess, now, s.accessTTL)
	if err != nil {
		return TokenPair{}, err
	}
	refresh, refreshExp, err := s.issue(userID, TokenRefresh, now, s.refreshTTL)
	if err != nil {
		return TokenPair{}, err
	}
	return TokenPair{AccessToken: access, AccessExpiresAt: accessExp, RefreshToken: refresh, RefreshExpiresAt: refreshExp}, nil
}

func (s *JwtService) issue(userID int64, typ TokenType, now time.Time, ttl time.Duration) (string, time.Time, error) {
	exp := now.Add(ttl)
	claims := Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   strconv.FormatInt(userID, 10),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(exp),
			ID:        uuid.NewString(),
		},
		Type: typ,
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.secret)
	if err != nil {
		return "", time.Time{}, err
	}
	return token, exp, nil
}

// ValidateAccess checks an access token and returns its user id. A refresh token is refused.
func (s *JwtService) ValidateAccess(token string) (int64, error) {
	return s.validate(token, TokenAccess)
}

// ValidateRefresh checks a refresh token and returns its user id. An access token is refused.
func (s *JwtService) ValidateRefresh(token string) (int64, error) {
	return s.validate(token, TokenRefresh)
}

func (s *JwtService) validate(token string, want TokenType) (int64, error) {
	var claims Claims
	parsed, err := jwt.ParseWithClaims(token, &claims, func(*jwt.Token) (any, error) { return s.secret, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(s.now),
	)
	if err != nil || !parsed.Valid || claims.Type != want {
		return 0, ErrInvalidToken
	}
	userID, err := strconv.ParseInt(claims.Subject, 10, 64)
	if err != nil || userID < 1 {
		return 0, ErrInvalidToken
	}
	return userID, nil
}
