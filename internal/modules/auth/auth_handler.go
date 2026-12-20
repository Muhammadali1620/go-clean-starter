package auth

import (
	"net/http"

	"github.com/labstack/echo/v4"

	"new_project/internal/core/utils"
	"new_project/internal/dto"
	"new_project/internal/models"
)

// Handler serves the auth module's routes.
type Handler struct {
	service *Service
}

// NewHandler returns the auth handler.
//
// @inject
func NewHandler(service *Service) *Handler { return &Handler{service: service} }

func meta(c echo.Context) RequestMeta {
	return RequestMeta{UserAgent: c.Request().UserAgent(), IP: c.RealIP()}
}

// Register creates an account and logs it in.
//
//	@Summary		Register
//	@Description	Creates a USER with a login (a phone number in international form) and a password (8 characters to 72 bytes, a letter and a digit), and opens its first session. Every attempt counts against a per-IP budget. A registered login is one neutral 409.
//	@Tags			Auth
//	@Accept			json
//	@Produce		json
//	@Param			body	body		CredentialsRequest	true	"Login and password"
//	@Success		201		{object}	dto.BaseResponse[AuthResponse]
//	@Failure		400		{object}	dto.ErrorResponse	"VALIDATION_FAILED or INVALID_INPUT: a bad login or password"
//	@Failure		403		{object}	dto.ErrorResponse	"FORBIDDEN: registration is closed"
//	@Failure		409		{object}	dto.ErrorResponse	"LOGIN_UNAVAILABLE: this login cannot be registered"
//	@Failure		413		{object}	dto.ErrorResponse	"PAYLOAD_TOO_LARGE: the request body is over the limit"
//	@Failure		429		{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: too many registrations from this network"
//	@Failure		500		{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503		{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: retry later"
//	@Router			/api/v1/auth/register [post]
func (h *Handler) Register(c echo.Context) error {
	var req CredentialsRequest
	if err := utils.BindAndValidate(c, &req); err != nil {
		return err
	}
	res, err := h.service.Register(c.Request().Context(), req.Login, req.Password, meta(c))
	if err != nil {
		return err
	}
	return c.JSON(http.StatusCreated, dto.NewResponse(newAuthResponse(res), true))
}

// Login opens a session.
//
//	@Summary		Log in
//	@Description	Checks the login and password and opens a session. Failed attempts are limited per login (5 per 15 minutes, then a 15-minute lock) and per client network.
//	@Tags			Auth
//	@Accept			json
//	@Produce		json
//	@Param			body	body		CredentialsRequest	true	"Login and password"
//	@Success		200		{object}	dto.BaseResponse[AuthResponse]
//	@Failure		400		{object}	dto.ErrorResponse	"VALIDATION_FAILED or INVALID_INPUT: a bad login format"
//	@Failure		401		{object}	dto.ErrorResponse	"INVALID_CREDENTIALS: wrong login or password"
//	@Failure		403		{object}	dto.ErrorResponse	"ACCOUNT_BLOCKED: the account is disabled"
//	@Failure		413		{object}	dto.ErrorResponse	"PAYLOAD_TOO_LARGE: the request body is over the limit"
//	@Failure		429		{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: too many attempts (the login is locked, or the network closed)"
//	@Failure		500		{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503		{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: retry later"
//	@Router			/api/v1/auth/login [post]
func (h *Handler) Login(c echo.Context) error {
	var req CredentialsRequest
	if err := utils.BindAndValidate(c, &req); err != nil {
		return err
	}
	res, err := h.service.Login(c.Request().Context(), req.Login, req.Password, meta(c))
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, dto.NewResponse(newAuthResponse(res), true))
}

// Refresh rotates the refresh token.
//
//	@Summary		Refresh the tokens
//	@Description	Exchanges the current refresh token for a new pair; the old one stops working. Refresh once at a time (a single-flight): a parallel refresh with the token another refresh just replaced gets 409 REFRESH_ALREADY_ROTATED (use the new pair; nothing was revoked). Presenting a replaced token later, or an older one, ends the whole session (theft detection): 401.
//	@Tags			Auth
//	@Accept			json
//	@Produce		json
//	@Param			body	body		RefreshRequest	true	"The refresh token"
//	@Success		200		{object}	dto.BaseResponse[TokenPair]
//	@Failure		400		{object}	dto.ErrorResponse	"VALIDATION_FAILED or INVALID_INPUT: no refresh token"
//	@Failure		401		{object}	dto.ErrorResponse	"UNAUTHORIZED: invalid, expired, revoked or reused refresh token"
//	@Failure		409		{object}	dto.ErrorResponse	"REFRESH_ALREADY_ROTATED: a parallel refresh replaced this token a moment ago"
//	@Failure		413		{object}	dto.ErrorResponse	"PAYLOAD_TOO_LARGE: the request body is over the limit"
//	@Failure		429		{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: rate limit reached (see Retry-After)"
//	@Failure		500		{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503		{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: retry later"
//	@Router			/api/v1/auth/refresh [post]
func (h *Handler) Refresh(c echo.Context) error {
	var req RefreshRequest
	if err := utils.BindAndValidate(c, &req); err != nil {
		return err
	}
	pair, err := h.service.Refresh(c.Request().Context(), req.RefreshToken, meta(c))
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, dto.NewResponse(*pair, true))
}

// current returns the authenticated user and the session of the access token.
func current(c echo.Context) (*User, int64, error) {
	user, ok := CurrentUser(c)
	sessionID, okSession := CurrentSessionID(c)
	if !ok || !okSession {
		return nil, 0, unauthorized()
	}
	return user, sessionID, nil
}

// Logout ends the current session.
//
//	@Summary		Log out
//	@Description	Ends the session of the access token: its refresh token and its access tokens stop working at once.
//	@Tags			Auth
//	@Produce		json
//	@Success		200	{object}	dto.BaseResponse[any]
//	@Failure		401	{object}	dto.ErrorResponse	"UNAUTHORIZED: missing, invalid or expired access token"
//	@Failure		429	{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: rate limit reached (see Retry-After)"
//	@Failure		500	{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503	{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: retry later"
//	@Router			/api/v1/auth/logout [post]
//	@Security		BearerAuth
func (h *Handler) Logout(c echo.Context) error {
	user, sessionID, err := current(c)
	if err != nil {
		return err
	}
	if err := h.service.Logout(c.Request().Context(), user.ID, sessionID); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, dto.NewResponse[any](nil, true))
}

// LogoutAll ends every session of the user.
//
//	@Summary		Log out everywhere
//	@Description	Ends every session of the user, the current one included.
//	@Tags			Auth
//	@Produce		json
//	@Success		200	{object}	dto.BaseResponse[any]
//	@Failure		401	{object}	dto.ErrorResponse	"UNAUTHORIZED: missing, invalid or expired access token"
//	@Failure		429	{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: rate limit reached (see Retry-After)"
//	@Failure		500	{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503	{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: retry later"
//	@Router			/api/v1/auth/logout-all [post]
//	@Security		BearerAuth
func (h *Handler) LogoutAll(c echo.Context) error {
	user, _, err := current(c)
	if err != nil {
		return err
	}
	if err := h.service.LogoutAll(c.Request().Context(), user.ID); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, dto.NewResponse[any](nil, true))
}

// ChangePassword replaces the password.
//
//	@Summary		Change the password
//	@Description	Checks the current password (5 wrong ones per 15 minutes lock the check for 15 minutes), stores the new one (8 characters to 72 bytes, a letter and a digit) and ends every other session of the user. The current session stays.
//	@Tags			Auth
//	@Accept			json
//	@Produce		json
//	@Param			body	body		ChangePasswordRequest	true	"The current and the new password"
//	@Success		200		{object}	dto.BaseResponse[any]
//	@Failure		400		{object}	dto.ErrorResponse	"VALIDATION_FAILED, INVALID_INPUT or INVALID_CREDENTIALS: a bad new password, or a wrong current one"
//	@Failure		401		{object}	dto.ErrorResponse	"UNAUTHORIZED: missing, invalid or expired access token"
//	@Failure		413		{object}	dto.ErrorResponse	"PAYLOAD_TOO_LARGE: the request body is over the limit"
//	@Failure		429		{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: too many wrong passwords"
//	@Failure		500		{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503		{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: retry later"
//	@Router			/api/v1/auth/change-password [post]
//	@Security		BearerAuth
func (h *Handler) ChangePassword(c echo.Context) error {
	user, sessionID, err := current(c)
	if err != nil {
		return err
	}
	var req ChangePasswordRequest
	if err := utils.BindAndValidate(c, &req); err != nil {
		return err
	}
	if err := h.service.ChangePassword(c.Request().Context(), user, sessionID, req.OldPassword, req.NewPassword); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, dto.NewResponse[any](nil, true))
}

// Me returns the authenticated user.
//
//	@Summary		The authenticated user
//	@Description	Returns the user of the access token. Answers carry Cache-Control: no-store.
//	@Tags			Auth
//	@Produce		json
//	@Success		200	{object}	dto.BaseResponse[MeResponse]
//	@Failure		401	{object}	dto.ErrorResponse	"UNAUTHORIZED: missing, invalid or expired access token, a revoked session, or an inactive user"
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
		Login:     user.Login,
		Role:      user.Role,
		IsActive:  user.IsActive,
		CreatedAt: user.CreatedAt.UTC(),
	}, true))
}
