package server

import (
	"errors"
	"log"
	"net/http"

	"github.com/labstack/echo/v4"

	"new_project/internal/dto"
	"new_project/internal/models"
	// >>> module: alert
	"new_project/internal/modules/alert"
	// <<< module: alert
)

// statusOf maps an AppError type to its HTTP status.
var statusOf = map[models.ErrorType]int{
	models.ErrorTypeNotFound:           http.StatusNotFound,
	models.ErrorTypeConflict:           http.StatusConflict,
	models.ErrorTypeValidation:         http.StatusBadRequest,
	models.ErrorTypeUnauthorized:       http.StatusUnauthorized,
	models.ErrorTypeForbidden:          http.StatusForbidden,
	models.ErrorTypeTooManyRequests:    http.StatusTooManyRequests,
	models.ErrorTypeServiceUnavailable: http.StatusServiceUnavailable,
	models.ErrorTypeInternal:           http.StatusInternalServerError,
}

// codeOfStatus maps an echo HTTP error's status to the error code clients see.
var codeOfStatus = map[int]models.ErrorCode{
	http.StatusBadRequest:            models.ErrCodeInvalidInput,
	http.StatusUnauthorized:          models.ErrCodeUnauthorized,
	http.StatusForbidden:             models.ErrCodeForbidden,
	http.StatusNotFound:              models.ErrCodeNotFound,
	http.StatusMethodNotAllowed:      models.ErrCodeMethodNotAllowed,
	http.StatusRequestEntityTooLarge: models.ErrCodePayloadTooLarge,
	http.StatusTooManyRequests:       models.ErrCodeTooManyRequests,
	http.StatusServiceUnavailable:    models.ErrCodeServiceUnavailable,
}

// CustomHTTPErrorHandler writes every error as dto.ErrorResponse. An AppError keeps its status,
// code and message; an echo HTTP error keeps its status with a matching code; anything else is a
// 500 with a fixed message. Server-side failures (5xx) are logged with their cause; the client
// never sees the cause. With the alert module, a 5xx is also handed to alert.ServerError (route
// pattern, status, code, masked cause; bounded and in the background: the response never waits).
func CustomHTTPErrorHandler(err error, c echo.Context) {
	if c.Response().Committed {
		return
	}
	status := http.StatusInternalServerError
	code := models.ErrCodeInternalError
	message := "internal server error"

	var appErr *models.AppError
	var httpErr *echo.HTTPError
	switch {
	case errors.As(err, &appErr):
		if s, ok := statusOf[appErr.Type]; ok {
			status = s
		}
		code = appErr.Code
		message = appErr.Message
	case errors.As(err, &httpErr):
		status = httpErr.Code
		if mapped, ok := codeOfStatus[status]; ok {
			code = mapped
		}
		if text, ok := httpErr.Message.(string); ok {
			message = text
		} else {
			message = http.StatusText(status)
		}
	}
	if status >= http.StatusInternalServerError {
		log.Printf("request %s %s failed with %d: %v", c.Request().Method, c.Request().URL.Path, status, err)
		// >>> module: alert
		alert.ServerError(c.Request().Method, c.Path(), status, string(code), err)
		// <<< module: alert
	}
	if writeErr := c.JSON(status, dto.NewErrorResponse(string(code), message)); writeErr != nil {
		log.Printf("request %s %s: error response not written: %v", c.Request().Method, c.Request().URL.Path, writeErr)
	}
}
