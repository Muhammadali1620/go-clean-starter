package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	echomw "github.com/labstack/echo/v4/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/core/middleware"
	"new_project/internal/core/server"
	"new_project/internal/dto"
	"new_project/internal/models"
	"new_project/internal/modules/auth"
	"new_project/internal/modules/media"
	"new_project/tests/internal/testutil"
)

const (
	uploadPath = "/api/v1/media/upload"
	// uploadBound bounds every wait for a fact (generous: a loaded machine).
	uploadBound = 60 * time.Second
	noFile      = "field 'file' is required"
)

// uploadForm is a multipart body with one file, and its content type.
func uploadForm(t *testing.T, content []byte) (body []byte, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fw, err := w.CreateFormFile("file", "a.png")
	require.NoError(t, err)
	_, err = fw.Write(content)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes(), w.FormDataContentType()
}

// spyBody records whether anything read the body; its length is unknown, so the request is chunked.
type spyBody struct {
	r    io.Reader
	read atomic.Bool
}

func (b *spyBody) Read(p []byte) (int, error) {
	b.read.Store(true)
	return b.r.Read(p)
}

func uploadRequest(body io.Reader, contentType string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, uploadPath, body)
	req.Header.Set(echo.HeaderContentType, contentType)
	return req
}

// limitedEcho serves handler behind LimitUploads and the global middleware that matters to it: RequestID
// replaces the request, Recover catches a panic, BodyLimit cuts the body.
func limitedEcho(places int, wait time.Duration, handler echo.HandlerFunc) *echo.Echo {
	e := echo.New()
	e.HTTPErrorHandler = server.CustomHTTPErrorHandler
	e.Use(middleware.RequestID(), echomw.Recover(), echomw.BodyLimit("4M"))
	e.POST(uploadPath, handler, media.LimitUploads(places, wait))
	return e
}

func serve(e *echo.Echo, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

// serveAsync serves req in a goroutine; the answer arrives on the channel.
func serveAsync(e *echo.Echo, req *http.Request) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- serve(e, req) }()
	return done
}

// within receives from ch, or fails the test after uploadBound.
func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(uploadBound):
		t.Fatalf("no %s within %s", what, uploadBound)
		panic("unreachable")
	}
}

func recordedError(t *testing.T, rec *httptest.ResponseRecorder) dto.ErrorResponse {
	t.Helper()
	var body dto.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	return body
}

// blockingService holds every upload until release gives it a turn, and records how many ran at once.
type blockingService struct {
	entered chan struct{}
	release chan struct{}
	running atomic.Int64
	most    atomic.Int64
}

func (s *blockingService) Upload(context.Context, media.UploadInput) (string, error) {
	n := s.running.Add(1)
	defer s.running.Add(-1)
	for old := s.most.Load(); n > old && !s.most.CompareAndSwap(old, n); old = s.most.Load() {
	}
	s.entered <- struct{}{}
	<-s.release
	return "/uploads/misc/x.png", nil
}

// On the real route 8 uploads of different users hold the places; the 9th gets in when one is freed.
func TestUploadLimit_NinthWaitsAndPasses(t *testing.T) {
	t.Parallel()
	require.Equal(t, 8, media.MaxConcurrentUploads)
	app := testutil.NewApp(t)
	const uploads = media.MaxConcurrentUploads + 1
	svc := &blockingService{entered: make(chan struct{}, uploads), release: make(chan struct{}, uploads)}
	app.Container.Media.Handler = media.NewHandler(svc)
	e := testutil.NewHTTPServer(t, app).Echo
	t.Cleanup(func() { close(svc.release) }) // a failed test leaves no upload blocked
	body, contentType := uploadForm(t, pngBytes(t))

	answers := make(chan *httptest.ResponseRecorder, uploads)
	start := func() {
		req := uploadRequest(bytes.NewReader(body), contentType)
		req.Header.Set(echo.HeaderAuthorization, "Bearer "+app.Token(t, testutil.CreateUser(t, app.DB, auth.RoleUser)))
		go func() { answers <- serve(e, req) }()
	}
	for range media.MaxConcurrentUploads {
		start()
	}
	for range media.MaxConcurrentUploads {
		within(t, svc.entered, "upload in the service")
	}
	start()
	svc.release <- struct{}{}
	within(t, svc.entered, "ninth upload in the service")
	for range media.MaxConcurrentUploads {
		svc.release <- struct{}{}
	}
	for range uploads {
		rec := within(t, answers, "answer")
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	assert.EqualValues(t, media.MaxConcurrentUploads, svc.most.Load(), "never more than the places at once")
}

// holdPlaces fills every place of e with an upload blocked in its handler (which signals entered).
func holdPlaces(t *testing.T, e *echo.Echo, places int, entered <-chan struct{}) []<-chan *httptest.ResponseRecorder {
	t.Helper()
	body, contentType := uploadForm(t, pngBytes(t))
	var held []<-chan *httptest.ResponseRecorder
	for range places {
		held = append(held, serveAsync(e, uploadRequest(bytes.NewReader(body), contentType)))
	}
	for range places {
		within(t, entered, "upload in the handler")
	}
	return held
}

// firstBlock returns a handler whose first n calls signal entered and wait for release; later calls
// answer at once.
func firstBlock(n int64) (h echo.HandlerFunc, entered, release chan struct{}) {
	entered, release = make(chan struct{}, n), make(chan struct{})
	var calls atomic.Int64
	return func(c echo.Context) error {
		if calls.Add(1) <= n {
			entered <- struct{}{}
			<-release
		}
		return c.NoContent(http.StatusOK)
	}, entered, release
}

// With no place freed the next upload is a 503 with Retry-After, and its body is never read; once the
// places are free, uploads pass again.
func TestUploadLimit_FullIs503WithRetryAfter(t *testing.T) {
	t.Parallel()
	handler, entered, release := firstBlock(media.MaxConcurrentUploads)
	e := limitedEcho(media.MaxConcurrentUploads, 1500*time.Millisecond, handler)
	held := holdPlaces(t, e, media.MaxConcurrentUploads, entered)

	form, contentType := uploadForm(t, pngBytes(t))
	body := &spyBody{r: bytes.NewReader(form)}
	rec := serve(e, uploadRequest(body, contentType))
	close(release)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Equal(t, "2", rec.Header().Get("Retry-After"), "the wait, rounded up to whole seconds")
	assert.Equal(t, string(models.ErrCodeServiceUnavailable), recordedError(t, rec).Code)
	assert.False(t, body.read.Load(), "the body of a refused upload is not read")

	for _, h := range held {
		assert.Equal(t, http.StatusOK, within(t, h, "answer of a held upload").Code)
	}
	assert.Equal(t, http.StatusOK, serve(e, uploadRequest(bytes.NewReader(form), contentType)).Code)
}

// A cancelled request stops waiting (the wait here is an hour), reads nothing and takes no place.
func TestUploadLimit_CancelledWaiterLeaves(t *testing.T) {
	t.Parallel()
	handler, entered, release := firstBlock(1)
	e := limitedEcho(1, time.Hour, handler)
	held := holdPlaces(t, e, 1, entered)

	form, contentType := uploadForm(t, pngBytes(t))
	body := &spyBody{r: bytes.NewReader(form)}
	ctx, cancel := context.WithCancel(context.Background())
	waiter := serveAsync(e, uploadRequest(body, contentType).WithContext(ctx))
	cancel()
	rec := within(t, waiter, "answer of the cancelled upload")
	close(release)
	assert.Equal(t, echomw.StatusCodeContextCanceled, rec.Code, "not a 5xx: no error log, no alert")
	assert.False(t, body.read.Load())

	assert.Equal(t, http.StatusOK, within(t, held[0], "answer of the held upload").Code)
	next := serveAsync(e, uploadRequest(bytes.NewReader(form), contentType))
	assert.Equal(t, http.StatusOK, within(t, next, "answer of the next upload").Code)
}

// The only place comes back after a panic, a refusal, a body over the limit and a broken form.
func TestUploadLimit_PlaceReturnedAfterPanicRefusalAnd413(t *testing.T) {
	t.Parallel()
	good, contentType := uploadForm(t, pngBytes(t))
	big, bigType := uploadForm(t, make([]byte, 5<<20))
	var outcome func(c echo.Context) error
	ok := func(c echo.Context) error { return c.NoContent(http.StatusOK) }
	refuse := func(echo.Context) error {
		return models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput, "refused")
	}
	e := limitedEcho(1, 100*time.Millisecond, func(c echo.Context) error { return outcome(c) })
	for _, tc := range []struct {
		name        string
		outcome     func(c echo.Context) error
		body        []byte
		contentType string
		status      int
	}{
		{"panic", func(echo.Context) error { panic("upload handler") }, good, contentType, http.StatusInternalServerError},
		{"refusal", refuse, good, contentType, http.StatusBadRequest},
		{"chunked body over the limit", ok, big, bigType, http.StatusRequestEntityTooLarge},
		{"broken form", refuse, good[:len(good)/2], contentType, http.StatusBadRequest},
	} {
		outcome = tc.outcome
		rec := serve(e, uploadRequest(&spyBody{r: bytes.NewReader(tc.body)}, tc.contentType))
		require.Equal(t, tc.status, rec.Code, "%s: %s", tc.name, rec.Body)
		outcome = ok
		rec = serve(e, uploadRequest(bytes.NewReader(good), contentType))
		require.Equal(t, http.StatusOK, rec.Code, "the place is free after: %s", tc.name)
	}
}

// A file above 1 MiB is on disk while the handler runs, a smaller one is not; the temporary folder is
// empty afterwards, whatever the handler did. Not parallel: it owns TMPDIR.
func TestUploadLimit_LargeFileOnDiskThenRemoved(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	files := func() int {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		return len(entries)
	}
	small, smallType := uploadForm(t, make([]byte, 1<<20))
	large, largeType := uploadForm(t, make([]byte, 1<<20+1))
	var after func(c echo.Context) error
	during, size := -1, int64(0)
	e := limitedEcho(1, time.Second, func(c echo.Context) error {
		header, err := c.FormFile("file")
		if err != nil {
			return err
		}
		during, size = files(), header.Size
		c.SetRequest(c.Request().WithContext(context.Background())) // as any later middleware may
		return after(c)
	})
	for _, tc := range []struct {
		name        string
		body        []byte
		contentType string
		after       func(c echo.Context) error
		status      int
		onDisk      int
		size        int64
	}{
		{"exactly 1 MiB", small, smallType, func(c echo.Context) error { return c.NoContent(http.StatusOK) }, http.StatusOK, 0, 1 << 20},
		{"success", large, largeType, func(c echo.Context) error { return c.NoContent(http.StatusOK) }, http.StatusOK, 1, 1<<20 + 1},
		{"error", large, largeType, func(echo.Context) error { return errors.New("store failed") }, http.StatusInternalServerError, 1, 1<<20 + 1},
		{"panic", large, largeType, func(echo.Context) error { panic("store") }, http.StatusInternalServerError, 1, 1<<20 + 1},
	} {
		after, during, size = tc.after, -1, 0
		rec := serve(e, uploadRequest(bytes.NewReader(tc.body), tc.contentType))
		require.Equal(t, tc.status, rec.Code, "%s: %s", tc.name, rec.Body)
		assert.Equal(t, tc.onDisk, during, "%s: temporary files during the handler", tc.name)
		assert.Equal(t, tc.size, size, tc.name)
		assert.Zero(t, files(), "%s: temporary files afterwards", tc.name)
	}

	// Cut after the temporary file was started: nothing is left either.
	over, overType := uploadForm(t, make([]byte, 5<<20))
	rec := serve(e, uploadRequest(&spyBody{r: bytes.NewReader(over)}, overType))
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
	assert.Zero(t, files(), "temporary files after a body over the limit")
}

// A temporary file that cannot be written is the server's fault (500), never "no file" (400). Not
// parallel: it owns TMPDIR.
func TestUploadLimit_UnwritableTempFolderIs500(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir()+"/missing")
	e := limitedEcho(1, time.Second, func(c echo.Context) error { return c.NoContent(http.StatusOK) })
	large, contentType := uploadForm(t, make([]byte, 2<<20))
	rec := serve(e, uploadRequest(bytes.NewReader(large), contentType))
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "missing", "the answer never names a server path")
}

// The answers of the real route when the form cannot be parsed. Only the chunked body over the limit
// differs from a route without LimitUploads (there it was a 400).
func TestUploadLimit_AnswersAfterFailedParse(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t, testutil.WithConfig(func(cfg *config.Config) {
		cfg.UploadDir = t.TempDir()
		cfg.Server.MaxBodySize = "2M"
	}))
	e := testutil.NewHTTPServer(t, app).Echo
	good, contentType := uploadForm(t, pngBytes(t))
	big, bigType := uploadForm(t, make([]byte, 3<<20))
	const badFolder = "field 'folder' must be one of [misc avatars]"
	for _, tc := range []struct {
		name        string
		query       string
		contentType string
		body        io.Reader
		status      int
		code        models.ErrorCode
		message     string
	}{
		{"over the limit by its length", "", bigType, bytes.NewReader(big), http.StatusRequestEntityTooLarge, models.ErrCodePayloadTooLarge, ""},
		{"over the limit, chunked", "", bigType, &spyBody{r: bytes.NewReader(big)}, http.StatusRequestEntityTooLarge, models.ErrCodePayloadTooLarge, ""},
		{"JSON", "", echo.MIMEApplicationJSON, strings.NewReader("{}"), http.StatusBadRequest, models.ErrCodeInvalidInput, noFile},
		{"no content type", "", "", bytes.NewReader(good), http.StatusBadRequest, models.ErrCodeInvalidInput, noFile},
		{"no boundary", "", echo.MIMEMultipartForm, bytes.NewReader(good), http.StatusBadRequest, models.ErrCodeInvalidInput, noFile},
		{"cut body", "", contentType, bytes.NewReader(good[:len(good)/2]), http.StatusBadRequest, models.ErrCodeInvalidInput, noFile},
		{"empty body", "", contentType, http.NoBody, http.StatusBadRequest, models.ErrCodeInvalidInput, noFile},
		{"cut body, unknown folder in the query", "?folder=etc", contentType, bytes.NewReader(good[:len(good)/2]), http.StatusBadRequest, models.ErrCodeInvalidInput, badFolder},
		{"urlencoded, unknown folder", "", echo.MIMEApplicationForm, strings.NewReader("folder=etc"), http.StatusBadRequest, models.ErrCodeInvalidInput, badFolder},
		{"malformed query, good form", "?x=%zz", contentType, bytes.NewReader(good), http.StatusOK, "", ""},
	} {
		req := uploadRequest(tc.body, tc.contentType)
		req.URL.RawQuery = strings.TrimPrefix(tc.query, "?")
		// A new user per case: the per-user limit is not what is tested.
		req.Header.Set(echo.HeaderAuthorization, "Bearer "+app.Token(t, testutil.CreateUser(t, app.DB, auth.RoleUser)))
		rec := serve(e, req)
		if !assert.Equal(t, tc.status, rec.Code, "%s: %s", tc.name, rec.Body) || tc.status == http.StatusOK {
			continue
		}
		body := recordedError(t, rec)
		assert.Equal(t, string(tc.code), body.Code, tc.name)
		if tc.message != "" {
			assert.Equal(t, tc.message, body.Message, tc.name)
		}
	}
}
