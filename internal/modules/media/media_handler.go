package media

import (
	"net/http"

	"github.com/labstack/echo/v4"

	"new_project/internal/dto"
	"new_project/internal/models"
)

// Handler serves the upload route.
type Handler struct {
	service Service
}

// NewHandler returns the upload handler.
//
// @inject
func NewHandler(service Service) *Handler {
	return &Handler{service: service}
}

// Upload stores one image.
//
//	@Summary		Upload an image
//	@Description	Stores one JPEG, PNG, WebP or GIF image (detected from its bytes, at most 5 MB) and returns its public URL. Authenticated users only; limited per user (429 with Retry-After).
//	@Tags			Media
//	@Accept			multipart/form-data
//	@Produce		json
//	@Param			file	formData	file	true	"The image"
//	@Param			folder	formData	string	false	"Folder: misc (default) or avatars"	Enums(misc, avatars)
//	@Success		200		{object}	dto.BaseResponse[UploadResponse]
//	@Failure		400		{object}	dto.ErrorResponse	"VALIDATION_FAILED or INVALID_INPUT: no file, too large, not an image, unknown folder"
//	@Failure		401		{object}	dto.ErrorResponse	"UNAUTHORIZED: missing or invalid access token"
//	@Failure		403		{object}	dto.ErrorResponse	"FORBIDDEN: the role may not upload"
//	@Failure		413		{object}	dto.ErrorResponse	"PAYLOAD_TOO_LARGE: the request body is over the limit"
//	@Failure		429		{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: upload limit reached (see Retry-After)"
//	@Failure		500		{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503		{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: too many uploads at once (see Retry-After), or retry later"
//	@Router			/api/v1/media/upload [post]
//	@Security		BearerAuth
func (h *Handler) Upload(c echo.Context) error {
	folder, err := ParseFolder(c.FormValue("folder"))
	if err != nil {
		return err
	}
	header, err := c.FormFile("file")
	if err != nil {
		return models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput, "field 'file' is required")
	}
	file, err := header.Open()
	if err != nil {
		return models.NewAppErrorWrap(models.ErrorTypeValidation, models.ErrCodeInvalidInput, "field 'file' could not be read", err)
	}
	defer file.Close() //nolint:errcheck // a read-only multipart file; nothing to report
	url, err := h.service.Upload(c.Request().Context(), UploadInput{
		Filename: header.Filename,
		Size:     header.Size,
		Content:  file,
		Folder:   folder,
	})
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, dto.NewResponse(UploadResponse{URL: url}, true))
}
