package models

// ErrorCode is a strongly typed domain error code for client i18n mapping.
type ErrorCode string

const (
	ErrCodeNotFound            ErrorCode = "NOT_FOUND"
	ErrCodeAlreadyExists       ErrorCode = "ALREADY_EXISTS"
	ErrCodeValidationFailed    ErrorCode = "VALIDATION_FAILED"
	ErrCodeUnauthorized        ErrorCode = "UNAUTHORIZED"
	ErrCodeForbidden           ErrorCode = "FORBIDDEN"
	ErrCodeTooManyRequests     ErrorCode = "TOO_MANY_REQUESTS"
	ErrCodeInternalError       ErrorCode = "INTERNAL_ERROR"
	ErrCodeInvalidCredentials  ErrorCode = "INVALID_CREDENTIALS"
	ErrCodeAccountBlocked      ErrorCode = "ACCOUNT_BLOCKED"
	ErrCodeInvalidDateRange    ErrorCode = "INVALID_DATE_RANGE"
	ErrCodeInvalidInput        ErrorCode = "INVALID_INPUT"
	ErrCodeConflict            ErrorCode = "CONFLICT"
	ErrCodeForeignKeyViolation ErrorCode = "FOREIGN_KEY_VIOLATION"
	ErrCodeOutOfRange          ErrorCode = "OUT_OF_RANGE"
	ErrCodeRetryable           ErrorCode = "RETRYABLE"
	ErrCodeServiceUnavailable  ErrorCode = "SERVICE_UNAVAILABLE"
	ErrCodeMethodNotAllowed    ErrorCode = "METHOD_NOT_ALLOWED"
	ErrCodePayloadTooLarge     ErrorCode = "PAYLOAD_TOO_LARGE"
	// ErrCodeLoginUnavailable: registration refused because the login is registered already (one
	// neutral answer).
	ErrCodeLoginUnavailable ErrorCode = "LOGIN_UNAVAILABLE"
	// ErrCodeRefreshAlreadyRotated: the refresh token was replaced a moment ago by a parallel refresh of
	// the same session; the client uses the token that call received. Nothing was revoked.
	ErrCodeRefreshAlreadyRotated ErrorCode = "REFRESH_ALREADY_ROTATED"
)
