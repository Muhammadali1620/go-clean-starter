package access_test

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/dto"
	"new_project/internal/models"
	"new_project/internal/modules/access"
	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

// grant inserts an active grant directly (fixtures never go through the production service).
func grant(t *testing.T, app *testutil.App, adminID int64, code access.PermissionCode) {
	t.Helper()
	_, err := app.DB.ExecContext(context.Background(), `INSERT INTO admin_permissions (admin_id, permission_id, is_active)
		SELECT ?, id, true FROM permissions WHERE code = ?`, adminID, code)
	require.NoError(t, err)
}

func activeCodes(t *testing.T, app *testutil.App, adminID int64) []string {
	t.Helper()
	var codes []string
	require.NoError(t, app.DB.NewRaw(`SELECT p.code FROM admin_permissions ap JOIN permissions p ON p.id = ap.permission_id
		WHERE ap.admin_id = ? AND ap.is_active ORDER BY p.code`, adminID).Scan(context.Background(), &codes))
	return codes
}

func roleOf(t *testing.T, app *testutil.App, userID int64) auth.Role {
	t.Helper()
	var role auth.Role
	require.NoError(t, app.DB.NewRaw("SELECT role FROM users WHERE id = ?", userID).Scan(context.Background(), &role))
	return role
}

// The role matrix of every admin route: anonymous 401; USER 403; an ADMIN without the code 403 and
// with it 200 on reads; every change SUPER_ADMIN only (an ADMIN with every grant still 403);
// SUPER_ADMIN passes everything.
func TestAccess_RoleMatrix(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	srv := testutil.NewHTTPServer(t, app)
	target := testutil.CreateUser(t, app.DB, auth.RoleAdmin)
	user := testutil.CreateUser(t, app.DB, auth.RoleUser)
	bareAdmin := testutil.CreateUser(t, app.DB, auth.RoleAdmin)
	readAdmin := testutil.CreateUser(t, app.DB, auth.RoleAdmin)
	grant(t, app, readAdmin.ID, access.PermPermissionRead)
	grant(t, app, readAdmin.ID, access.PermAdminPermissionRead)
	allAdmin := testutil.CreateUser(t, app.DB, auth.RoleAdmin)
	for _, code := range []access.PermissionCode{access.PermAdminPermissionCreate, access.PermAdminPermissionUpdate,
		access.PermAdminPermissionDelete, access.PermUserUpdate, access.PermPermissionRead, access.PermAdminPermissionRead} {
		grant(t, app, allAdmin.ID, code)
	}
	super := testutil.CreateUser(t, app.DB, auth.RoleSuperAdmin)
	testutil.CreateUser(t, app.DB, auth.RoleSuperAdmin) // so the role change below never hits the last-super-admin rule

	type route struct {
		method, path string
		body         any
	}
	userPath := "/api/v1/admin/users/" + itoa(target.ID)
	reads := []route{{http.MethodGet, "/api/v1/admin/permissions", nil}, {http.MethodGet, userPath + "/permissions", nil}}
	changes := []route{
		{http.MethodPut, userPath + "/permissions/" + string(access.PermUserRead), nil},
		{http.MethodDelete, userPath + "/permissions/" + string(access.PermUserRead), nil},
		{http.MethodPut, userPath + "/role", map[string]string{"role": string(auth.RoleAdmin)}},
	}
	tokens := map[string]string{
		"USER": app.Token(t, user), "ADMIN without": app.Token(t, bareAdmin), "ADMIN with reads": app.Token(t, readAdmin),
		"ADMIN with every grant": app.Token(t, allAdmin), "SUPER_ADMIN": app.Token(t, super),
	}
	want := func(actor string, isRead bool) int {
		switch {
		case actor == "SUPER_ADMIN":
			return http.StatusOK
		case isRead && (actor == "ADMIN with reads" || actor == "ADMIN with every grant"):
			return http.StatusOK
		default:
			return http.StatusForbidden
		}
	}
	for _, rs := range []struct {
		list   []route
		isRead bool
	}{{reads, true}, {changes, false}} {
		for _, r := range rs.list {
			resp := srv.Do(t, r.method, r.path, "", r.body)
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "anonymous %s %s", r.method, r.path)
			for actor, token := range tokens {
				resp := srv.Do(t, r.method, r.path, token, r.body)
				assert.Equal(t, want(actor, rs.isRead), resp.StatusCode, "%s %s %s: %s", actor, r.method, r.path, resp.Body)
			}
		}
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// CheckAccess: SUPER_ADMIN passes without a query; USER never passes; a database error is a 503 for
// an ADMIN, never a 403.
func TestCheckAccess_DBErrorIsError(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	ctx := context.Background()
	svc := app.Container.Access.Service
	admin := testutil.CreateUser(t, app.DB, auth.RoleAdmin)
	grant(t, app, admin.ID, access.PermUserRead)
	super := testutil.CreateUser(t, app.DB, auth.RoleSuperAdmin)
	user := testutil.CreateUser(t, app.DB, auth.RoleUser)

	require.NoError(t, svc.CheckAccess(ctx, admin, access.PermUserRead))
	err := svc.CheckAccess(ctx, admin, access.PermUserDelete)
	assert.True(t, models.IsErrorType(err, models.ErrorTypeForbidden), "%v", err)
	err = svc.CheckAccess(ctx, user, access.PermUserRead)
	assert.True(t, models.IsErrorType(err, models.ErrorTypeForbidden), "USER never passes: %v", err)
	err = svc.CheckAccess(ctx, nil, access.PermUserRead)
	assert.True(t, models.IsErrorType(err, models.ErrorTypeUnauthorized), "%v", err)

	_, err = app.DB.ExecContext(ctx, "ALTER TABLE admin_permissions RENAME TO admin_permissions_moved")
	require.NoError(t, err)
	err = svc.CheckAccess(ctx, admin, access.PermUserRead)
	require.Error(t, err)
	assert.True(t, models.IsErrorType(err, models.ErrorTypeServiceUnavailable), "a database error is a 503, never denied: %v", err)
	assert.NoError(t, svc.CheckAccess(ctx, super, access.PermUserRead), "SUPER_ADMIN needs no query")
}

// Grant and revoke: only to an active ADMIN, idempotent, unknown user or code 404; the list endpoints
// show the codes.
func TestAccess_GrantRevokeAndList(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	srv := testutil.NewHTTPServer(t, app)
	super := app.Token(t, testutil.CreateUser(t, app.DB, auth.RoleSuperAdmin))
	admin := testutil.CreateUser(t, app.DB, auth.RoleAdmin)
	inactiveAdmin := testutil.CreateUser(t, app.DB, auth.RoleAdmin, testutil.WithInactive())
	user := testutil.CreateUser(t, app.DB, auth.RoleUser)
	path := func(id int64, code access.PermissionCode) string {
		return "/api/v1/admin/users/" + itoa(id) + "/permissions/" + string(code)
	}

	for i := 0; i < 2; i++ {
		require.Equal(t, http.StatusOK, srv.Do(t, http.MethodPut, path(admin.ID, access.PermUserRead), super, nil).StatusCode, "grant %d", i)
	}
	assert.Equal(t, []string{string(access.PermUserRead)}, activeCodes(t, app, admin.ID), "a second grant changes nothing")
	assert.Equal(t, http.StatusBadRequest, srv.Do(t, http.MethodPut, path(user.ID, access.PermUserRead), super, nil).StatusCode)
	assert.Equal(t, http.StatusBadRequest, srv.Do(t, http.MethodPut, path(inactiveAdmin.ID, access.PermUserRead), super, nil).StatusCode)
	assert.Equal(t, http.StatusNotFound, srv.Do(t, http.MethodPut, path(admin.ID, "NO_SUCH_CODE"), super, nil).StatusCode)
	assert.Equal(t, http.StatusNotFound, srv.Do(t, http.MethodPut, path(999999, access.PermUserRead), super, nil).StatusCode)
	assert.Equal(t, http.StatusBadRequest, srv.Do(t, http.MethodPut, "/api/v1/admin/users/0/permissions/USER_READ", super, nil).StatusCode)

	resp := srv.Do(t, http.MethodGet, "/api/v1/admin/users/"+itoa(admin.ID)+"/permissions", super, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var mine dto.BaseResponse[access.AdminPermissionsResponse]
	resp.JSON(t, &mine)
	assert.Equal(t, []access.PermissionCode{access.PermUserRead}, mine.Data.Codes)

	resp = srv.Do(t, http.MethodGet, "/api/v1/admin/permissions", super, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var list dto.BaseResponse[[]access.PermissionResponse]
	resp.JSON(t, &list)
	require.NotEmpty(t, list.Data)
	for i := 1; i < len(list.Data); i++ {
		assert.Less(t, list.Data[i-1].Code, list.Data[i].Code, "sorted by code")
	}

	for i := 0; i < 2; i++ {
		require.Equal(t, http.StatusOK, srv.Do(t, http.MethodDelete, path(admin.ID, access.PermUserRead), super, nil).StatusCode, "revoke %d", i)
	}
	assert.Empty(t, activeCodes(t, app, admin.ID))
	require.Equal(t, http.StatusOK, srv.Do(t, http.MethodPut, path(admin.ID, access.PermUserRead), super, nil).StatusCode)
	assert.Equal(t, []string{string(access.PermUserRead)}, activeCodes(t, app, admin.ID), "a revoked grant comes back")
}

// Set role: a bad role is 400 naming the field; leaving ADMIN deactivates every grant (a promotion back
// starts empty); the role column alone changes; a deleted user is 404.
func TestAccessSetRole_LeavingAdminDeactivates(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	srv := testutil.NewHTTPServer(t, app)
	super := testutil.CreateUser(t, app.DB, auth.RoleSuperAdmin)
	token := app.Token(t, super)
	admin := testutil.CreateUser(t, app.DB, auth.RoleAdmin)
	grant(t, app, admin.ID, access.PermUserRead)
	grant(t, app, admin.ID, access.PermUserUpdate)
	rolePath := "/api/v1/admin/users/" + itoa(admin.ID) + "/role"

	resp := srv.Do(t, http.MethodPut, rolePath, token, map[string]string{"role": "OWNER"})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, string(resp.Body), "role")

	require.Equal(t, http.StatusOK, srv.Do(t, http.MethodPut, rolePath, token, map[string]string{"role": string(auth.RoleUser)}).StatusCode)
	assert.Equal(t, auth.RoleUser, roleOf(t, app, admin.ID))
	assert.Empty(t, activeCodes(t, app, admin.ID))
	var updatedBy int64
	require.NoError(t, app.DB.NewRaw("SELECT updated_by FROM users WHERE id = ?", admin.ID).Scan(context.Background(), &updatedBy))
	assert.Equal(t, super.ID, updatedBy)

	require.Equal(t, http.StatusOK, srv.Do(t, http.MethodPut, rolePath, token, map[string]string{"role": string(auth.RoleAdmin)}).StatusCode)
	assert.Empty(t, activeCodes(t, app, admin.ID), "a promotion back starts empty")

	require.NoError(t, app.Container.Auth.UserRepository.Delete(context.Background(), admin.ID, super.ID))
	assert.Equal(t, http.StatusNotFound, srv.Do(t, http.MethodPut, rolePath, token, map[string]string{"role": string(auth.RoleUser)}).StatusCode)
}

// The last active SUPER_ADMIN never loses the role; with another active one it may; an inactive super
// admin does not count.
func TestAccessSetRole_LastSuperAdminRefused(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	srv := testutil.NewHTTPServer(t, app)
	only := testutil.CreateUser(t, app.DB, auth.RoleSuperAdmin)
	testutil.CreateUser(t, app.DB, auth.RoleSuperAdmin, testutil.WithInactive())
	token := app.Token(t, only)
	path := "/api/v1/admin/users/" + itoa(only.ID) + "/role"

	resp := srv.Do(t, http.MethodPut, path, token, map[string]string{"role": string(auth.RoleAdmin)})
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(resp.Body))
	assert.Equal(t, auth.RoleSuperAdmin, roleOf(t, app, only.ID))

	second := testutil.CreateUser(t, app.DB, auth.RoleSuperAdmin)
	require.Equal(t, http.StatusOK, srv.Do(t, http.MethodPut, path, token, map[string]string{"role": string(auth.RoleAdmin)}).StatusCode)
	assert.Equal(t, auth.RoleAdmin, roleOf(t, app, only.ID))
	resp = srv.Do(t, http.MethodPut, "/api/v1/admin/users/"+itoa(second.ID)+"/role", app.Token(t, second), map[string]string{"role": string(auth.RoleUser)})
	assert.Equal(t, http.StatusConflict, resp.StatusCode, "now second is the last")
}

// The last two super admins are demoted at once, in two shapes: "cross" (each demotes the other) and
// "self" (each demotes itself). The super-admin lock decides them one at a time, so exactly one succeeds
// and one active SUPER_ADMIN remains. In "cross" the loser is refused 409 when its role check passed
// before the winner committed (the lock then finds it the last super admin) or 403 when the check, or
// the actor re-read under the lock, already saw it demoted. In "self" the loser is still a super admin,
// so only the last-super-admin rule refuses it: exactly 409.
func TestAccessSetRole_ConcurrentDemotionsKeepOneSuperAdmin(t *testing.T) {
	t.Parallel()
	for _, shape := range []string{"cross", "self"} {
		t.Run(shape, func(t *testing.T) {
			t.Parallel()
			app := testutil.NewApp(t)
			srv := testutil.NewHTTPServer(t, app)
			a := testutil.CreateUser(t, app.DB, auth.RoleSuperAdmin)
			b := testutil.CreateUser(t, app.DB, auth.RoleSuperAdmin)
			tokens := []string{app.Token(t, a), app.Token(t, b)}
			targets := []int64{b.ID, a.ID}
			refusals := []int{http.StatusConflict, http.StatusForbidden}
			if shape == "self" {
				targets = []int64{a.ID, b.ID}
				refusals = []int{http.StatusConflict}
			}
			codes := make([]int, 2)
			errs := testutil.RunConcurrently(2, func(i int) error {
				resp, err := srv.TryDo(http.MethodPut, "/api/v1/admin/users/"+itoa(targets[i])+"/role", tokens[i], nil,
					map[string]string{"role": string(auth.RoleUser)})
				if err != nil {
					return err
				}
				codes[i] = resp.StatusCode
				return nil
			})
			for _, err := range errs {
				require.NoError(t, err)
			}
			wins, refused := 0, 0
			for _, code := range codes {
				if code == http.StatusOK {
					wins++
				}
				for _, r := range refusals {
					if code == r {
						refused++
					}
				}
			}
			assert.Equal(t, 1, wins, "one demotion wins: %v", codes)
			assert.Equal(t, 1, refused, "the other is refused with one of %v: %v", refusals, codes)
			var supers int
			require.NoError(t, app.DB.NewRaw("SELECT count(*) FROM users WHERE role = ? AND is_active", auth.RoleSuperAdmin).
				Scan(context.Background(), &supers))
			assert.Equal(t, 1, supers)
		})
	}
}

// RequireRoles checks the actor before the transaction; a concurrent SetRole may demote the actor in
// between. Every super-admin write re-reads the actor under the super-admin lock: an actor whose row
// is no longer an active SUPER_ADMIN is refused with 403 and nothing changes.
func TestAccess_StaleSuperAdminIsRefused(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	svc := app.Container.Access.Service
	ctx := context.Background()
	keeper := testutil.CreateUser(t, app.DB, auth.RoleSuperAdmin)
	admin := testutil.CreateUser(t, app.DB, auth.RoleAdmin)
	grant(t, app, admin.ID, access.PermUserRead)

	for name, row := range map[string]struct {
		role   auth.Role
		active bool
	}{"demoted": {auth.RoleAdmin, true}, "deactivated": {auth.RoleSuperAdmin, false}} {
		stale := testutil.CreateUser(t, app.DB, auth.RoleSuperAdmin)
		_, err := app.DB.ExecContext(ctx, "UPDATE users SET role = ?, is_active = ? WHERE id = ?", row.role, row.active, stale.ID)
		require.NoError(t, err)
		require.Equal(t, auth.RoleSuperAdmin, stale.Role, "the in-memory actor still claims the role")

		for op, call := range map[string]func() error{
			"grant":    func() error { return svc.Grant(ctx, stale, admin.ID, access.PermUserCreate) },
			"revoke":   func() error { return svc.Revoke(ctx, stale, admin.ID, access.PermUserRead) },
			"set role": func() error { return svc.SetRole(ctx, stale, keeper.ID, auth.RoleUser) },
		} {
			var appErr *models.AppError
			require.ErrorAs(t, call(), &appErr, "%s %s", name, op)
			assert.Equal(t, models.ErrorTypeForbidden, appErr.Type, "%s %s", name, op)
		}
	}
	assert.Equal(t, []string{string(access.PermUserRead)}, activeCodes(t, app, admin.ID), "no grant changed")
	assert.Equal(t, auth.RoleSuperAdmin, roleOf(t, app, keeper.ID), "no role changed")

	require.NoError(t, svc.Grant(ctx, keeper, admin.ID, access.PermUserCreate), "a current super admin passes")
}
