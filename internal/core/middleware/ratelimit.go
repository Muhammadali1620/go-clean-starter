package middleware

import (
	"hash/fnv"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/labstack/echo/v4"
	"golang.org/x/time/rate"

	"new_project/internal/core/config"
	"new_project/internal/core/utils"
	"new_project/internal/models"
)

// The global rate limiter. A request that carries a valid ACCESS token is counted per user; any
// other request (no token, a malformed, expired, forged or refresh token) is counted per IP
// bucket (utils.ClientIPBucket, IPv6 /64). Both stores live in memory, per process: N processes
// multiply the limits. The token is checked by its signature only, never with a database call.
const (
	// rateLimitIdleTTL is how long an unused key stays in memory.
	rateLimitIdleTTL = 3 * time.Minute
	// rateLimitMaxKeys is the hard cap of keys per store (the memory bound). Past it, new keys
	// share one overflow bucket until idle keys expire.
	rateLimitMaxKeys = 200_000
	rateLimitShards  = 64
	rateLimitMessage = "rate limit exceeded"
)

// AccessTokenValidator checks an access token's signature, expiry and type and returns its user
// id. The auth module's JWT service implements it; the core never imports the module.
type AccessTokenValidator interface {
	ValidateAccess(token string) (int64, error)
}

// GlobalRateLimiter is the process-wide limiter's state.
type GlobalRateLimiter struct {
	tokens   AccessTokenValidator
	users    *keyedLimiter
	ips      *keyedLimiter
	exempted map[string]bool
}

// RateLimiterOption customizes NewGlobalRateLimiter.
type RateLimiterOption func(*GlobalRateLimiter)

// WithRateLimiterClock replaces the clock of both stores (tests).
func WithRateLimiterClock(now func() time.Time) RateLimiterOption {
	return func(l *GlobalRateLimiter) {
		l.users.now = now
		l.ips.now = now
	}
}

// WithRateLimiterMaxKeys replaces the per-store key cap (tests).
func WithRateLimiterMaxKeys(maxKeys int) RateLimiterOption {
	return func(l *GlobalRateLimiter) {
		l.users.maxKeys = int64(maxKeys)
		l.ips.maxKeys = int64(maxKeys)
	}
}

// WithExemptPaths exempts exact request paths (callbacks from a few fixed addresses that retry,
// such as a bot webhook).
func WithExemptPaths(paths ...string) RateLimiterOption {
	return func(l *GlobalRateLimiter) {
		if l.exempted == nil {
			l.exempted = map[string]bool{}
		}
		for _, p := range paths {
			l.exempted[p] = true
		}
	}
}

// NewGlobalRateLimiter builds the limiter from the validated configuration. tokens may be nil:
// every request is then counted per IP bucket.
func NewGlobalRateLimiter(cfg config.RateLimitConfig, tokens AccessTokenValidator, opts ...RateLimiterOption) *GlobalRateLimiter {
	l := &GlobalRateLimiter{
		tokens: tokens,
		users:  newKeyedLimiter(rate.Limit(cfg.UserRPS), cfg.UserBurst),
		ips:    newKeyedLimiter(rate.Limit(cfg.IPRPS), cfg.IPBurst),
	}
	for _, opt := range opts {
		opt(l)
	}
	return l
}

// Key returns the limiter key of a request: "u:<id>" for a valid access token, "ip:<bucket>"
// otherwise.
func (l *GlobalRateLimiter) Key(c echo.Context) (key string, perUser bool) {
	if l.tokens != nil {
		if header := c.Request().Header.Get(echo.HeaderAuthorization); strings.HasPrefix(header, "Bearer ") {
			if userID, err := l.tokens.ValidateAccess(strings.TrimPrefix(header, "Bearer ")); err == nil && userID > 0 {
				return "u:" + strconv.FormatInt(userID, 10), true
			}
		}
	}
	return "ip:" + utils.ClientIPBucket(c.RealIP()), false
}

func (l *GlobalRateLimiter) exempt(path string) bool {
	return l.exempted[path]
}

// Middleware returns the echo middleware. A refused request is a 429 with Retry-After.
func (l *GlobalRateLimiter) Middleware() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if l.exempt(c.Request().URL.Path) {
				return next(c)
			}
			key, perUser := l.Key(c)
			store := l.ips
			if perUser {
				store = l.users
			}
			if !store.allow(key) {
				return tooManyRequests(c, store.rps)
			}
			return next(c)
		}
	}
}

// KeyedRateLimit limits a route per key (for example per user, with a key function reading the
// authenticated user); an empty key is counted under one shared "anonymous" key. A refused
// request is a 429 with Retry-After.
func KeyedRateLimit(rps float64, burst int, key func(c echo.Context) string) echo.MiddlewareFunc {
	store := newKeyedLimiter(rate.Limit(rps), burst)
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			k := key(c)
			if k == "" {
				k = "anonymous"
			}
			if !store.allow(k) {
				return tooManyRequests(c, store.rps)
			}
			return next(c)
		}
	}
}

// tooManyRequests sets Retry-After (whole seconds until one token is back, at least 1) and
// returns the 429 error.
func tooManyRequests(c echo.Context, rps rate.Limit) error {
	retry := 1
	if rps > 0 {
		retry = int(math.Ceil(1 / float64(rps)))
		if retry < 1 {
			retry = 1
		}
	}
	c.Response().Header().Set(utils.HeaderRetryAfter, strconv.Itoa(retry))
	return models.NewAppError(models.ErrorTypeTooManyRequests, models.ErrCodeTooManyRequests, rateLimitMessage)
}

// keyedLimiter is a sharded map of token buckets with idle expiry and a hard key cap.
type keyedLimiter struct {
	rps     rate.Limit
	burst   int
	maxKeys int64
	now     func() time.Time

	total    atomic.Int64
	shards   [rateLimitShards]limiterShard
	overflow *rate.Limiter
}

type limiterShard struct {
	mu        sync.Mutex
	entries   map[string]*limiterEntry
	lastSweep time.Time
}

type limiterEntry struct {
	limiter *rate.Limiter
	seen    time.Time
}

func newKeyedLimiter(rps rate.Limit, burst int) *keyedLimiter {
	k := &keyedLimiter{
		rps:      rps,
		burst:    burst,
		maxKeys:  rateLimitMaxKeys,
		now:      time.Now,
		overflow: rate.NewLimiter(rps, burst),
	}
	for i := range k.shards {
		k.shards[i].entries = make(map[string]*limiterEntry)
	}
	return k
}

func (k *keyedLimiter) shardFor(key string) *limiterShard {
	h := fnv.New32a()
	h.Write([]byte(key)) //nolint:errcheck // hash.Hash.Write never returns an error
	return &k.shards[h.Sum32()%rateLimitShards]
}

// allow takes one token from key's bucket.
func (k *keyedLimiter) allow(key string) bool {
	now := k.now()
	s := k.shardFor(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.lastSweep) > rateLimitIdleTTL {
		k.sweepLocked(s, now)
	}
	entry, ok := s.entries[key]
	if !ok {
		if k.total.Load() >= k.maxKeys {
			k.sweepLocked(s, now)
		}
		if k.total.Load() >= k.maxKeys {
			// The store is full of live keys: share one bucket rather than grow.
			return k.overflow.AllowN(now, 1)
		}
		entry = &limiterEntry{limiter: rate.NewLimiter(k.rps, k.burst)}
		s.entries[key] = entry
		k.total.Add(1)
	}
	entry.seen = now
	return entry.limiter.AllowN(now, 1)
}

// sweepLocked drops the keys of s unused for rateLimitIdleTTL. s.mu must be held.
func (k *keyedLimiter) sweepLocked(s *limiterShard, now time.Time) {
	s.lastSweep = now
	for key, entry := range s.entries {
		if now.Sub(entry.seen) > rateLimitIdleTTL {
			delete(s.entries, key)
			k.total.Add(-1)
		}
	}
}
