package server_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/middleware"
	"new_project/internal/core/server"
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
