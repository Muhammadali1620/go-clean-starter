package database_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"new_project/internal/core/database"
	"new_project/internal/models"
	"new_project/tests/internal/testutil"
)

// leakFragments must never appear in a mapped client message: SQLSTATEs, constraint, table and
// column names, driver wording and values.
var leakFragments = []string{
	"SQLSTATE", "235", "40P01", "55P03", "57014", "constraint", "violates", "relation", "probe_",
	"ERROR:", "deadlock", "timeout", "lock", "abc",
}

// probeSchema creates small tables that can raise every mapped SQLSTATE.
const probeSchema = `
CREATE TABLE probe_parent (id BIGINT PRIMARY KEY, code VARCHAR(5) UNIQUE, amount NUMERIC(4,2),
	qty INT CONSTRAINT probe_parent_qty_check CHECK (qty >= 0), note TEXT NOT NULL DEFAULT '');
CREATE TABLE probe_child (id BIGINT PRIMARY KEY, parent_id BIGINT REFERENCES probe_parent (id));
CREATE TABLE probe_restrict (id BIGINT PRIMARY KEY, parent_id BIGINT REFERENCES probe_parent (id) ON DELETE RESTRICT);
INSERT INTO probe_parent (id, code, amount, qty) VALUES (1, 'a', 1, 1), (2, 'b', 1, 1);
`

func probeDB(t *testing.T) *testutil.TestDB {
	t.Helper()
	tdb := testutil.NewTestDB(t)
	_, err := tdb.DB.ExecContext(context.Background(), probeSchema)
	require.NoError(t, err)
	return tdb
}

// requireMapped asserts the mapped error's type, code and exact client message, that the message
// leaks nothing, that the raw SQLSTATE stays detectable behind it, and the retryable flag.
func requireMapped(t *testing.T, raw error, state string, wantType models.ErrorType, wantCode models.ErrorCode, wantMsg string, wantRetryable bool) {
	t.Helper()
	require.Error(t, raw)
	testutil.AssertSQLState(t, raw, state)
	mapped := database.MapDBError(raw)
	var appErr *models.AppError
	require.True(t, errors.As(mapped, &appErr), "want an AppError for %s, got %T: %v", state, mapped, mapped)
	assert.Equal(t, wantType, appErr.Type)
	assert.Equal(t, wantCode, appErr.Code)
	assert.Equal(t, wantMsg, appErr.Message)
	for _, frag := range leakFragments {
		assert.NotContains(t, strings.ToLower(appErr.Message), strings.ToLower(frag), "message leaks %q", frag)
	}
	assert.True(t, testutil.HasSQLState(mapped, state), "the SQLSTATE stays detectable behind the mapped error")
	assert.Equal(t, wantRetryable, database.IsRetryable(mapped))
	again := database.MapDBError(mapped)
	assert.Same(t, mapped, again, "mapping twice changes nothing")
}

func TestMapDBError_EveryMappedState(t *testing.T) {
	t.Parallel()
	tdb := probeDB(t)
	ctx := context.Background()
	exec := func(q string, args ...any) error {
		_, err := tdb.DB.ExecContext(ctx, q, args...)
		return err
	}
	cases := []struct {
		name  string
		err   error
		state string
		typ   models.ErrorType
		code  models.ErrorCode
		msg   string
	}{
		{"23505 unique", exec("INSERT INTO probe_parent (id, code) VALUES (3, 'a')"), database.SQLStateUniqueViolation,
			models.ErrorTypeConflict, models.ErrCodeAlreadyExists, "resource already exists"},
		{"23503 foreign key", exec("INSERT INTO probe_child (id, parent_id) VALUES (1, 999)"), database.SQLStateForeignKeyViolation,
			models.ErrorTypeValidation, models.ErrCodeForeignKeyViolation, "related resource not found (invalid reference)"},
		{"23502 not null", exec("INSERT INTO probe_parent (id, note) VALUES (4, NULL)"), database.SQLStateNotNullViolation,
			models.ErrorTypeValidation, models.ErrCodeValidationFailed, "a required field is missing"},
		{"23514 check", exec("UPDATE probe_parent SET qty = -1 WHERE id = 1"), database.SQLStateCheckViolation,
			models.ErrorTypeValidation, models.ErrCodeValidationFailed, "invalid value for one of the fields"},
		{"22001 too long", exec("INSERT INTO probe_parent (id, code) VALUES (5, 'abcdefgh')"), database.SQLStateStringTooLong,
			models.ErrorTypeValidation, models.ErrCodeValidationFailed, "input text is too long for one of the fields"},
		{"22003 numeric out of range", exec("UPDATE probe_parent SET amount = 12345 WHERE id = 1"), database.SQLStateNumericOutOfRange,
			models.ErrorTypeConflict, models.ErrCodeOutOfRange, database.MsgNumericOutOfRange},
		{"22P02 invalid text", exec("SELECT 'abc'::int"), database.SQLStateInvalidTextRepr,
			models.ErrorTypeValidation, models.ErrCodeInvalidInput, "invalid value format for one of the fields"},
		{"42703 undefined column is a server bug", exec("SELECT no_such_column FROM probe_parent"), database.SQLStateUndefinedColumn,
			models.ErrorTypeInternal, models.ErrCodeInternalError, "database query execution failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireMapped(t, tc.err, tc.state, tc.typ, tc.code, tc.msg, false)
		})
	}
}

// PostgreSQL 18 reports a delete refused by an ON DELETE RESTRICT key as 23001; it maps exactly
// like 23503 (a 400, never a 500).
func TestMapDBError_RestrictViolationIsLikeForeignKey(t *testing.T) {
	t.Parallel()
	tdb := probeDB(t)
	ctx := context.Background()
	_, err := tdb.DB.ExecContext(ctx, "INSERT INTO probe_restrict (id, parent_id) VALUES (1, 2)")
	require.NoError(t, err)
	_, err = tdb.DB.ExecContext(ctx, "DELETE FROM probe_parent WHERE id = 2")
	requireMapped(t, err, database.SQLStateRestrictViolation, models.ErrorTypeValidation, models.ErrCodeForeignKeyViolation,
		"related resource not found (invalid reference)", false)
}

const msgRetryable = "database is busy, please retry"

func TestMapDBError_LockNotAvailableIsRetryable503(t *testing.T) {
	t.Parallel()
	tdb := probeDB(t)
	ctx := context.Background()
	holder, err := tdb.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback() }()
	_, err = holder.ExecContext(ctx, "SELECT 1 FROM probe_parent WHERE id = 1 FOR UPDATE")
	require.NoError(t, err)

	_, err = tdb.DB.ExecContext(ctx, "SELECT 1 FROM probe_parent WHERE id = 1 FOR UPDATE NOWAIT")
	requireMapped(t, err, database.SQLStateLockNotAvailable, models.ErrorTypeServiceUnavailable, models.ErrCodeRetryable, msgRetryable, true)
}

// A transaction that waits behind a held row with a lock_timeout ends with the retryable 503
// instead of hanging.
func TestSetLocalLockTimeout_HeldRowAnswersRetryable(t *testing.T) {
	t.Parallel()
	tdb := probeDB(t)
	ctx := context.Background()
	holder, err := tdb.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback() }()
	_, err = holder.ExecContext(ctx, "SELECT 1 FROM probe_parent WHERE id = 1 FOR UPDATE")
	require.NoError(t, err)

	tr := database.NewBunTransactor(tdb.DB)
	start := time.Now()
	err = tr.RunInTx(ctx, func(ctx context.Context) error {
		if err := database.SetLocalLockTimeout(ctx, 100*time.Millisecond); err != nil {
			return err
		}
		tx, _ := database.ExtractTx(ctx)
		_, err := tx.ExecContext(ctx, "UPDATE probe_parent SET qty = qty + 1 WHERE id = 1")
		return database.MapDBError(err)
	})
	assert.True(t, models.IsErrorType(err, models.ErrorTypeServiceUnavailable), "got %v", err)
	assert.True(t, database.IsRetryable(err))
	assert.Less(t, time.Since(start), 20*time.Second, "the wait is bounded")
}

func TestMapDBError_QueryCanceledIsRetryable(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	err := tdb.DB.RunInTx(context.Background(), nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = 50"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "SELECT pg_sleep(2)")
		return err
	})
	requireMapped(t, err, database.SQLStateQueryCanceled, models.ErrorTypeServiceUnavailable, models.ErrCodeRetryable, msgRetryable, true)
}

// A real two-transaction deadlock: each holds one row and then asks for the other's; the server
// aborts one with 40P01, mapped to the retryable 503.
func TestMapDBError_DeadlockIsRetryable(t *testing.T) {
	t.Parallel()
	tdb := probeDB(t)
	ids := [2][2]int64{{1, 2}, {2, 1}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	firstLocked := make(chan struct{}, 2)
	proceed := make(chan struct{})
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func(first, second int64) {
			errs <- tdb.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, "UPDATE probe_parent SET qty = qty + 1 WHERE id = ?", first); err != nil {
					return err
				}
				firstLocked <- struct{}{}
				<-proceed
				_, err := tx.ExecContext(ctx, "UPDATE probe_parent SET qty = qty + 1 WHERE id = ?", second)
				return err
			})
		}(ids[i][0], ids[i][1])
	}
	<-firstLocked
	<-firstLocked
	close(proceed)
	var deadlocked error
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			require.Nil(t, deadlocked, "only one transaction may be aborted")
			deadlocked = err
		}
	}
	requireMapped(t, deadlocked, database.SQLStateDeadlock, models.ErrorTypeServiceUnavailable, models.ErrCodeRetryable, msgRetryable, true)
}

func TestMapDBError_NoRowsAndUnknown(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	ctx := context.Background()
	var id int64
	// A catalog table every tree has (the core owns no table; auth's users may be removed).
	err := tdb.DB.NewSelect().TableExpr("pg_catalog.pg_class").ColumnExpr("oid::bigint").Where("oid = 0").Scan(ctx, &id)
	require.ErrorIs(t, err, sql.ErrNoRows)
	mapped := database.MapDBError(err)
	assert.True(t, models.IsErrorType(mapped, models.ErrorTypeNotFound))
	assert.NoError(t, models.NotFoundAs(nil, models.ErrorTypeForbidden, models.ErrCodeForbidden, "x"), "nil stays nil")

	_, err = tdb.DB.ExecContext(ctx, "SELECT 1 / 0")
	require.Error(t, err)
	unknown := database.MapDBError(err)
	assert.True(t, models.IsErrorType(unknown, models.ErrorTypeInternal), "an unmapped state is a 500")
	assert.NoError(t, database.MapDBError(nil))

	// NotFoundAs: a real no-row becomes the flow's refusal; anything else stays itself.
	refusal := models.NotFoundAs(mapped, models.ErrorTypeForbidden, models.ErrCodeForbidden, "access denied")
	assert.True(t, models.IsErrorType(refusal, models.ErrorTypeForbidden))
	assert.Same(t, unknown, models.NotFoundAs(unknown, models.ErrorTypeForbidden, models.ErrCodeForbidden, "access denied"))
}

// Inside a transaction a swallowed failed statement aborts it, and COMMIT of the aborted
// transaction answers NO error through bun/pgdriver while storing nothing: the reason no error is
// ever dropped (tests/dropped_error_guard_test.go).
func TestAbortedTx_CommitReturnsNilAndStoresNothing(t *testing.T) {
	t.Parallel()
	tdb := probeDB(t)
	ctx := context.Background()
	tx, err := tdb.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "UPDATE probe_parent SET qty = 7 WHERE id = 1")
	require.NoError(t, err)
	_, swallowed := tx.ExecContext(ctx, "INSERT INTO probe_parent (id, code) VALUES (9, 'a')") // 23505: the tx is aborted
	require.Error(t, swallowed)
	assert.NoError(t, tx.Commit(), "pgdriver answers no error for the COMMIT of an aborted transaction")
	var qty int
	require.NoError(t, tdb.DB.NewRaw("SELECT qty FROM probe_parent WHERE id = 1").Scan(ctx, &qty))
	assert.Equal(t, 1, qty, "and nothing was stored")
}
