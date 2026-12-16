package models

import (
	"errors"
	"fmt"
)

type ErrorType string

const (
	ErrorTypeNotFound        ErrorType = "NOT_FOUND"         // 404
	ErrorTypeConflict        ErrorType = "CONFLICT"          // 409
	ErrorTypeValidation      ErrorType = "VALIDATION"        // 400
	ErrorTypeUnauthorized    ErrorType = "UNAUTHORIZED"      // 401
	ErrorTypeForbidden       ErrorType = "FORBIDDEN"         // 403
	ErrorTypeTooManyRequests ErrorType = "TOO_MANY_REQUESTS" // 429
	ErrorTypeInternal        ErrorType = "INTERNAL"          // 500
	// ErrorTypeServiceUnavailable: the request could not run safely now (a lock or statement
	// timeout, a deadlock, a dependency down); nothing was changed and a retry may succeed.
	ErrorTypeServiceUnavailable ErrorType = "SERVICE_UNAVAILABLE" // 503
)

// AppError represents a structured, domain-level business error.
type AppError struct {
	Type    ErrorType // Maps to HTTP status code
	Code    ErrorCode // Strongly typed code for client i18n
	Message string    // Human-readable message in English
	Err     error     // Underlying wrapped error
}

func (e *AppError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("[%s] %s: %v", e.Code, e.Message, e.Err)
	}
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

func (e *AppError) Unwrap() error {
	return e.Err
}

// NewAppError creates a business error with an explicit typed code.
func NewAppError(errType ErrorType, code ErrorCode, message string) *AppError {
	if code == "" {
		code = ErrorCode(errType)
	}
	return &AppError{
		Type:    errType,
		Code:    code,
		Message: message,
	}
}

// NewAppErrorWrap wraps err with a type, a code and a client message. When err already is (or
// wraps) an AppError, that AppError is returned unchanged: its type, code and message win, so a
// repository's 404 stays a 404. To remap such an error (for example to 503), build a new
// AppError with NewAppError and keep the cause yourself.
func NewAppErrorWrap(errType ErrorType, code ErrorCode, message string, err error) *AppError {
	var existingAppErr *AppError
	if errors.As(err, &existingAppErr) {
		return existingAppErr
	}

	if code == "" {
		code = ErrorCode(errType)
	}
	return &AppError{
		Type:    errType,
		Code:    code,
		Message: message,
		Err:     err,
	}
}

// IsErrorType reports whether err is (or wraps) an AppError of type t.
func IsErrorType(err error, t ErrorType) bool {
	var appErr *AppError
	return errors.As(err, &appErr) && appErr.Type == t
}

// NotFoundAs maps the error of a repository lookup: a real no-row (the NotFound AppError that
// database.MapDBError makes of sql.ErrNoRows) becomes the flow's own refusal (its 404, or the 400
// or 403 the flow answers for a missing row); any other error is returned unchanged, so a database
// failure stays a 5xx and never looks like a missing row. Never combine a lookup's error with
// another condition (`err != nil || x == nil`): tests/not_found_mask_guard_test.go fails on that.
func NotFoundAs(err error, typ ErrorType, code ErrorCode, msg string) error {
	if IsErrorType(err, ErrorTypeNotFound) {
		return NewAppError(typ, code, msg)
	}
	return err
}
