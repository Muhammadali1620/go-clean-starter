package server_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"new_project/internal/core/config"
	"new_project/internal/core/middleware"
	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

// The auth module's part of the global middleware tests: the rate limiter's per-user bucket needs a
// valid access token. This file goes with the auth module.

// The global limiter counts a valid access token per user and anything else per IP bucket, and
// answers 429 with Retry-After.
func TestGlobalRateLimiter_PerIPAndPerUser(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t, testutil.WithConfig(func(cfg *config.Config) {
		cfg.Server.RateLimit = config.RateLimitConfig{UserRPS: 1, UserBurst: 3, IPRPS: 1, IPBurst: 2}
	}))
	frozen := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	srv := testutil.NewHTTPServer(t, app, testutil.WithGlobalRateLimiter(middleware.WithRateLimiterClock(func() time.Time { return frozen })))
	codes := func(token string, n int) []int {
		var out []int
		for i := 0; i < n; i++ {
			out = append(out, srv.Do(t, http.MethodGet, "/api/v1/me", token, nil).StatusCode)
		}
		return out
	}
	assert.Equal(t, []int{401, 401, 429}, codes("", 3), "anonymous: per IP, burst 2 (the clock is frozen: no refill)")
	user := testutil.CreateUser(t, app.DB, auth.RoleUser)
	assert.Equal(t, []int{200, 200, 200, 429}, codes(app.Token(t, user), 4), "a valid token: its own bucket, burst 3")
	resp := srv.Do(t, http.MethodGet, "/api/v1/me", "", nil)
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	assert.NotEmpty(t, resp.Header.Get("Retry-After"))
}
