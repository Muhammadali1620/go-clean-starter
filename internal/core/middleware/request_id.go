package middleware

import (
	"context"
	"crypto/rand"
	"regexp"

	"github.com/labstack/echo/v4"
)

// HeaderRequestID carries a request's id, in the request (the client's or the proxy's) and in every
// response.
const HeaderRequestID = "X-Request-ID"

// requestIDPattern is an incoming id that is kept: 8 to 64 characters of letters, digits, _ and -. Any
// other value (missing, too short or long, another character) is replaced, so a client can never put
// text of its choice into a log line or an alert.
var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// requestIDContextKey is where RequestID stores the id on the echo context.
const requestIDContextKey = "request.id"

type requestIDCtxKey struct{}

// RequestID gives every request an id: a valid incoming X-Request-ID is kept, otherwise a new random
// one (26 characters, crypto/rand). The id is set on the response header, the echo context
// (RequestIDOf) and the request's context (RequestIDFromContext), and every error log line and error
// alert names it.
func RequestID() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			req := c.Request()
			id := req.Header.Get(HeaderRequestID)
			if !requestIDPattern.MatchString(id) {
				id = rand.Text()
			}
			c.Set(requestIDContextKey, id)
			c.Response().Header().Set(HeaderRequestID, id)
			c.SetRequest(req.WithContext(context.WithValue(req.Context(), requestIDCtxKey{}, id)))
			return next(c)
		}
	}
}

// RequestIDOf returns the request's id ("" before RequestID ran).
func RequestIDOf(c echo.Context) string {
	id, _ := c.Get(requestIDContextKey).(string)
	return id
}

// RequestIDFromContext returns the id of the request ctx belongs to ("" outside a request).
func RequestIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(requestIDCtxKey{}).(string)
	return id
}
