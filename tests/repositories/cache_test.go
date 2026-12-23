package repositories_test

import (
	"context"
	"sync"
	"testing"
	"time"

	// >>> module: redis
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	// <<< module: redis
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	// >>> module: redis
	"new_project/internal/core/database"
	// <<< module: redis
	"new_project/internal/models"
	"new_project/internal/repositories"
	"new_project/tests/internal/testutil"
)

// clock is a settable time for the memory store; with Redis, advance moves miniredis's clock.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// store is one cache implementation under test, with a way to move its time forward.
type store struct {
	name    string
	cache   repositories.CacheRepository
	advance func(time.Duration)
}

func stores(t *testing.T) []store {
	t.Helper()
	clk := &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	all := []store{{"memory", repositories.NewMemoryCacheRepositoryWith(1000, clk.Now), clk.add}}
	// >>> module: redis
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(database.NewRedisOptions(mr.Addr(), "", 0, nil))
	t.Cleanup(func() { assert.NoError(t, rdb.Close()) })
	all = append(all, store{"redis", repositories.NewRedisCacheRepository(rdb), mr.FastForward})
	// <<< module: redis
	return all
}

func keys(name string, withIP bool) repositories.AttemptKeys {
	k := repositories.AttemptKeys{Lock: name + ":lock", Fails: name + ":fails", InFlight: name + ":inflight"}
	if withIP {
		k.IPFails = "ip:" + name
	}
	return k
}

var policy = repositories.AttemptPolicy{MaxFailures: 3, FailureWindow: time.Minute, Lockout: 5 * time.Minute, IPMax: 4, IPWindow: time.Hour}

// Both stores give the same answers for the same steps (the memory store mirrors the Redis scripts).
func TestCache_StoresAgree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, s := range stores(t) {
		t.Run(s.name, func(t *testing.T) {
			ok, err := s.cache.SetIfAbsent(ctx, "k", "v", time.Minute)
			require.NoError(t, err)
			assert.True(t, ok)
			ok, err = s.cache.SetIfAbsent(ctx, "k", "w", time.Minute)
			require.NoError(t, err)
			assert.False(t, ok, "SET NX")
			s.advance(time.Minute)
			ok, err = s.cache.SetIfAbsent(ctx, "k", "w", time.Minute)
			require.NoError(t, err)
			assert.True(t, ok, "expired")

			for want := int64(1); want <= 3; want++ {
				n, err := s.cache.IncrWithTTL(ctx, "c", time.Minute)
				require.NoError(t, err)
				assert.Equal(t, want, n)
			}
			s.advance(time.Minute)
			n, err := s.cache.IncrWithTTL(ctx, "c", time.Minute)
			require.NoError(t, err)
			assert.Equal(t, int64(1), n, "a fixed window restarts after its TTL")
			require.NoError(t, s.cache.Delete(ctx, "c"))

			// The attempt limit: MaxFailures failures lock; the lock refuses; it ends after Lockout.
			k := keys("login", false)
			for i := 0; i < policy.MaxFailures; i++ {
				out, err := s.cache.AdmitAttempt(ctx, k, policy)
				require.NoError(t, err)
				require.Equal(t, repositories.AdmitAllowed, out, "attempt %d", i+1)
				locked, err := s.cache.FinishAttempt(ctx, k, policy, repositories.FinishFailed)
				require.NoError(t, err)
				assert.Equal(t, i == policy.MaxFailures-1, locked, "the %d-th failure locks", policy.MaxFailures)
			}
			out, err := s.cache.AdmitAttempt(ctx, k, policy)
			require.NoError(t, err)
			assert.Equal(t, repositories.AdmitLocked, out)
			s.advance(policy.Lockout)
			out, err = s.cache.AdmitAttempt(ctx, k, policy)
			require.NoError(t, err)
			assert.Equal(t, repositories.AdmitAllowed, out, "the lock ended")
			_, err = s.cache.FinishAttempt(ctx, k, policy, repositories.FinishSucceeded)
			require.NoError(t, err)

			// A success clears the failures; a release counts nothing; reservations count against the limit.
			k = keys("clear", false)
			for i := 0; i < policy.MaxFailures-1; i++ {
				_, err := s.cache.AdmitAttempt(ctx, k, policy)
				require.NoError(t, err)
				_, err = s.cache.FinishAttempt(ctx, k, policy, repositories.FinishFailed)
				require.NoError(t, err)
			}
			_, err = s.cache.AdmitAttempt(ctx, k, policy)
			require.NoError(t, err)
			_, err = s.cache.FinishAttempt(ctx, k, policy, repositories.FinishSucceeded)
			require.NoError(t, err)
			for i := 0; i < policy.MaxFailures; i++ {
				out, err := s.cache.AdmitAttempt(ctx, k, policy)
				require.NoError(t, err)
				require.Equal(t, repositories.AdmitAllowed, out, "after a success, reservation %d", i+1)
			}
			out, err = s.cache.AdmitAttempt(ctx, k, policy)
			require.NoError(t, err)
			assert.Equal(t, repositories.AdmitLocked, out, "failures + in flight reach the limit")
			for i := 0; i < policy.MaxFailures; i++ {
				_, err := s.cache.FinishAttempt(ctx, k, policy, repositories.FinishReleased)
				require.NoError(t, err)
			}
			out, err = s.cache.AdmitAttempt(ctx, k, policy)
			require.NoError(t, err)
			assert.Equal(t, repositories.AdmitAllowed, out, "released attempts count nothing")
			_, err = s.cache.FinishAttempt(ctx, k, policy, repositories.FinishReleased)
			require.NoError(t, err)

			// The per-IP backstop closes the IP for every credential.
			for i := 0; i < policy.IPMax; i++ {
				k := keys("ip-user-"+string(rune('a'+i)), true)
				k.IPFails = "ip:shared"
				_, err := s.cache.AdmitAttempt(ctx, k, policy)
				require.NoError(t, err)
				_, err = s.cache.FinishAttempt(ctx, k, policy, repositories.FinishFailed)
				require.NoError(t, err)
			}
			fresh := keys("ip-user-z", true)
			fresh.IPFails = "ip:shared"
			out, err = s.cache.AdmitAttempt(ctx, fresh, policy)
			require.NoError(t, err)
			assert.Equal(t, repositories.AdmitIPClosed, out)
		})
	}
}

// The memory store is bounded: a full store sweeps its expired keys, and refuses (503) while every key
// is live, so a flood of new keys can never grow it.
func TestMemoryCache_IsBounded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clk := &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	cache := repositories.NewMemoryCacheRepositoryWith(3, clk.Now)
	for _, k := range []string{"a", "b", "c"} {
		_, err := cache.IncrWithTTL(ctx, k, time.Minute)
		require.NoError(t, err)
	}
	_, err := cache.IncrWithTTL(ctx, "d", time.Minute)
	require.Error(t, err)
	assert.True(t, models.IsErrorType(err, models.ErrorTypeServiceUnavailable), "fail closed: %v", err)
	_, err = cache.AdmitAttempt(ctx, keys("e", false), policy)
	require.Error(t, err, "an admission that needs a new key is refused too")
	n, err := cache.IncrWithTTL(ctx, "a", time.Minute)
	require.NoError(t, err, "an existing key still counts")
	assert.Equal(t, int64(2), n)

	clk.add(time.Minute)
	_, err = cache.IncrWithTTL(ctx, "d", time.Minute)
	require.NoError(t, err, "the expired keys were swept")
}

// Concurrent admissions of one credential never reserve more than the limit (the memory store's
// critical section is as atomic as the Redis script).
func TestMemoryCache_ConcurrentAdmit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cache := repositories.NewMemoryCacheRepository()
	k := keys("race", true)
	const n = 32
	outs := make([]repositories.AdmitOutcome, n)
	errs := testutil.RunConcurrently(n, func(i int) error {
		out, err := cache.AdmitAttempt(ctx, k, policy)
		outs[i] = out
		return err
	})
	allowed := 0
	for i, err := range errs {
		require.NoError(t, err)
		if outs[i] == repositories.AdmitAllowed {
			allowed++
		}
	}
	assert.Equal(t, policy.MaxFailures, allowed)
	errs = testutil.RunConcurrently(policy.MaxFailures, func(int) error {
		_, err := cache.FinishAttempt(ctx, k, policy, repositories.FinishFailed)
		return err
	})
	for _, err := range errs {
		require.NoError(t, err)
	}
	out, err := cache.AdmitAttempt(ctx, k, policy)
	require.NoError(t, err)
	assert.Equal(t, repositories.AdmitLocked, out, "the concurrent failures locked it exactly once")
}

// GetDelete returns a value once and deletes it in the same step: of many concurrent calls on one key
// exactly one finds it; a missing or expired key is not found and never an error.
func TestCache_GetDeleteIsSingleUse(t *testing.T) {
	t.Parallel()
	for _, s := range stores(t) {
		t.Run(s.name, func(t *testing.T) {
			ctx := context.Background()
			value, found, err := s.cache.GetDelete(ctx, "gd:missing")
			require.NoError(t, err)
			assert.False(t, found)
			assert.Empty(t, value)

			ok, err := s.cache.SetIfAbsent(ctx, "gd:once", "v1", time.Minute)
			require.NoError(t, err)
			require.True(t, ok)
			const n = 16
			founds := make([]bool, n)
			errs := testutil.RunConcurrently(n, func(i int) error {
				v, f, err := s.cache.GetDelete(ctx, "gd:once")
				if f && v != "v1" {
					return assert.AnError
				}
				founds[i] = f
				return err
			})
			winners := 0
			for i := range errs {
				require.NoError(t, errs[i])
				if founds[i] {
					winners++
				}
			}
			assert.Equal(t, 1, winners, "exactly one caller takes the value")

			ok, err = s.cache.SetIfAbsent(ctx, "gd:ttl", "v2", 30*time.Second)
			require.NoError(t, err)
			require.True(t, ok)
			s.advance(31 * time.Second)
			_, found, err = s.cache.GetDelete(ctx, "gd:ttl")
			require.NoError(t, err)
			assert.False(t, found, "an expired key is gone")
		})
	}
}
