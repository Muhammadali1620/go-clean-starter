package server_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/core/middleware"
	"new_project/internal/core/server"
	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

func TestHealth_OKAndDatabaseDown(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	srv := testutil.NewHTTPServer(t, app, testutil.WithHealthRoute())
	resp := srv.Do(t, http.MethodGet, "/health", "", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.JSONEq(t, `{"status":"OK","database":"OK"}`, string(resp.Body), "the answer reveals nothing about the deployment")

	e := echo.New()
	e.GET("/health", middleware.HealthHandler(downPinger{}))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.JSONEq(t, `{"status":"OK","database":"DOWN"}`, rec.Body.String())
}

type downPinger struct{}

func (downPinger) PingContext(context.Context) error { return errors.New("down") }

func TestCORS_OnlyListedOrigins(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	srv := testutil.NewHTTPServer(t, app, testutil.WithCORS())
	preflight := func(origin string) *testutil.Response {
		return srv.DoWithHeaders(t, http.MethodOptions, "/api/v1/me", "", map[string]string{
			"Origin": origin, "Access-Control-Request-Method": http.MethodGet,
		}, nil)
	}
	allowed := preflight(testutil.TestCORSOrigins[0])
	assert.Equal(t, testutil.TestCORSOrigins[0], allowed.Header.Get(echo.HeaderAccessControlAllowOrigin))
	other := preflight("https://evil.example.com")
	assert.Empty(t, other.Header.Get(echo.HeaderAccessControlAllowOrigin))
}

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

// X-Real-IP is trusted only from loopback and private peers (the proxy); a public peer keeps its
// own address, so it cannot choose its rate-limit bucket.
func TestIPExtractor_TrustsXRealIPOnlyFromTheProxy(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	e := server.NewRouter(app.Container, server.RouterOptions{})
	for _, tc := range []struct{ peer, want string }{
		{"203.0.113.5:4000", "203.0.113.5"},
		{"127.0.0.1:4000", "198.51.100.7"},
		{"10.0.0.2:4000", "198.51.100.7"},
		{"172.18.0.1:4000", "198.51.100.7"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = tc.peer
		req.Header.Set(echo.HeaderXRealIP, "198.51.100.7")
		assert.Equal(t, tc.want, e.IPExtractor(req), tc.peer)
	}
}
