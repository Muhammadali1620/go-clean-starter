package server_test

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/dto"
	"new_project/internal/models"
	"new_project/internal/modules/auth"
	"new_project/internal/modules/media"
	"new_project/tests/internal/testutil"
)

func pngBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func uploadApp(t *testing.T) (*testutil.App, *testutil.HTTPServer, string) {
	t.Helper()
	dir := t.TempDir()
	app := testutil.NewApp(t, testutil.WithConfig(func(cfg *config.Config) { cfg.UploadDir = dir }))
	return app, testutil.NewHTTPServer(t, app), dir
}

// An image upload is stored under its detected type and served back with nosniff.
func TestMediaUpload_StoresAndServesWithNoSniff(t *testing.T) {
	t.Parallel()
	app, srv, dir := uploadApp(t)
	user := testutil.CreateUser(t, app.DB, auth.RoleUser)
	content := pngBytes(t)

	resp := srv.DoMultipart(t, "/api/v1/media/upload", app.Token(t, user), map[string]string{"folder": "avatars"}, "file", "x.txt", content)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	var body dto.BaseResponse[media.UploadResponse]
	resp.JSON(t, &body)
	require.True(t, strings.HasPrefix(body.Data.URL, "/uploads/avatars/"), body.Data.URL)
	assert.True(t, strings.HasSuffix(body.Data.URL, ".png"), "the extension comes from the detected type, not the client's name")

	stored, err := os.ReadFile(filepath.Join(dir, strings.TrimPrefix(body.Data.URL, "/uploads/")))
	require.NoError(t, err)
	assert.Equal(t, content, stored)

	served := srv.Do(t, http.MethodGet, body.Data.URL, "", nil)
	require.Equal(t, http.StatusOK, served.StatusCode)
	assert.Equal(t, "nosniff", served.Header.Get(echo.HeaderXContentTypeOptions))
	assert.Equal(t, content, served.Body)
}

func TestMediaUpload_Refusals(t *testing.T) {
	t.Parallel()
	app, srv, _ := uploadApp(t)
	user := testutil.CreateUser(t, app.DB, auth.RoleUser)
	token := app.Token(t, user)
	cases := []struct {
		name   string
		token  string
		fields map[string]string
		file   []byte
		status int
		code   models.ErrorCode
	}{
		{"no token", "", nil, pngBytes(t), http.StatusUnauthorized, models.ErrCodeUnauthorized},
		{"html disguised as png", token, nil, []byte("<html><script>alert(1)</script></html>"), http.StatusBadRequest, models.ErrCodeInvalidInput},
		{"unknown folder", token, map[string]string{"folder": "../etc"}, pngBytes(t), http.StatusBadRequest, models.ErrCodeInvalidInput},
		{"empty file", token, nil, []byte{}, http.StatusBadRequest, models.ErrCodeInvalidInput},
		{"too large", token, nil, append(pngBytes(t), make([]byte, media.MaxUploadBytes)...), http.StatusBadRequest, models.ErrCodeInvalidInput},
	}
	for _, tc := range cases {
		resp := srv.DoMultipart(t, "/api/v1/media/upload", tc.token, tc.fields, "file", "a.png", tc.file)
		require.Equal(t, tc.status, resp.StatusCode, "%s: %s", tc.name, resp.Body)
		assert.Equal(t, string(tc.code), errorBody(t, resp).Code, tc.name)
	}
	other := testutil.CreateUser(t, app.DB, auth.RoleUser) // a fresh upload budget
	resp := srv.DoMultipart(t, "/api/v1/media/upload", app.Token(t, other), nil, "", "", nil)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "no file field")
}

// Uploads are limited per user: past the burst a 429 with Retry-After; another user is not
// affected.
func TestMediaUpload_PerUserLimit(t *testing.T) {
	t.Parallel()
	app, srv, _ := uploadApp(t)
	a := testutil.CreateUser(t, app.DB, auth.RoleUser)
	b := testutil.CreateUser(t, app.DB, auth.RoleUser)
	content := pngBytes(t)
	var last *testutil.Response
	for i := 0; i < 10; i++ {
		last = srv.DoMultipart(t, "/api/v1/media/upload", app.Token(t, a), nil, "file", "a.png", content)
		if last.StatusCode == http.StatusTooManyRequests {
			break
		}
		require.Equal(t, http.StatusOK, last.StatusCode, string(last.Body))
	}
	require.Equal(t, http.StatusTooManyRequests, last.StatusCode, "the burst is bounded")
	assert.NotEmpty(t, last.Header.Get("Retry-After"))
	assert.Equal(t, string(models.ErrCodeTooManyRequests), errorBody(t, last).Code)
	assert.Equal(t, http.StatusOK, srv.DoMultipart(t, "/api/v1/media/upload", app.Token(t, b), nil, "file", "a.png", content).StatusCode)
}
