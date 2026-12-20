package access

import (
	"context"
	"net/http"

	"github.com/labstack/echo/v4"

	"new_project/internal/core/utils"
	"new_project/internal/dto"
	"new_project/internal/models"
	"new_project/internal/modules/auth"
)

// Handler serves the access module's admin routes.
type Handler struct {
	service *Service
}

// NewHandler returns the access handler.
//
// @inject
func NewHandler(service *Service) *Handler { return &Handler{service: service} }

func actor(c echo.Context) (*auth.User, error) {
	user, ok := auth.CurrentUser(c)
	if !ok {
		return nil, models.NewAppError(models.ErrorTypeUnauthorized, models.ErrCodeUnauthorized, msgUnauthenticated)
	}
	return user, nil
}

// pathCode reads the :code path parameter (a code's own format; an unknown code is 404 later).
func pathCode(c echo.Context) (PermissionCode, error) {
	raw := c.Param("code")
	if len(raw) == 0 || len(raw) > 100 {
		return "", models.NewAppError(models.ErrorTypeValidation, models.ErrCodeValidationFailed, "path parameter 'code' must be 1 to 100 characters")
	}
	return PermissionCode(raw), nil
}

// ListPermissions returns every permission code.
//
//	@Summary		List the permission codes
//	@Description	Every permission code with its descriptions, sorted by code. A SUPER_ADMIN, or an ADMIN with PERMISSION_READ.
//	@Tags			Access
//	@Produce		json
//	@Success		200	{object}	dto.BaseResponse[[]PermissionResponse]
//	@Failure		401	{object}	dto.ErrorResponse	"UNAUTHORIZED: missing, invalid or expired access token"
//	@Failure		403	{object}	dto.ErrorResponse	"FORBIDDEN: the user may not read the permissions"
//	@Failure		429	{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: rate limit reached (see Retry-After)"
//	@Failure		500	{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503	{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: retry later"
//	@Router			/api/v1/admin/permissions [get]
//	@Security		BearerAuth
func (h *Handler) ListPermissions(c echo.Context) error {
	list, err := h.service.ListPermissions(c.Request().Context())
	if err != nil {
		return err
	}
	out := make([]PermissionResponse, 0, len(list))
	for _, p := range list {
		out = append(out, PermissionResponse{Code: p.Code, Description: p.Description})
	}
	return c.JSON(http.StatusOK, dto.NewResponse(out, true))
}

// AdminPermissions returns the codes a user holds.
//
//	@Summary		A user's permission codes
//	@Description	The codes the user holds (empty for a user without grants). A SUPER_ADMIN, or an ADMIN with ADMIN_PERMISSION_READ.
//	@Tags			Access
//	@Produce		json
//	@Param			id	path		int	true	"User id"	minimum(1)
//	@Success		200	{object}	dto.BaseResponse[AdminPermissionsResponse]
//	@Failure		400	{object}	dto.ErrorResponse	"VALIDATION_FAILED or INVALID_INPUT: a bad id"
//	@Failure		401	{object}	dto.ErrorResponse	"UNAUTHORIZED: missing, invalid or expired access token"
//	@Failure		403	{object}	dto.ErrorResponse	"FORBIDDEN: the user may not read grants"
//	@Failure		404	{object}	dto.ErrorResponse	"NOT_FOUND: no such user"
//	@Failure		429	{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: rate limit reached (see Retry-After)"
//	@Failure		500	{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503	{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: retry later"
//	@Router			/api/v1/admin/users/{id}/permissions [get]
//	@Security		BearerAuth
func (h *Handler) AdminPermissions(c echo.Context) error {
	id, err := utils.GetPathID(c, "id")
	if err != nil {
		return err
	}
	codes, err := h.service.AdminPermissions(c.Request().Context(), id)
	if err != nil {
		return err
	}
	if codes == nil {
		codes = []PermissionCode{}
	}
	return c.JSON(http.StatusOK, dto.NewResponse(AdminPermissionsResponse{UserID: id, Codes: codes}, true))
}

// Grant gives an ADMIN a permission.
//
//	@Summary		Grant a permission
//	@Description	Gives an active ADMIN the permission code (idempotent). SUPER_ADMIN only.
//	@Tags			Access
//	@Produce		json
//	@Param			id		path		int		true	"User id (an active ADMIN)"	minimum(1)
//	@Param			code	path		string	true	"Permission code"	maxLength(100)
//	@Success		200		{object}	dto.BaseResponse[any]
//	@Failure		400		{object}	dto.ErrorResponse	"VALIDATION_FAILED or INVALID_INPUT: a bad id, or the user is not an active ADMIN"
//	@Failure		401		{object}	dto.ErrorResponse	"UNAUTHORIZED: missing, invalid or expired access token"
//	@Failure		403		{object}	dto.ErrorResponse	"FORBIDDEN: SUPER_ADMIN only"
//	@Failure		404		{object}	dto.ErrorResponse	"NOT_FOUND: no such user or permission"
//	@Failure		429		{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: rate limit reached (see Retry-After)"
//	@Failure		500		{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503		{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: retry later"
//	@Router			/api/v1/admin/users/{id}/permissions/{code} [put]
//	@Security		BearerAuth
func (h *Handler) Grant(c echo.Context) error {
	return h.change(c, h.service.Grant)
}

// Revoke takes a permission from a user.
//
//	@Summary		Revoke a permission
//	@Description	Takes the permission code from the user (idempotent). SUPER_ADMIN only.
//	@Tags			Access
//	@Produce		json
//	@Param			id		path		int		true	"User id"	minimum(1)
//	@Param			code	path		string	true	"Permission code"	maxLength(100)
//	@Success		200		{object}	dto.BaseResponse[any]
//	@Failure		400		{object}	dto.ErrorResponse	"VALIDATION_FAILED or INVALID_INPUT: a bad id"
//	@Failure		401		{object}	dto.ErrorResponse	"UNAUTHORIZED: missing, invalid or expired access token"
//	@Failure		403		{object}	dto.ErrorResponse	"FORBIDDEN: SUPER_ADMIN only"
//	@Failure		404		{object}	dto.ErrorResponse	"NOT_FOUND: no such user or permission"
//	@Failure		429		{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: rate limit reached (see Retry-After)"
//	@Failure		500		{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503		{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: retry later"
//	@Router			/api/v1/admin/users/{id}/permissions/{code} [delete]
//	@Security		BearerAuth
func (h *Handler) Revoke(c echo.Context) error {
	return h.change(c, h.service.Revoke)
}

func (h *Handler) change(c echo.Context, op func(ctx context.Context, actor *auth.User, userID int64, code PermissionCode) error) error {
	who, err := actor(c)
	if err != nil {
		return err
	}
	id, err := utils.GetPathID(c, "id")
	if err != nil {
		return err
	}
	code, err := pathCode(c)
	if err != nil {
		return err
	}
	if err := op(c.Request().Context(), who, id, code); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, dto.NewResponse[any](nil, true))
}

// SetRole changes a user's role.
//
//	@Summary		Set a user's role
//	@Description	Sets the role (SUPER_ADMIN, ADMIN or USER). Leaving ADMIN deactivates every grant; the last active SUPER_ADMIN cannot lose the role. SUPER_ADMIN only.
//	@Tags			Access
//	@Accept			json
//	@Produce		json
//	@Param			id		path		int				true	"User id"	minimum(1)
//	@Param			body	body		SetRoleRequest	true	"The new role"
//	@Success		200		{object}	dto.BaseResponse[any]
//	@Failure		400		{object}	dto.ErrorResponse	"VALIDATION_FAILED or INVALID_INPUT: a bad id or role"
//	@Failure		401		{object}	dto.ErrorResponse	"UNAUTHORIZED: missing, invalid or expired access token"
//	@Failure		403		{object}	dto.ErrorResponse	"FORBIDDEN: SUPER_ADMIN only"
//	@Failure		404		{object}	dto.ErrorResponse	"NOT_FOUND: no such user"
//	@Failure		409		{object}	dto.ErrorResponse	"CONFLICT: the last active super admin"
//	@Failure		413		{object}	dto.ErrorResponse	"PAYLOAD_TOO_LARGE: the request body is over the limit"
//	@Failure		429		{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: rate limit reached (see Retry-After)"
//	@Failure		500		{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503		{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: retry later"
//	@Router			/api/v1/admin/users/{id}/role [put]
//	@Security		BearerAuth
func (h *Handler) SetRole(c echo.Context) error {
	who, err := actor(c)
	if err != nil {
		return err
	}
	id, err := utils.GetPathID(c, "id")
	if err != nil {
		return err
	}
	var req SetRoleRequest
	if err := utils.BindAndValidate(c, &req); err != nil {
		return err
	}
	role, err := auth.ParseRole(req.Role)
	if err != nil {
		return err
	}
	if err := h.service.SetRole(c.Request().Context(), who, id, role); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, dto.NewResponse[any](nil, true))
}
