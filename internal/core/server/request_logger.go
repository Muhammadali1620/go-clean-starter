package server

import (
	"log"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
)

// RequestLogger writes one standard-log line per request (method, uri, status, latency). It hands
// a handler's error to the error handler first (HandleError), so the line shows the status really
// written; the error handler then ignores the committed response.
func RequestLogger() echo.MiddlewareFunc {
	return middleware.RequestLoggerWithConfig(middleware.RequestLoggerConfig{
		LogStatus:   true,
		LogURI:      true,
		LogMethod:   true,
		LogLatency:  true,
		HandleError: true,
		LogValuesFunc: func(_ echo.Context, v middleware.RequestLoggerValues) error {
			log.Printf("request %s %s %d %s", v.Method, v.URI, v.Status, v.Latency)
			return nil
		},
	})
}
