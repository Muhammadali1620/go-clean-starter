package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/decimalx"
	"new_project/internal/core/server"
	"new_project/internal/core/utils"
	"new_project/internal/models"
	"new_project/tests/internal/testutil"
)

// probeRequest is a request DTO with every kind of limited number.
type probeRequest struct {
	Amount decimalx.Decimal  `json:"amount" validate:"money_pos"`
	Rate   *decimalx.Decimal `json:"rate" validate:"omitempty,dgte=0,dlte=100,cents"`
	Count  int               `json:"count" validate:"min=1,max=5"`
	Name   string            `json:"name" validate:"required,max=20"`
}

// bindServer is the production router plus a probe route bound through utils.BindAndValidate:
// the real validator, the real error handler.
func bindServer(t *testing.T) *testutil.HTTPServer {
	t.Helper()
	app := testutil.NewApp(t)
	e := server.NewRouter(app.Container, server.RouterOptions{})
	e.POST("/probe/bind", func(c echo.Context) error {
		var req probeRequest
		if err := utils.BindAndValidate(c, &req); err != nil {
			return err
		}
		return c.NoContent(http.StatusNoContent)
	})
	hs := httptest.NewServer(e)
	t.Cleanup(hs.Close)
	return &testutil.HTTPServer{Server: hs, Echo: e}
}

// Out-of-limits numbers are 400 naming the field (never a 500); an out-of-bounds decimal is the
// fixed 400 before any parse cost.
func TestBindAndValidate_LimitsAre400NamingTheField(t *testing.T) {
	t.Parallel()
	srv := bindServer(t)
	cases := []struct {
		body  string
		field string
	}{
		{`{"amount":"0","count":1,"name":"a"}`, "amount"},
		{`{"amount":"1.234","count":1,"name":"a"}`, "amount"},
		{`{"amount":"100000001","count":1,"name":"a"}`, "amount"},
		{`{"amount":"1","rate":"100.01","count":1,"name":"a"}`, "rate"},
		{`{"amount":"1","count":6,"name":"a"}`, "count"},
		{`{"amount":"1","count":1,"name":""}`, "name"},
		{`{"amount":"1","count":1,"name":"` + strings.Repeat("x", 21) + `"}`, "name"},
	}
	for _, tc := range cases {
		resp := srv.DoWithHeaders(t, http.MethodPost, "/probe/bind", "", nil, json.RawMessage(tc.body))
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, "%s: %s", tc.body, resp.Body)
		body := errorBody(t, resp)
		assert.Contains(t, body.Message, "'"+tc.field+"'", tc.body)
	}
	for _, huge := range []string{`1e30`, `"1e30"`, `1e-30`, `"` + strings.Repeat("9", 70) + `"`} {
		resp := srv.DoWithHeaders(t, http.MethodPost, "/probe/bind", "", nil, json.RawMessage(`{"amount":`+huge+`,"count":1,"name":"a"}`))
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, huge)
		body := errorBody(t, resp)
		assert.Equal(t, string(models.ErrCodeOutOfRange), body.Code, huge)
		assert.Equal(t, utils.NumberOutOfRangeMessage, body.Message, huge)
		assert.NotContains(t, string(resp.Body), "1e30", "the value is never echoed")
	}
	ok := srv.DoWithHeaders(t, http.MethodPost, "/probe/bind", "", nil, json.RawMessage(`{"amount":"12.50","rate":"7.5","count":5,"name":"ok"}`))
	assert.Equal(t, http.StatusNoContent, ok.StatusCode, string(ok.Body))
	bad := srv.DoRaw(t, http.MethodPost, "/probe/bind", "", echo.MIMEApplicationJSON, []byte(`{"amount":`))
	assert.Equal(t, http.StatusBadRequest, bad.StatusCode, "malformed JSON is a 400")
}
