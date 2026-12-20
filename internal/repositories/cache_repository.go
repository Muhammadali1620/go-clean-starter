package repositories

import (
	"context"
	"sync"
	"time"

	"new_project/internal/core/clock"
	"new_project/internal/models"
)

// CacheRepository is the small cache surface the application uses: counters and attempt limits with
// a TTL. Every operation is atomic (one Redis script, or one critical section of the memory store), so
// a key can never be left without its expiry.
//
// Two implementations: Redis (cache_redis_repository.go, part of the redis module; shared by every
// process) and the bounded memory store below (per process: N processes allow N times every limit).
// Without the redis module, or with REDIS_HOST empty, the memory store is used.
type CacheRepository interface {
	// SetIfAbsent stores value under key with the TTL only when the key does not exist (SET NX
	// EX); it reports whether it stored.
	SetIfAbsent(ctx context.Context, key, value string, ttl time.Duration) (bool, error)
	// IncrWithTTL increments key and sets its TTL when the key is new, in one atomic step; it
	// returns the new count.
	IncrWithTTL(ctx context.Context, key string, ttl time.Duration) (int64, error)
	Delete(ctx context.Context, key string) error
	// GetDelete returns the value of key and deletes it in one atomic step (GETDEL): of two concurrent
	// calls on one key, exactly one finds it (a single-use token). A missing or expired key is not
	// found, never an error.
	GetDelete(ctx context.Context, key string) (value string, found bool, err error)
	// AdmitAttempt reserves one attempt of a credential under policy, or refuses it (nothing
	// reserved). Every admitted attempt is ended with FinishAttempt.
	AdmitAttempt(ctx context.Context, keys AttemptKeys, policy AttemptPolicy) (AdmitOutcome, error)
	// FinishAttempt ends an admitted attempt; locked reports whether this failure set the lock.
	FinishAttempt(ctx context.Context, keys AttemptKeys, policy AttemptPolicy, outcome FinishOutcome) (locked bool, err error)
}

// AttemptKeys are the keys of one credential's attempt limit: Lock (present while the credential is
// locked), Fails (the failures in the current failure window), InFlight (attempts admitted and not
// finished yet) and, optionally, IPFails (the per-IP failure backstop of the same request). Keys hold
// only identifiers (a normalised login, a user id, a client IP bucket), never a secret.
type AttemptKeys struct {
	Lock     string
	Fails    string
	InFlight string
	IPFails  string
}

// AttemptPolicy is the per-credential limit: MaxFailures failures, each within FailureWindow of the
// previous one, lock the credential for Lockout. IPMax failures per IPWindow close the client IP (used
// only when the keys have IPFails).
type AttemptPolicy struct {
	MaxFailures   int
	FailureWindow time.Duration
	Lockout       time.Duration
	IPMax         int
	IPWindow      time.Duration
}

// AdmitOutcome is the answer of AdmitAttempt.
type AdmitOutcome int

// The admission outcomes.
const (
	// AdmitAllowed: one attempt is reserved (InFlight); the caller must finish it.
	AdmitAllowed AdmitOutcome = 0
	// AdmitLocked: the credential is locked, or its failures plus the attempts in flight already reach
	// the limit. Nothing was reserved.
	AdmitLocked AdmitOutcome = 1
	// AdmitIPClosed: the client IP reached its failure backstop. Nothing was reserved.
	AdmitIPClosed AdmitOutcome = 2
)

// FinishOutcome is how an admitted attempt ended.
type FinishOutcome string

// The finish outcomes.
const (
	// FinishFailed: a counted failure (a wrong password, an unknown login).
	FinishFailed FinishOutcome = "fail"
	// FinishSucceeded: the password was correct; the failure counter is deleted.
	FinishSucceeded FinishOutcome = "ok"
	// FinishReleased: the attempt must not count (a database error after admission).
	FinishReleased FinishOutcome = "release"
)

// AttemptInFlightTTL bounds a reservation whose request died without finishing (a crashed process):
// the slot frees itself after this long without a new admission.
const AttemptInFlightTTL = time.Minute

// The memory store's bounds.
const (
	// DefaultMemoryCacheMaxKeys bounds the memory store: a flood of new keys (one per guessed login)
	// can never grow it without limit.
	DefaultMemoryCacheMaxKeys = 100_000
	// memorySweepInterval: a full store sweeps its expired keys at most this often; between sweeps a
	// new key is refused at once (503), so a full store never costs a scan per request.
	memorySweepInterval = time.Second
)

// errCacheFull is the answer of a full memory store: fail closed (a limiter that cannot count refuses).
func errCacheFull() error {
	return models.NewAppError(models.ErrorTypeServiceUnavailable, models.ErrCodeServiceUnavailable,
		"the cache is full, please retry later")
}

type memoryEntry struct {
	n         int64
	s         string
	expiresAt time.Time
}

// memoryCacheRepository is the per-process cache: a map with a TTL per key, swept lazily (no
// goroutine), bounded by maxKeys.
type memoryCacheRepository struct {
	mu        sync.Mutex
	entries   map[string]memoryEntry
	maxKeys   int
	now       func() time.Time
	lastSweep time.Time
}

// NewMemoryCacheRepository returns the bounded per-process cache. digen provides it when the redis
// module is absent; the Redis provider returns it when REDIS_HOST is empty.
func NewMemoryCacheRepository() CacheRepository {
	return NewMemoryCacheRepositoryWith(DefaultMemoryCacheMaxKeys, clock.NowUTC)
}

// NewMemoryCacheRepositoryWith returns a memory cache with its bound and clock (tests set both).
func NewMemoryCacheRepositoryWith(maxKeys int, now func() time.Time) CacheRepository {
	return &memoryCacheRepository{entries: map[string]memoryEntry{}, maxKeys: maxKeys, now: now}
}

// get returns the live entry of key (an expired one is deleted). Callers hold mu.
func (m *memoryCacheRepository) get(key string, now time.Time) (memoryEntry, bool) {
	e, ok := m.entries[key]
	if !ok {
		return memoryEntry{}, false
	}
	if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
		delete(m.entries, key)
		return memoryEntry{}, false
	}
	return e, true
}

// room makes sure n new keys fit: when the store is full it sweeps the expired keys (at most once per
// memorySweepInterval) and refuses when still full. Callers hold mu.
func (m *memoryCacheRepository) room(n int, now time.Time) error {
	if len(m.entries)+n <= m.maxKeys {
		return nil
	}
	if now.Sub(m.lastSweep) >= memorySweepInterval {
		m.lastSweep = now
		for k, e := range m.entries {
			if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
				delete(m.entries, k)
			}
		}
	}
	if len(m.entries)+n <= m.maxKeys {
		return nil
	}
	return errCacheFull()
}

// newKeys counts the keys of list that do not exist yet. Callers hold mu.
func (m *memoryCacheRepository) newKeys(now time.Time, list ...string) int {
	n := 0
	for _, k := range list {
		if k == "" {
			continue
		}
		if _, ok := m.get(k, now); !ok {
			n++
		}
	}
	return n
}

func (m *memoryCacheRepository) SetIfAbsent(_ context.Context, key, value string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if _, ok := m.get(key, now); ok {
		return false, nil
	}
	if err := m.room(1, now); err != nil {
		return false, err
	}
	m.entries[key] = memoryEntry{s: value, expiresAt: now.Add(ttl)}
	return true, nil
}

func (m *memoryCacheRepository) GetDelete(_ context.Context, key string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.get(key, m.now())
	if !ok {
		return "", false, nil
	}
	delete(m.entries, key)
	return e.s, true, nil
}

// incr increments key; a new key (or one without a TTL) gets ttl. Callers hold mu and made room.
func (m *memoryCacheRepository) incr(key string, ttl time.Duration, now time.Time) int64 {
	e, ok := m.get(key, now)
	if !ok || e.expiresAt.IsZero() {
		e.expiresAt = now.Add(ttl)
	}
	e.n++
	m.entries[key] = e
	return e.n
}

func (m *memoryCacheRepository) IncrWithTTL(_ context.Context, key string, ttl time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if err := m.room(m.newKeys(now, key), now); err != nil {
		return 0, err
	}
	return m.incr(key, ttl, now), nil
}

func (m *memoryCacheRepository) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, key)
	return nil
}

// AdmitAttempt mirrors the Redis admit script (cache_redis_repository.go) step for step.
func (m *memoryCacheRepository) AdmitAttempt(_ context.Context, keys AttemptKeys, policy AttemptPolicy) (AdmitOutcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if _, locked := m.get(keys.Lock, now); locked {
		return AdmitLocked, nil
	}
	fails, _ := m.get(keys.Fails, now)
	inflight, _ := m.get(keys.InFlight, now)
	if fails.n+inflight.n >= int64(policy.MaxFailures) {
		return AdmitLocked, nil
	}
	if keys.IPFails != "" {
		if ip, ok := m.get(keys.IPFails, now); ok && ip.n >= int64(policy.IPMax) {
			return AdmitIPClosed, nil
		}
	}
	if err := m.room(m.newKeys(now, keys.InFlight), now); err != nil {
		return AdmitLocked, err
	}
	inflight.n++
	inflight.expiresAt = now.Add(AttemptInFlightTTL)
	m.entries[keys.InFlight] = inflight
	return AdmitAllowed, nil
}

// FinishAttempt mirrors the Redis finish script (cache_redis_repository.go) step for step.
func (m *memoryCacheRepository) FinishAttempt(_ context.Context, keys AttemptKeys, policy AttemptPolicy, outcome FinishOutcome) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if inflight, ok := m.get(keys.InFlight, now); ok {
		if inflight.n > 1 {
			inflight.n--
			m.entries[keys.InFlight] = inflight
		} else {
			delete(m.entries, keys.InFlight)
		}
	}
	switch outcome {
	case FinishSucceeded:
		delete(m.entries, keys.Fails)
		return false, nil
	case FinishFailed:
	default:
		return false, nil
	}
	if err := m.room(m.newKeys(now, keys.Fails, keys.Lock, keys.IPFails), now); err != nil {
		return false, err
	}
	locked := false
	fails, _ := m.get(keys.Fails, now)
	fails.n++
	fails.expiresAt = now.Add(policy.FailureWindow) // the window restarts at every failure
	if fails.n >= int64(policy.MaxFailures) {
		m.entries[keys.Lock] = memoryEntry{n: 1, expiresAt: now.Add(policy.Lockout)}
		delete(m.entries, keys.Fails)
		locked = true
	} else {
		m.entries[keys.Fails] = fails
	}
	if keys.IPFails != "" {
		m.incr(keys.IPFails, policy.IPWindow, now)
	}
	return locked, nil
}
