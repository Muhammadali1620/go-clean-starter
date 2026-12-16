package repositories

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"

	"new_project/internal/models"
)

// CacheRepository is the small Redis surface the application uses. Every counter with a TTL is
// one atomic operation, so a key can never be left without its expiry.
type CacheRepository interface {
	// SetIfAbsent stores value under key with the TTL only when the key does not exist (SET NX
	// EX); it reports whether it stored.
	SetIfAbsent(ctx context.Context, key, value string, ttl time.Duration) (bool, error)
	// IncrWithTTL increments key and sets its TTL when the key is new, in one atomic script; it
	// returns the new count.
	IncrWithTTL(ctx context.Context, key string, ttl time.Duration) (int64, error)
	Delete(ctx context.Context, key string) error
}

type redisCacheRepository struct {
	client *redis.Client
}

// NewRedisCacheRepository returns the cache over client; a nil client (no Redis configured)
// answers every call with a 503.
//
// @inject
func NewRedisCacheRepository(client *redis.Client) CacheRepository {
	return &redisCacheRepository{client: client}
}

// errCacheUnavailable is the answer of every call when no Redis is configured.
func errCacheUnavailable() error {
	return models.NewAppError(models.ErrorTypeServiceUnavailable, models.ErrCodeServiceUnavailable, "the cache is not configured")
}

func (r *redisCacheRepository) SetIfAbsent(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
	if r.client == nil {
		return false, errCacheUnavailable()
	}
	return r.client.SetNX(ctx, key, value, ttl).Result()
}

// incrWithTTLScript increments a counter and gives a new key its TTL atomically.
var incrWithTTLScript = redis.NewScript(`
local n = redis.call("INCR", KEYS[1])
if n == 1 then
  redis.call("PEXPIRE", KEYS[1], ARGV[1])
end
return n
`)

func (r *redisCacheRepository) IncrWithTTL(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	if r.client == nil {
		return 0, errCacheUnavailable()
	}
	return incrWithTTLScript.Run(ctx, r.client, []string{key}, ttl.Milliseconds()).Int64()
}

func (r *redisCacheRepository) Delete(ctx context.Context, key string) error {
	if r.client == nil {
		return errCacheUnavailable()
	}
	return r.client.Del(ctx, key).Err()
}
