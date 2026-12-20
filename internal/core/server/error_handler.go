package server

import (
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/labstack/echo/v4"

	"new_project/internal/core/middleware"
	"new_project/internal/core/utils"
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
// 500 with a fixed message. Server-side failures (5xx) are logged with the route PATTERN (never the
// raw URL: its path and query can carry ids, tokens or personal data), the masked cause
// (utils.MaskErrorText) and the request id; the client never sees the cause. With the alert module, a
// 5xx is also handed to alert.ServerError (route pattern, status, code, request id, masked cause;
// bounded and in the background: the response never waits).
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
	requestID := middleware.RequestIDOf(c)
	if status >= http.StatusInternalServerError {
		// fmt.Sprint, not err.Error(): fmt recovers a panicking Error() (a typed nil of a driver's error).
		log.Printf("request %s %s failed with %d: %s request_id=%s", c.Request().Method, routeOf(c), status,
			utils.MaskErrorText(fmt.Sprint(err)), requestID)
		// >>> module: alert
		alert.ServerError(c.Request().Method, c.Path(), status, string(code), requestID, err)
		// <<< module: alert
	}
	if writeErr := c.JSON(status, dto.NewErrorResponse(string(code), message)); writeErr != nil {
		log.Printf("request %s %s: error response not written: %s request_id=%s", c.Request().Method, routeOf(c),
			utils.MaskErrorText(fmt.Sprint(writeErr)), requestID)
	}
}

// routeOf is the request's route pattern ("/api/v1/users/:id"), or "(no route)" for an unmatched path.
func routeOf(c echo.Context) string {
	if p := c.Path(); p != "" {
		return p
	}
	return "(no route)"
}
