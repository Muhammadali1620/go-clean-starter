package server

import (
	"log"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"

	coremw "new_project/internal/core/middleware"
)

// RequestLogger writes one standard-log line per request (method, path, status, latency, request id).
// The path never carries the query string (a one-time ticket, a token or a search term would land in
// the log). It hands a handler's error to the error handler first (HandleError), so the line shows the
// status really written; the error handler then ignores the committed response.
func RequestLogger() echo.MiddlewareFunc {
	return middleware.RequestLoggerWithConfig(middleware.RequestLoggerConfig{
		LogStatus:   true,
		LogURIPath:  true,
		LogMethod:   true,
		LogLatency:  true,
		HandleError: true,
		LogValuesFunc: func(c echo.Context, v middleware.RequestLoggerValues) error {
			log.Printf("request %s %s %d %s request_id=%s", v.Method, v.URIPath, v.Status, v.Latency, coremw.RequestIDOf(c))
			return nil
		},
	})
}
