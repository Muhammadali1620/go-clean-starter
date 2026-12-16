package database

import (
	"context"
	"strconv"
	"time"

	"new_project/internal/models"
)

// DefaultLockTimeout is the lock wait bound of a transaction that may wait behind a contended
// row. A wait over it fails with 55P03: a retryable error (503), never a hang.
const DefaultLockTimeout = 2 * time.Second

// SetLocalLockTimeout bounds every lock wait of the transaction carried by ctx (SET LOCAL, so it
// dies with the transaction). A wait over the bound fails with 55P03, which MapDBError turns
// into a retryable error: the whole transaction is aborted and the caller retries the operation.
func SetLocalLockTimeout(ctx context.Context, d time.Duration) error {
	return setLocal(ctx, "lock_timeout", d)
}

// SetLocalStatementTimeout bounds every statement of the transaction carried by ctx (SET LOCAL).
// A statement over the bound fails with 57014, a retryable error like a lock timeout. A context
// deadline alone does not stop a statement waiting on a lock (the driver sends no cancel), so
// bounded work sets this too.
func SetLocalStatementTimeout(ctx context.Context, d time.Duration) error {
	return setLocal(ctx, "statement_timeout", d)
}

func setLocal(ctx context.Context, setting string, d time.Duration) error {
	if d < time.Millisecond {
		// 0 would disable the bound: a wait could then be unbounded.
		return models.NewAppError(models.ErrorTypeInternal, models.ErrCodeInternalError, setting+" must be at least 1 ms")
	}
	tx, ok := ExtractTx(ctx)
	if !ok {
		return models.NewAppError(models.ErrorTypeInternal, models.ErrCodeInternalError, setting+" requires a transaction in context")
	}
	if _, err := tx.ExecContext(ctx, "SET LOCAL "+setting+" = "+strconv.FormatInt(d.Milliseconds(), 10)); err != nil {
		return MapDBError(err)
	}
	return nil
}
