package database

import "errors"

// RetryableError marks a failure that aborted the surrounding transaction but is expected to
// succeed on a retry: a deadlock, a serialization failure, a lock wait or a statement over its
// timeout. The whole transaction is already aborted when it surfaces: the caller retries its
// ENTIRE operation, never just the failed statement. The API answers it with 503.
type RetryableError struct {
	Err error
}

func (e *RetryableError) Error() string {
	return "retryable: " + e.Err.Error()
}

func (e *RetryableError) Unwrap() error {
	return e.Err
}

// IsRetryable reports whether err (or an error it wraps, AppError included) is a RetryableError.
func IsRetryable(err error) bool {
	var re *RetryableError
	return errors.As(err, &re)
}
