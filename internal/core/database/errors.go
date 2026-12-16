package database

import (
	"database/sql"
	"errors"

	"github.com/uptrace/bun/driver/pgdriver"

	"new_project/internal/models"
)

// Client messages of the mapped database errors. They never carry constraint names or values;
// the raw error stays in AppError.Err for the logs.
const (
	msgNotFound          = "resource not found"
	msgAlreadyExists     = "resource already exists"
	msgInvalidReference  = "related resource not found (invalid reference)"
	msgStringTooLong     = "input text is too long for one of the fields"
	msgCheckViolation    = "invalid value for one of the fields"
	msgInvalidText       = "invalid value format for one of the fields"
	msgNotNull           = "a required field is missing"
	msgRetryable         = "database is busy, please retry"
	msgQueryFailed       = "database query execution failed"
	MsgNumericOutOfRange = "the resulting number is out of range for the stored value"
)

// MapDBError converts a database error into an AppError with a fixed client message:
//   - no rows: 404;
//   - unique violation: 409;
//   - foreign key or RESTRICT violation, too long text, check, not-null and text-representation
//     violations: 400;
//   - numeric out of range: 409;
//   - deadlock, serialization failure, lock timeout, statement timeout: 503 wrapping a
//     RetryableError (the caller retries the whole operation);
//   - anything else, an undefined column included (client-chosen columns are allowlisted, so it is
//     a server bug): 500.
func MapDBError(err error) error {
	if err == nil {
		return nil
	}
	var appErr *models.AppError
	if errors.As(err, &appErr) {
		return err
	}
	if errors.Is(err, sql.ErrNoRows) {
		return models.NewAppErrorWrap(models.ErrorTypeNotFound, models.ErrCodeNotFound, msgNotFound, err)
	}

	var pgErr pgdriver.Error
	if errors.As(err, &pgErr) {
		switch pgErr.Field('C') {
		case SQLStateUniqueViolation:
			return models.NewAppErrorWrap(models.ErrorTypeConflict, models.ErrCodeAlreadyExists, msgAlreadyExists, err)
		case SQLStateForeignKeyViolation, SQLStateRestrictViolation:
			return models.NewAppErrorWrap(models.ErrorTypeValidation, models.ErrCodeForeignKeyViolation, msgInvalidReference, err)
		case SQLStateStringTooLong:
			return models.NewAppErrorWrap(models.ErrorTypeValidation, models.ErrCodeValidationFailed, msgStringTooLong, err)
		case SQLStateCheckViolation:
			return models.NewAppErrorWrap(models.ErrorTypeValidation, models.ErrCodeValidationFailed, msgCheckViolation, err)
		case SQLStateNotNullViolation:
			return models.NewAppErrorWrap(models.ErrorTypeValidation, models.ErrCodeValidationFailed, msgNotNull, err)
		case SQLStateInvalidTextRepr:
			return models.NewAppErrorWrap(models.ErrorTypeValidation, models.ErrCodeInvalidInput, msgInvalidText, err)
		case SQLStateNumericOutOfRange:
			return models.NewAppErrorWrap(models.ErrorTypeConflict, models.ErrCodeOutOfRange, MsgNumericOutOfRange, err)
		case SQLStateDeadlock, SQLStateSerializationFailure, SQLStateLockNotAvailable, SQLStateQueryCanceled:
			return models.NewAppErrorWrap(models.ErrorTypeServiceUnavailable, models.ErrCodeRetryable, msgRetryable, &RetryableError{Err: err})
		}
	}

	return models.NewAppErrorWrap(models.ErrorTypeInternal, models.ErrCodeInternalError, msgQueryFailed, err)
}

// IsNumericOutOfRange reports whether err is a PostgreSQL numeric overflow (22003).
func IsNumericOutOfRange(err error) bool {
	var pgErr pgdriver.Error
	return errors.As(err, &pgErr) && pgErr.Field('C') == SQLStateNumericOutOfRange
}

// ConstraintOf returns the SQLSTATE and the constraint name of a PostgreSQL error.
func ConstraintOf(err error) (state, constraint string, ok bool) {
	var pgErr pgdriver.Error
	if !errors.As(err, &pgErr) {
		return "", "", false
	}
	return pgErr.Field('C'), pgErr.Field('n'), true
}
