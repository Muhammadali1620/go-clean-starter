package testutil

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/driver/pgdriver"
)

// The admin connection must outlive pgdriver's default read timeout: a DROP DATABASE queued behind the
// server's immediate checkpoints used to fail with "i/o timeout" after it although its context allowed more.
func TestAdminDB_OutlivesDriverDefaultReadTimeout(t *testing.T) {
	t.Parallel()
	h := currentHarness(t)
	wait := pgdriver.NewConnector().Config().ReadTimeout + time.Second

	ctx, cancel := context.WithTimeout(context.Background(), harnessStatementTimeout)
	defer cancel()
	_, err := h.adminDB.ExecContext(ctx, "SELECT pg_sleep(?)", wait.Seconds())
	require.NoError(t, err, "a %s statement on the admin connection must succeed within the harness deadline", wait)
}

func TestAdminDB_ContextDeadlineStillBounds(t *testing.T) {
	t.Parallel()
	h := currentHarness(t)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := h.adminDB.ExecContext(ctx, "SELECT pg_sleep(5)")
	require.Error(t, err, "a statement that outlives its context must fail")
	assert.Less(t, time.Since(start), 2*time.Second, "the context deadline, not the socket timeout, ends the wait")

	// The broken connection is discarded: the pool keeps working.
	var one int
	require.NoError(t, h.adminDB.NewRaw("SELECT 1").Scan(context.Background(), &one))
	assert.Equal(t, 1, one)
}

func TestNewAdminDB_SocketTimeoutsCoverHarnessDeadlines(t *testing.T) {
	h := currentHarness(t)
	conf := pgdriver.NewConnector(adminConnectorOptions(h.cfg.Database)...).Config()

	assert.Equal(t, maintenanceDB, conf.Database)
	for _, d := range []time.Duration{harnessStatementTimeout, templateBuildTimeout} {
		assert.GreaterOrEqual(t, conf.ReadTimeout, d)
		assert.GreaterOrEqual(t, conf.WriteTimeout, d)
	}
}

// A refused name never reaches SQL on any create/drop path: the harness has no admin connection, so any
// statement would panic.
func TestCreateDropDatabase_NameGuardBeforeAnySQL(t *testing.T) {
	const dev = "app_db"
	h := &harness{devName: dev}
	ctx := context.Background()

	for _, name := range []string{dev, "postgres", "template1", "xapp_test_1", "app_test_1; DROP DATABASE x", "APP_TEST_1"} {
		assert.ErrorContains(t, h.createDatabase(ctx, name, "template0"), "refusing", name)
		assert.ErrorContains(t, h.dropDatabase(ctx, name), "refusing", name)

		terminated, err := h.terminateCreate(ctx, name, 1)
		assert.ErrorContains(t, err, "refusing", name)
		assert.False(t, terminated)

		terminated, err = h.cleanupFailedCreate(name, 1)
		assert.ErrorContains(t, err, "refusing", name)
		assert.False(t, terminated)
	}
	assert.ErrorContains(t, (&harness{devName: "app_test_dev"}).dropDatabase(ctx, "app_test_dev"), "application database")
}

func TestDropDatabase_GenuineErrorReturned(t *testing.T) {
	h := currentHarness(t)
	closed, err := newAdminDB(h.cfg.Database)
	require.NoError(t, err)
	require.NoError(t, closed.Close())

	broken := &harness{adminDB: closed, devName: h.devName}
	err = broken.dropDatabase(context.Background(), "app_test_0_0_1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to drop database app_test_0_0_1")
}

func TestLikePrefix(t *testing.T) {
	assert.Equal(t, `CREATE DATABASE "app\_test\_1\_2\_3"%`, likePrefix(`CREATE DATABASE "app_test_1_2_3"`))
	assert.Equal(t, `a\%b\\c%`, likePrefix(`a%b\c`))
}

func TestCleanupTiming_OptIn(t *testing.T) {
	t.Setenv(envTestCleanupTiming, "")
	assert.False(t, cleanupTimingFromEnv())
	t.Setenv(envTestCleanupTiming, "0")
	assert.False(t, cleanupTimingFromEnv())
	t.Setenv(envTestCleanupTiming, "1")
	assert.True(t, cleanupTimingFromEnv())

	rec := &logRecorder{TB: t}
	logCleanupTiming(rec, false, "app_test_1_2_3", time.Second)
	assert.Empty(t, rec.lines)
	logCleanupTiming(rec, true, "app_test_1_2_3", 1500*time.Millisecond)
	assert.Equal(t, []string{"testutil: cleanup drop app_test_1_2_3 took 1.5s"}, rec.lines)
}

func TestHarnessTiming_OptIn(t *testing.T) {
	t.Setenv(envTestHarnessTiming, "")
	assert.False(t, harnessTimingFromEnv())
	t.Setenv(envTestHarnessTiming, "0")
	assert.False(t, harnessTimingFromEnv())
	t.Setenv(envTestHarnessTiming, "1")
	assert.True(t, harnessTimingFromEnv())

	ready := time.Unix(100, 0)
	d := dbTiming{templateWait: 2 * time.Second, mutexWait: 3 * time.Millisecond,
		create: 40 * time.Millisecond, open: 5 * time.Millisecond, ready: ready}
	rec := &logRecorder{TB: t}
	logHarnessTiming(rec, false, "app_test_1_2_3", d, ready.Add(time.Second), time.Second)
	assert.Empty(t, rec.lines)
	logHarnessTiming(rec, true, "app_test_1_2_3", d, ready.Add(1250*time.Millisecond), 1500*time.Millisecond)
	assert.Equal(t, []string{"testutil: harness timing db=app_test_1_2_3 tpl_ms=2000.0 mutex_ms=3.0 " +
		"create_ms=40.0 open_ms=5.0 use_ms=1250.0 drop_ms=1500.0"}, rec.lines)
}

type logRecorder struct {
	testing.TB
	lines []string
}

func (r *logRecorder) Logf(format string, args ...any) {
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
}

// Concurrent clones of one process all get dropped through the small admin pool.
func TestNewTestDB_ConcurrentClonesAllDropped(t *testing.T) {
	t.Parallel()
	h := currentHarness(t)
	n := 2 * len(h.lanes.keys) // twice the tests this process runs at once

	var mu sync.Mutex
	var names []string
	t.Run("group", func(t *testing.T) {
		for i := range n {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				tdb := NewTestDB(t)
				mu.Lock()
				names = append(names, tdb.Name)
				mu.Unlock()
			})
		}
	})

	require.Len(t, names, n)
	var left []string
	require.NoError(t, h.adminDB.NewRaw("SELECT datname FROM pg_database WHERE datname IN (?)", bun.In(names)).
		Scan(context.Background(), &left))
	assert.Empty(t, left, "every clone must be dropped once its test has finished")
}

// blockedCreate is a CREATE DATABASE held on the server by a lock while its client may already have given up:
// COMMENT ON DATABASE takes ShareUpdateExclusiveLock on src, which conflicts with CREATE's ShareLock.
type blockedCreate struct {
	h      *harness
	src    string
	locker *bun.DB
	tx     bun.Tx
}

func newBlockedCreate(t *testing.T) *blockedCreate {
	t.Helper()
	h := currentHarness(t)
	ctx := context.Background()

	src := h.nextCloneName()
	require.NoError(t, h.createDatabase(ctx, src, "template0"))
	t.Cleanup(func() { assert.NoError(t, h.dropDatabase(context.Background(), src)) })

	locker, err := newAdminDB(h.cfg.Database)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, locker.Close()) })

	tx, err := locker.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(ctx, "COMMENT ON DATABASE ? IS 't1 lock'", bun.Ident(src))
	require.NoError(t, err)

	return &blockedCreate{h: h, src: src, locker: locker, tx: tx}
}

// release lets a CREATE still waiting on the lock proceed.
func (b *blockedCreate) release(t *testing.T) {
	t.Helper()
	require.NoError(t, b.tx.Rollback())
}

func (b *blockedCreate) dbExists(t *testing.T, name string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, b.h.adminDB.NewRaw("SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = ?)", name).
		Scan(context.Background(), &exists))
	return exists
}

func (b *blockedCreate) activeCreates(t *testing.T, name string) int {
	t.Helper()
	prefix := b.h.adminDB.QueryGen().FormatQuery("CREATE DATABASE ?", bun.Ident(name))
	var n int
	require.NoError(t, b.h.adminDB.NewRaw(
		`SELECT count(*) FROM pg_stat_activity WHERE state = ? AND query LIKE ? ESCAPE '\'`,
		pgStateActive, likePrefix(prefix)).Scan(context.Background(), &n))
	return n
}

// activeCreatesOn is activeCreates on a dedicated connection. A poll with a bound must not queue
// for the harness's shared admin pool (2 connections): under the full parallel suite other
// packages' CREATE / DROP DATABASE hold it for seconds (a measurement: 0.28-1.18 s of pool wait
// against a 2.5 ms query, and more than the 10 s bound in the failing runs).
func (b *blockedCreate) activeCreatesOn(t *testing.T, conn *sql.Conn, name string) int {
	t.Helper()
	prefix := b.h.adminDB.QueryGen().FormatQuery("CREATE DATABASE ?", bun.Ident(name))
	var n int
	require.NoError(t, conn.QueryRowContext(context.Background(),
		`SELECT count(*) FROM pg_stat_activity WHERE state = $1 AND query LIKE $2 ESCAPE '\'`,
		pgStateActive, likePrefix(prefix)).Scan(&n))
	return n
}

// The client gives up while the server still runs the CREATE: the cleanup terminates that backend, so the
// database never appears, even after the lock that held the CREATE is released.
// Not parallel: the short deadline must expire on the server-side lock wait, not while waiting for the clone
// mutex or an admin pool connection held by parallel tests (pgdriver honours deadlines, not cancellation).
func TestCreateDatabase_ClientTimeoutWhileServerRunsLeavesNoDB(t *testing.T) {
	b := newBlockedCreate(t)
	dst := b.h.nextCloneName()
	t.Cleanup(func() { assert.NoError(t, b.h.dropDatabase(context.Background(), dst)) })

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := b.h.createDatabase(ctx, dst, b.src)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cleanup: terminated=true, err=<nil>")
	assert.Zero(t, b.activeCreates(t, dst), "the server-side CREATE must be gone")

	b.release(t)
	assert.Never(t, func() bool { return b.dbExists(t, dst) }, time.Second, 50*time.Millisecond,
		"a terminated CREATE must never commit")
}

// The reply of a committed CREATE was lost: the cleanup finds no running statement and drops the database.
func TestCleanupFailedCreate_DropsCommittedDatabase(t *testing.T) {
	t.Parallel()
	h := currentHarness(t)
	name := h.nextCloneName()
	require.NoError(t, h.createDatabase(context.Background(), name, "template0"))

	var self int
	require.NoError(t, h.adminDB.NewRaw("SELECT pg_backend_pid()").Scan(context.Background(), &self))
	terminated, err := h.cleanupFailedCreate(name, self)
	require.NoError(t, err)
	assert.False(t, terminated)

	var exists bool
	require.NoError(t, h.adminDB.NewRaw("SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = ?)", name).
		Scan(context.Background(), &exists))
	assert.False(t, exists)
}

// terminateCreate never terminates a session that is not running CREATE DATABASE for exactly that name,
// whatever pid it is given.
func TestCleanupFailedCreate_NeverTerminatesNonMatchingSession(t *testing.T) {
	t.Parallel()
	b := newBlockedCreate(t)
	ctx := context.Background()

	// A: a CREATE blocked on the server. B differs from A only where B has '_', which LIKE would match as a
	// wildcard without escaping.
	base := b.h.nextCloneName()
	nameA, nameB := base+"x9", base+"_9"
	t.Cleanup(func() { assert.NoError(t, b.h.dropDatabase(context.Background(), nameA)) })

	other, err := newAdminDB(b.h.cfg.Database)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, other.Close()) })

	createConn, err := other.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = createConn.Close() })
	// The poll's own connection (its own pool: other's two connections are the CREATE and the idle
	// session below), taken before the CREATE starts.
	pollDB, err := newAdminDB(b.h.cfg.Database)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, pollDB.Close()) })
	pollConn, err := pollDB.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pollConn.Close() })
	var pidA int
	require.NoError(t, createConn.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pidA))
	createDone := make(chan error, 1)
	go func() {
		_, err := createConn.ExecContext(ctx, createDatabaseQuery, bun.Ident(nameA), bun.Ident(b.src))
		createDone <- err
	}()
	require.Eventually(t, func() bool { return b.activeCreatesOn(t, pollConn.Conn, nameA) == 1 }, 10*time.Second, 20*time.Millisecond)

	// An idle session and one busy with another statement.
	idleConn, err := other.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = idleConn.Close() })
	var idlePID int
	require.NoError(t, idleConn.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&idlePID))

	for _, tc := range []struct {
		desc string
		name string
		pid  int
	}{
		{"idle session, our name", nameA, idlePID},
		{"the CREATE's pid, a wildcard-sibling name", nameB, pidA},
		{"the CREATE's pid, an unrelated name", base + "_other", pidA},
		{"a pid that does not exist", nameA, 1 << 30},
	} {
		terminated, err := b.h.terminateCreate(ctx, tc.name, tc.pid)
		require.NoError(t, err, tc.desc)
		assert.False(t, terminated, tc.desc)
	}

	assert.Equal(t, 1, b.activeCreatesOn(t, pollConn.Conn, nameA), "the blocked CREATE must still be running")
	var one int
	require.NoError(t, idleConn.QueryRowContext(ctx, "SELECT 1").Scan(&one), "the idle session must be alive")

	// The exact match terminates it, and the CREATE never commits.
	terminated, err := b.h.terminateCreate(ctx, nameA, pidA)
	require.NoError(t, err)
	assert.True(t, terminated)
	select {
	case err := <-createDone:
		require.Error(t, err, "the terminated CREATE must fail")
		var pgErr pgdriver.Error
		if errors.As(err, &pgErr) {
			assert.Equal(t, "57P01", pgErr.Field('C'), "admin_shutdown: terminated by pg_terminate_backend")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the terminated CREATE did not return")
	}
	b.release(t)
	assert.Never(t, func() bool { return b.dbExists(t, nameA) }, time.Second, 50*time.Millisecond)
}
