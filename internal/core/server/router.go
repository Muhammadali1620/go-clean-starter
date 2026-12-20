package server

import (
	"net/http"
	"time"

	"github.com/labstack/echo/v4"
	echomw "github.com/labstack/echo/v4/middleware"
	echoSwagger "github.com/swaggo/echo-swagger"

	"new_project/internal/core/config"
	"new_project/internal/core/container"
	"new_project/internal/core/middleware"
	"new_project/internal/core/utils"
)

// APIPrefix is the prefix of every API route.
const APIPrefix = "/api/v1"

// RouterOptions chooses the global middleware. Production uses ProductionRouterOptions; the test
// harness starts with none and adds what a test needs, so both mount the same routes.
type RouterOptions struct {
	RequestLog bool // one log line per request
	CORS       bool // the CORS rules of CORS_ALLOW_ORIGINS
	RateLimit  bool // the global rate limiter
	Health     bool // GET /health
	// RateLimitOptions adjust the global limiter (tests: a fixed clock).
	RateLimitOptions []middleware.RateLimiterOption
}

// ProductionRouterOptions turns every global middleware on.
func ProductionRouterOptions() RouterOptions {
	return RouterOptions{RequestLog: true, CORS: true, RateLimit: true, Health: true}
}

// RouteHook mounts the routes of one optional module. Each module's routes_<module>.go file
// registers its hook in init, so removing the module removes that file and nothing else.
type RouteHook func(e *echo.Echo, api *echo.Group, c *container.Container)

var (
	routeHooks []RouteHook
	// tokenValidator returns the access-token validator of the global rate limiter (set by the
	// auth module's route file); nil counts every request per IP.
	tokenValidator func(c *container.Container) middleware.AccessTokenValidator
	// exemptPaths return the exact paths the global rate limiter skips (set by module route files).
	exemptPaths []func(c *container.Container) []string
)

func registerRoutes(h RouteHook) { routeHooks = append(routeHooks, h) }

// NewRouter builds the echo instance of the HTTP API: the validator, the error handler, the IP
// extractor, the global middleware chosen by opts and every route.
func NewRouter(c *container.Container, opts RouterOptions) *echo.Echo {
	e := echo.New()
	e.HideBanner = true
	e.HidePort = true
	// X-Real-IP is trusted only from loopback and private peers (the TLS proxy in front of the
	// app); from any other peer the connection address is used, so a client cannot choose its
	// rate-limit bucket. The app port must never be reachable directly from the internet.
	e.IPExtractor = echo.ExtractIPFromRealIPHeader(echo.TrustLinkLocal(false))
	e.Validator = NewCustomValidator()
	e.HTTPErrorHandler = CustomHTTPErrorHandler

	// The request id first, so every later line, the recover's 500 included, carries it.
	e.Use(middleware.RequestID())
	e.Use(echomw.Recover())
	if opts.RequestLog {
		e.Use(RequestLogger())
	}
	if opts.CORS {
		e.Use(CORSMiddleware(c.Config.CORS.AllowOrigins))
	}
	e.Use(echomw.BodyLimit(c.Config.Server.MaxBodySize))
	e.Use(echomw.Secure())
	if opts.RateLimit {
		var tokens middleware.AccessTokenValidator
		if tokenValidator != nil {
			tokens = tokenValidator(c)
		}
		var exempt []string
		for _, paths := range exemptPaths {
			exempt = append(exempt, paths(c)...)
		}
		limiterOpts := append([]middleware.RateLimiterOption{middleware.WithExemptPaths(exempt...)}, opts.RateLimitOptions...)
		limiter := middleware.NewGlobalRateLimiter(c.Config.Server.RateLimit, tokens, limiterOpts...)
		e.Use(limiter.Middleware())
	}

	if opts.Health {
		e.GET("/health", middleware.HealthHandler(c.DB))
	}
	if c.Config.DevEndpointsEnabled() {
		// Per-route middleware, never a group with middleware: echo gives such a group a catch-all
		// not-found route behind the same middleware (an unknown path would answer 401).
		e.GET("/swagger/*", echoSwagger.EchoWrapHandler(echoSwagger.PersistAuthorization(true)),
			middleware.BasicAuth(c.Config.Dev.BasicAuthUser, c.Config.Dev.BasicAuthPassword))
	}
	api := e.Group(APIPrefix)
	for _, hook := range routeHooks {
		hook(e, api, c)
	}
	// An unknown path is echo's 404 and a wrong method its 405, both written as JSON by the error
	// handler. No catch-all route: it would also swallow the 405.
	return e
}

// CORSMiddleware is THE CORS configuration of the API (production and the test harness). A
// browser may read Retry-After cross-origin. Production validation refuses "*" in the origins.
func CORSMiddleware(allowOrigins []string) echo.MiddlewareFunc {
	return echomw.CORSWithConfig(echomw.CORSConfig{
		AllowOrigins:     allowOrigins,
		AllowHeaders:     []string{echo.HeaderOrigin, echo.HeaderContentType, echo.HeaderAccept, echo.HeaderAuthorization},
		ExposeHeaders:    []string{utils.HeaderRetryAfter, middleware.HeaderRequestID},
		AllowCredentials: true,
	})
}

// ConfigureHTTPServer sets the HTTP server timeouts: without them a slow client holds a
// connection forever (slow headers, an endless body, an idle keep-alive).
func ConfigureHTTPServer(srv *http.Server, cfg config.HTTPTimeoutsConfig) {
	srv.ReadHeaderTimeout = time.Duration(cfg.ReadHeaderTimeoutSeconds) * time.Second
	srv.ReadTimeout = time.Duration(cfg.ReadTimeoutSeconds) * time.Second
	srv.WriteTimeout = time.Duration(cfg.WriteTimeoutSeconds) * time.Second
	srv.IdleTimeout = time.Duration(cfg.IdleTimeoutSeconds) * time.Second
}
