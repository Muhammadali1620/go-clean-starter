package server_test

import (
	"net/http"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/dto"
	"new_project/internal/models"
	"new_project/tests/internal/testutil"
)

func errorBody(t *testing.T, r *testutil.Response) dto.ErrorResponse {
	t.Helper()
	var body dto.ErrorResponse
	r.JSON(t, &body)
	assert.False(t, body.Success)
	return body
}

// Unknown paths and methods are JSON errors with their own codes; an oversized body is a 413.
func TestRouter_NotFoundMethodAndBodyLimit(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t, testutil.WithConfig(func(cfg *config.Config) { cfg.Server.MaxBodySize = "1K" }))
	srv := testutil.NewHTTPServer(t, app, testutil.WithHealthRoute())

	resp := srv.Do(t, http.MethodGet, "/api/v1/no-such-route", "", nil)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, string(models.ErrCodeNotFound), errorBody(t, resp).Code)

	resp = srv.Do(t, http.MethodGet, "/no-such-page", "", nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "never a basic-auth challenge or an HTML page")

	resp = srv.Do(t, http.MethodDelete, "/health", "", nil)
	require.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
	assert.Equal(t, string(models.ErrCodeMethodNotAllowed), errorBody(t, resp).Code)

	resp = srv.DoRaw(t, http.MethodPost, "/health", "", echo.MIMEApplicationJSON, make([]byte, 4096))
	require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, "the body limit answers before routing")
	assert.Equal(t, string(models.ErrCodePayloadTooLarge), errorBody(t, resp).Code)
}
