package testutil

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"

	"new_project/internal/core/middleware"
	"new_project/internal/core/server"
)

// HTTPServer is the production router (server.NewRouter) served by httptest.
type HTTPServer struct {
	*httptest.Server
	Echo *echo.Echo
}

// HTTPServerOption chooses global middleware for NewHTTPServer.
type HTTPServerOption func(*server.RouterOptions)

// WithGlobalRateLimiter mounts the production global rate limiter (opts: a fixed clock, a key cap).
func WithGlobalRateLimiter(opts ...middleware.RateLimiterOption) HTTPServerOption {
	return func(o *server.RouterOptions) {
		o.RateLimit = true
		o.RateLimitOptions = append(o.RateLimitOptions, opts...)
	}
}

// WithHealthRoute mounts /health.
func WithHealthRoute() HTTPServerOption {
	return func(o *server.RouterOptions) { o.Health = true }
}

// WithCORS mounts the production CORS middleware (origins: TestCORSOrigins).
func WithCORS() HTTPServerOption {
	return func(o *server.RouterOptions) { o.CORS = true }
}

// WithProductionMiddleware mounts every global middleware production mounts.
func WithProductionMiddleware() HTTPServerOption {
	return func(o *server.RouterOptions) { *o = server.ProductionRouterOptions() }
}

// NewHTTPServer serves the production router for app. The global middleware (request log, CORS,
// rate limiter, /health) is off unless an option asks; route-level middleware is always on.
func NewHTTPServer(t testing.TB, app *App, opts ...HTTPServerOption) *HTTPServer {
	t.Helper()
	var ro server.RouterOptions
	for _, opt := range opts {
		opt(&ro)
	}
	e := server.NewRouter(app.Container, ro)
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	return &HTTPServer{Server: srv, Echo: e}
}

// Response is a completed HTTP exchange with the body already read.
type Response struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// JSON decodes the body into v and fails the test on error.
func (r *Response) JSON(t testing.TB, v any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, v); err != nil {
		t.Fatalf("testutil: failed to decode response body %q: %v", string(r.Body), err)
	}
}

// Do sends a request. token may be empty (no Authorization header); body, when not nil, is sent
// as JSON.
func (s *HTTPServer) Do(t testing.TB, method, path, token string, body any) *Response {
	t.Helper()
	return s.DoWithHeaders(t, method, path, token, nil, body)
}

// DoWithHeaders is Do with extra request headers.
func (s *HTTPServer) DoWithHeaders(t testing.TB, method, path, token string, headers map[string]string, body any) *Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("testutil: failed to encode request body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, s.URL+path, reader)
	if err != nil {
		t.Fatalf("testutil: failed to build request: %v", err)
	}
	if body != nil {
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	}
	return s.send(t, req, token, headers)
}

// DoRaw sends body bytes as is with the given content type.
func (s *HTTPServer) DoRaw(t testing.TB, method, path, token, contentType string, body []byte) *Response {
	t.Helper()
	req, err := http.NewRequest(method, s.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("testutil: failed to build request: %v", err)
	}
	req.Header.Set(echo.HeaderContentType, contentType)
	return s.send(t, req, token, nil)
}

// DoMultipart sends a multipart form with fields and one file (fileField, fileName, content).
func (s *HTTPServer) DoMultipart(t testing.TB, path, token string, fields map[string]string, fileField, fileName string, content []byte) *Response {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatalf("testutil: multipart field: %v", err)
		}
	}
	if fileField != "" {
		fw, err := w.CreateFormFile(fileField, fileName)
		if err != nil {
			t.Fatalf("testutil: multipart file: %v", err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatalf("testutil: multipart file: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("testutil: multipart close: %v", err)
	}
	return s.DoRaw(t, http.MethodPost, path, token, w.FormDataContentType(), buf.Bytes())
}

func (s *HTTPServer) send(t testing.TB, req *http.Request, token string, headers map[string]string) *Response {
	t.Helper()
	resp, err := s.sendErr(req, token, headers)
	if err != nil {
		t.Fatalf("testutil: %v", err)
	}
	return resp
}

func (s *HTTPServer) sendErr(req *http.Request, token string, headers map[string]string) (*Response, error) {
	if token != "" {
		req.Header.Set(echo.HeaderAuthorization, "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := s.Client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s failed: %w", req.Method, req.URL.Path, err)
	}
	defer resp.Body.Close() //nolint:errcheck // the body is fully read below
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	return &Response{StatusCode: resp.StatusCode, Header: resp.Header, Body: raw}, nil
}

// TryDo is DoWithHeaders for a goroutine: it returns its failures instead of failing the test (a
// goroutine never calls t.Fatal; it reports back).
func (s *HTTPServer) TryDo(method, path, token string, headers map[string]string, body any) (*Response, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode request body: %w", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, s.URL+path, reader)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if body != nil {
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	}
	return s.sendErr(req, token, headers)
}
