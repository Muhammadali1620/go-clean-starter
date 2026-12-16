package middleware

import "github.com/labstack/echo/v4"

// NoSniff sets X-Content-Type-Options: nosniff on every answer (the /uploads files): a browser
// keeps the content type of the file's extension and never sniffs an uploaded file as HTML or a
// script. It is set before the handler runs, so error answers carry it too.
func NoSniff() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.Response().Header().Set(echo.HeaderXContentTypeOptions, "nosniff")
			return next(c)
		}
	}
}

// NoStore sets Cache-Control: no-store: answers with personal data are never cached by a browser
// or a proxy.
func NoStore() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
			return next(c)
		}
	}
}
