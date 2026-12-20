package repositories

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/redis/go-redis/v9"
)

// The Redis cache: part of the redis module (remove this file with it; digen then provides the memory
// store). Every count-and-TTL operation is one atomic script.

type redisCacheRepository struct {
	client *redis.Client
}

// NewRedisCacheRepository returns the cache over client, shared by every process. Without a client
// (REDIS_HOST empty) it returns the per-process memory store and says so once.
//
// @inject
func NewRedisCacheRepository(client *redis.Client) CacheRepository {
	if client == nil {
		log.Println("cache: Redis is not configured: the cache and every limit built on it are per process")
		return NewMemoryCacheRepository()
	}
	return &redisCacheRepository{client: client}
}

func (r *redisCacheRepository) SetIfAbsent(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
	return r.client.SetNX(ctx, key, value, ttl).Result()
}

// incrWithTTLScript increments a counter and gives a new key (or one that somehow has no TTL) its TTL
// atomically.
var incrWithTTLScript = redis.NewScript(`
local n = redis.call("INCR", KEYS[1])
if n == 1 or redis.call("PTTL", KEYS[1]) < 0 then
  redis.call("PEXPIRE", KEYS[1], ARGV[1])
end
return n
`)

func (r *redisCacheRepository) IncrWithTTL(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	return incrWithTTLScript.Run(ctx, r.client, []string{key}, ttl.Milliseconds()).Int64()
}

func (r *redisCacheRepository) Delete(ctx context.Context, key string) error {
	return r.client.Del(ctx, key).Err()
}

func (r *redisCacheRepository) GetDelete(ctx context.Context, key string) (string, bool, error) {
	value, err := r.client.GetDel(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

var (
	// KEYS: lock, fails, inflight[, ip_fails]. ARGV: max_failures, inflight_ttl_ms, ip_max.
	// Returns 0 (one attempt reserved), 1 (locked or full) or 2 (IP closed). The reservation is what
	// bounds the password comparisons under concurrency: failures + in-flight < max.
	admitAttemptScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 then
  return 1
end
local fails = tonumber(redis.call('GET', KEYS[2]) or '0')
local inflight = tonumber(redis.call('GET', KEYS[3]) or '0')
if fails + inflight >= tonumber(ARGV[1]) then
  return 1
end
if #KEYS >= 4 then
  local ip = tonumber(redis.call('GET', KEYS[4]) or '0')
  if ip >= tonumber(ARGV[3]) then
    return 2
  end
end
redis.call('INCR', KEYS[3])
redis.call('PEXPIRE', KEYS[3], ARGV[2])
return 0
`)

	// KEYS: lock, fails, inflight[, ip_fails]. ARGV: outcome (fail|ok|release), max_failures,
	// failure_window_ms, lockout_ms, ip_window_ms. Gives the reservation back, then: a failure is
	// counted (its window restarts at every failure) and the MaxFailures-th one sets the lock and
	// deletes the counter; a success deletes the counter; a release counts nothing. Returns 1 when
	// this call set the lock.
	finishAttemptScript = redis.NewScript(`
local inflight = tonumber(redis.call('GET', KEYS[3]) or '0')
if inflight > 1 then
  redis.call('DECR', KEYS[3])
elseif inflight == 1 then
  redis.call('DEL', KEYS[3])
end
if ARGV[1] == 'ok' then
  redis.call('DEL', KEYS[2])
  return 0
end
if ARGV[1] ~= 'fail' then
  return 0
end
local locked = 0
local fails = redis.call('INCR', KEYS[2])
redis.call('PEXPIRE', KEYS[2], ARGV[3])
if fails >= tonumber(ARGV[2]) then
  redis.call('SET', KEYS[1], '1', 'PX', ARGV[4])
  redis.call('DEL', KEYS[2])
  locked = 1
end
if #KEYS >= 4 then
  local n = redis.call('INCR', KEYS[4])
  if n == 1 or redis.call('PTTL', KEYS[4]) < 0 then
    redis.call('PEXPIRE', KEYS[4], ARGV[5])
  end
end
return locked
`)
)

func attemptKeyList(keys AttemptKeys) []string {
	list := []string{keys.Lock, keys.Fails, keys.InFlight}
	if keys.IPFails != "" {
		list = append(list, keys.IPFails)
	}
	return list
}

func (r *redisCacheRepository) AdmitAttempt(ctx context.Context, keys AttemptKeys, policy AttemptPolicy) (AdmitOutcome, error) {
	n, err := admitAttemptScript.Run(ctx, r.client, attemptKeyList(keys),
		policy.MaxFailures, AttemptInFlightTTL.Milliseconds(), policy.IPMax).Int64()
	if err != nil {
		return AdmitLocked, fmt.Errorf("attempt admit: %w", err)
	}
	switch AdmitOutcome(n) {
	case AdmitAllowed, AdmitLocked, AdmitIPClosed:
		return AdmitOutcome(n), nil
	default:
		return AdmitLocked, fmt.Errorf("attempt admit: unexpected script result %d", n)
	}
}

func (r *redisCacheRepository) FinishAttempt(ctx context.Context, keys AttemptKeys, policy AttemptPolicy, outcome FinishOutcome) (bool, error) {
	n, err := finishAttemptScript.Run(ctx, r.client, attemptKeyList(keys), string(outcome),
		policy.MaxFailures, policy.FailureWindow.Milliseconds(), policy.Lockout.Milliseconds(),
		policy.IPWindow.Milliseconds()).Int64()
	if err != nil {
		return false, fmt.Errorf("attempt finish: %w", err)
	}
	return n == 1, nil
}
