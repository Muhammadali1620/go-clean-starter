package auth

import (
	"net/http"

	"github.com/labstack/echo/v4"

	"new_project/internal/dto"
	"new_project/internal/models"
)

// Handler serves the auth module's routes.
type Handler struct{}

// NewHandler returns the auth handler.
//
// @inject
func NewHandler() *Handler { return &Handler{} }

// Me returns the authenticated user.
//
//	@Summary		The authenticated user
//	@Description	Returns the user of the access token. Answers carry Cache-Control: no-store.
//	@Tags			Auth
//	@Produce		json
//	@Success		200	{object}	dto.BaseResponse[MeResponse]
//	@Failure		401	{object}	dto.ErrorResponse	"UNAUTHORIZED: missing, invalid or expired access token, or an inactive user"
//	@Failure		429	{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: rate limit reached (see Retry-After)"
//	@Failure		500	{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503	{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: retry later"
//	@Router			/api/v1/me [get]
//	@Security		BearerAuth
func (h *Handler) Me(c echo.Context) error {
	user, ok := CurrentUser(c)
	if !ok {
		return models.NewAppError(models.ErrorTypeUnauthorized, models.ErrCodeUnauthorized, msgUnauthorized)
	}
	return c.JSON(http.StatusOK, dto.NewResponse(MeResponse{
		ID:        user.ID,
		Role:      user.Role,
		IsActive:  user.IsActive,
		CreatedAt: user.CreatedAt.UTC(),
	}, true))
}
