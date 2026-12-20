package access_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"

	"new_project/internal/core/server"
	"new_project/internal/modules/access"
	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

// The role matrix of access.RequireRoles: no user 401, a role outside the list 403, a listed role
// and SUPER_ADMIN pass.
func TestRequireRoles_Matrix(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	e := server.NewRouter(app.Container, server.RouterOptions{})
	e.GET("/probe/admin-only", func(c echo.Context) error { return c.NoContent(http.StatusNoContent) },
		app.Container.Auth.Guard.RequireAuth(), access.RequireRoles(auth.RoleAdmin))
	e.GET("/probe/roles-without-auth", func(c echo.Context) error { return c.NoContent(http.StatusNoContent) },
		access.RequireRoles(auth.RoleAdmin))
	hs := httptest.NewServer(e)
	t.Cleanup(hs.Close)
	srv := &testutil.HTTPServer{Server: hs, Echo: e}

	cases := []struct {
		role auth.Role
		want int
	}{{auth.RoleUser, http.StatusForbidden}, {auth.RoleAdmin, http.StatusNoContent}, {auth.RoleSuperAdmin, http.StatusNoContent}}
	for _, tc := range cases {
		u := testutil.CreateUser(t, app.DB, tc.role)
		resp := srv.Do(t, http.MethodGet, "/probe/admin-only", app.Token(t, u), nil)
		assert.Equal(t, tc.want, resp.StatusCode, tc.role)
	}
	assert.Equal(t, http.StatusUnauthorized, srv.Do(t, http.MethodGet, "/probe/admin-only", "", nil).StatusCode)
	assert.Equal(t, http.StatusUnauthorized, srv.Do(t, http.MethodGet, "/probe/roles-without-auth", "", nil).StatusCode,
		"RequireRoles without an authenticated user is a 401, never a pass")
}
