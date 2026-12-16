package testutil

import (
	"errors"
	"slices"
	"testing"

	"github.com/uptrace/bun/driver/pgdriver"
)

// HasSQLState reports whether err is (or wraps) a PostgreSQL error with one of the given states.
func HasSQLState(err error, states ...string) bool {
	var pgErr pgdriver.Error
	return errors.As(err, &pgErr) && slices.Contains(states, pgErr.Field('C'))
}

// AssertSQLState fails the test unless err carries the SQLSTATE state.
func AssertSQLState(t testing.TB, err error, state string) {
	t.Helper()
	if !HasSQLState(err, state) {
		t.Fatalf("expected SQLSTATE %s, got %v", state, err)
	}
}
