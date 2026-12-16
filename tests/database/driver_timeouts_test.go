package database_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/driver/pgdriver"

	"new_project/internal/core/config"
	"new_project/internal/core/database"
	"new_project/tests/internal/testutil"
)

// The driver and server timeouts of database.NewPostgresDB, and the UTC session check.

// openWith opens a second pool on tdb's database with the given settings (one connection, so
// "the same connection" is checkable).
func openWith(t *testing.T, tdb *testutil.TestDB, mutate func(*config.DatabaseConfig)) (*bun.DB, error) {
	t.Helper()
	cfg := tdb.Config.Database
	cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
	mutate(&cfg)
	db, err := database.NewPostgresDB(cfg)
	if err == nil {
		t.Cleanup(func() { _ = db.Close() })
	}
	return db, err
}

func sqlState(err error) string {
	var pgErr pgdriver.Error
	if errors.As(err, &pgErr) {
		return pgErr.Field('C')
	}
	return ""
}

func backendPID(t *testing.T, db *bun.DB) int {
	t.Helper()
	var pid int
	require.NoError(t, db.NewRaw("SELECT pg_backend_pid()").Scan(context.Background(), &pid))
	return pid
}

func TestProductionConstructorSetsTheDefaultStatementTimeout(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	var got string
	require.NoError(t, tdb.DB.NewRaw("SHOW statement_timeout").Scan(context.Background(), &got))
	assert.Equal(t, "45s", got, "every connection carries the built-in server-side default")

	// The migrator opts out.
	db, err := openWith(t, tdb, func(c *config.DatabaseConfig) { c.StatementTimeoutSeconds = 0 })
	require.NoError(t, err)
	require.NoError(t, db.NewRaw("SHOW statement_timeout").Scan(context.Background(), &got))
	assert.Equal(t, "0", got)
}

// TestStatementOverTheDefaultEndsWith57014: a runaway statement ends with the server's clean error
// (retryable 57014) and the pool serves the next query (pgdriver itself retires a connection after a
// 57014, so the backend may change; the point is that the client never timed out first).
func TestStatementOverTheDefaultEndsWith57014(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	db, err := openWith(t, tdb, func(c *config.DatabaseConfig) {
		c.StatementTimeoutSeconds = 1
		c.ReadTimeoutSeconds = 10
	})
	require.NoError(t, err)

	start := time.Now()
	_, err = db.ExecContext(context.Background(), "SELECT pg_sleep(8)")
	require.Error(t, err)
	assert.Equal(t, database.SQLStateQueryCanceled, sqlState(err), "the server ends the statement: %v", err)
	assert.Less(t, time.Since(start), 5*time.Second)

	assert.NotZero(t, backendPID(t, db), "the pool serves the next query")
}

// TestExplicitSetLocalBeatsTheDefault: a SET LOCAL bound below the default still wins.
func TestExplicitSetLocalBeatsTheDefault(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	db, err := openWith(t, tdb, func(c *config.DatabaseConfig) { c.StatementTimeoutSeconds = 40 })
	require.NoError(t, err)
	err = db.RunInTx(context.Background(), nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = 200"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "SELECT pg_sleep(8)")
		return err
	})
	require.Error(t, err)
	assert.Equal(t, database.SQLStateQueryCanceled, sqlState(err))
}

// TestReadTimeoutBelowTheServerBoundCutsTheConnection documents the hazard the timeout chain
// removes: with a driver read timeout shorter than the server-side bound the CLIENT gives up first
// (no SQLSTATE), which is what pgdriver's 10 s default does to any longer bound.
func TestReadTimeoutBelowTheServerBoundCutsTheConnection(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	db, err := openWith(t, tdb, func(c *config.DatabaseConfig) {
		c.StatementTimeoutSeconds = 0
		c.ReadTimeoutSeconds = 1
	})
	require.NoError(t, err)
	_, err = db.ExecContext(context.Background(), "SELECT pg_sleep(4)")
	require.Error(t, err)
	assert.Empty(t, sqlState(err), "a client-side cut carries no SQLSTATE: %v", err)
}

func TestSessionTimeZoneMustBeUTC(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	alter := func(zone string) {
		_, err := tdb.DB.ExecContext(context.Background(), "ALTER DATABASE "+tdb.Name+" SET TimeZone = '"+zone+"'")
		require.NoError(t, err)
	}
	for _, zone := range []string{"UTC", "Etc/UTC"} {
		alter(zone)
		_, err := openWith(t, tdb, func(*config.DatabaseConfig) {})
		assert.NoError(t, err, zone)
	}
	for _, zone := range []string{"Europe/Moscow", "America/New_York", "GMT", "Asia/Tashkent"} {
		alter(zone)
		_, err := openWith(t, tdb, func(*config.DatabaseConfig) {})
		require.Error(t, err, zone)
		assert.Contains(t, err.Error(), "UTC")
		assert.NotContains(t, err.Error(), zone, "the error does not echo the zone")
	}
}
