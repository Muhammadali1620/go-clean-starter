package schema_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"

	"new_project/internal/core/database"
	"new_project/internal/tools/migrator"
	"new_project/internal/tools/migsum"
	"new_project/tests/internal/testutil"
)

// The shared migrator (internal/tools/migrator) after the freeze, on temporary migrations folders built from
// the real init pair (and seed, when the access module is present) plus the samples of testdata/migrations.
// The seed's own behaviour on a database is tested with the access module (tests/access).

// migLoadSafeWait bounds a wait for a fact (never a fixed sleep).
const migLoadSafeWait = 30 * time.Second

const sampleIndex = "sample_notes_note_idx"

// initTimestamp is the init migration's name in bun_migrations (its digits).
func initTimestamp(t *testing.T) string {
	t.Helper()
	return strings.SplitN(initUpName(t), "_", 2)[0]
}

// seedRowsMatch asserts the seed's inserted rows when the tree has a seed (the access module).
func seedRowsMatch(t *testing.T, db *bun.DB, res *migrator.UpResult) {
	t.Helper()
	if !res.HasSeed {
		assert.Zero(t, res.SeedRows)
		return
	}
	var n int64
	require.NoError(t, db.NewRaw("SELECT count(*) FROM permissions").Scan(context.Background(), &n))
	assert.Equal(t, n, res.SeedRows, "the seed fills the fresh permissions table")
}

func newMigrator(t *testing.T, db *bun.DB, dir string, opts migrator.Options) *migrator.Migrator {
	t.Helper()
	m, err := migrator.New(db, dir, opts)
	require.NoError(t, err)
	return m
}

func appliedNames(t *testing.T, db *bun.DB) []string {
	t.Helper()
	var names []string
	require.NoError(t, db.NewRaw("SELECT name FROM bun_migrations ORDER BY name").Scan(context.Background(), &names))
	return names
}

func hasColumn(t *testing.T, db *bun.DB, table, column string) bool {
	t.Helper()
	var n int
	require.NoError(t, db.NewRaw(`SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = ? AND column_name = ?`, table, column).Scan(context.Background(), &n))
	return n == 1
}

func hasIndex(t *testing.T, db *bun.DB, name string) bool {
	t.Helper()
	var n int
	require.NoError(t, db.NewRaw(`SELECT count(*) FROM pg_indexes WHERE schemaname = 'public' AND indexname = ?`, name).
		Scan(context.Background(), &n))
	return n == 1
}

func groupNames(g *migrate.MigrationGroup) []string {
	var names []string
	for _, m := range g.Migrations {
		names = append(names, m.String())
	}
	return names
}

// secondPool opens another pool on the test database (a second migrator process); maxConns 0 keeps the
// harness size.
func secondPool(t *testing.T, tdb *testutil.TestDB, maxConns int) *bun.DB {
	t.Helper()
	cfg := tdb.Config.Database
	db, err := database.NewPostgresDB(cfg)
	require.NoError(t, err)
	if maxConns > 0 {
		db.SetMaxOpenConns(maxConns)
		db.SetMaxIdleConns(maxConns)
	}
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	return db
}

func TestMigrations_FreshDatabase_UpDownUp(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewEmptyDB(t)
	ctx := context.Background()
	m := newMigrator(t, tdb.DB, newFrozenDir(t, true, sampleMigrations...), migrator.Options{})

	res, err := m.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{initTimestamp(t) + "_init_schema", "20270101000000_sample_notes",
		"20270101000100_sample_notes_index", "20270101000200_sample_notes_comment"}, groupNames(res.Group))
	assert.Empty(t, res.Warnings)
	seedRowsMatch(t, tdb.DB, res)
	assert.True(t, hasColumn(t, tdb.DB, "sample_notes", "note"))
	assert.True(t, hasIndex(t, tdb.DB, sampleIndex))
	first := catalogEntries(t, tdb.DB)

	group, err := m.Down(ctx, nil)
	require.NoError(t, err)
	assert.Len(t, group.Migrations, 4, "down undoes the whole group of the first up")
	assert.Empty(t, applicationTables(t, tdb.DB))
	assertNoLeftoverObjects(t, tdb.DB)

	res, err = m.Up(ctx)
	require.NoError(t, err)
	assert.Len(t, res.Group.Migrations, 4)
	seedRowsMatch(t, tdb.DB, res) // the seed runs again after the rebuild
	assert.Empty(t, diffCatalogs(first, catalogEntries(t, tdb.DB)), "the second up rebuilds the same schema")
}

// TestMigrations_TwoMigratorsAtOnce: two migrators (two pools, like a deploy and a hand run) on one database:
// exactly one runs; the other fails at once with the message, while the first still holds the lock.
func TestMigrations_TwoMigratorsAtOnce(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewEmptyDB(t)
	ctx := context.Background()
	dir := newFrozenDir(t, true, sampleMigrations...)
	pools := []*bun.DB{tdb.DB, secondPool(t, tdb, 0)}

	loserDone := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	held, heldInTime := 0, 0
	afterLock := func() {
		mu.Lock()
		held++
		mu.Unlock()
		select {
		case <-loserDone:
			mu.Lock()
			heldInTime++
			mu.Unlock()
		case <-time.After(migLoadSafeWait):
		}
	}
	errs := testutil.RunConcurrently(2, func(i int) error {
		m, err := migrator.New(pools[i], dir, migrator.Options{AfterLockForTests: afterLock})
		if err != nil {
			return err
		}
		_, err = m.Up(ctx)
		if err != nil {
			once.Do(func() { close(loserDone) })
		}
		return err
	})

	var failed []error
	for _, err := range errs {
		if err != nil {
			failed = append(failed, err)
		}
	}
	require.Len(t, failed, 1, "exactly one migrator runs: %v", errs)
	assert.True(t, errors.Is(failed[0], migrator.ErrLocked), "got %v", failed[0])
	assert.Contains(t, failed[0].Error(), "another migrator is running on database "+tdb.Name)
	assert.Contains(t, failed[0].Error(), "wait for it to end, then run again")
	assert.Equal(t, 1, held, "only the winner holds the lock")
	assert.Equal(t, 1, heldInTime, "the loser failed while the winner still held the lock (it never waited)")
	assert.Equal(t, []string{initTimestamp(t), "20270101000000", "20270101000100", "20270101000200"}, appliedNames(t, tdb.DB))

	// The lock was released: a third run takes it.
	res, err := newMigrator(t, tdb.DB, dir, migrator.Options{}).Up(ctx)
	require.NoError(t, err)
	assert.True(t, res.Group.IsZero())
}

// TestMigrations_FailedMigrationNotRecorded: bun marks a migration applied before running it unless told
// otherwise; a failed file must stay pending so the next up runs it again.
func TestMigrations_FailedMigrationNotRecorded(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewEmptyDB(t)
	ctx := context.Background()
	dir := newFrozenDir(t, true, sampleMigrations...)
	const failing = "20270301000000_failing"
	writeMigFile(t, dir, failing+".tx.up.sql", "SET LOCAL lock_timeout = '5s';\nALTER TABLE no_such_table ADD COLUMN IF NOT EXISTS x int;\n")
	writeMigFile(t, dir, failing+".tx.down.sql", "SET LOCAL lock_timeout = '5s';\n")
	m := newMigrator(t, tdb.DB, dir, migrator.Options{DevLike: true})

	_, err := m.Up(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "20270301000000")
	assert.NotContains(t, appliedNames(t, tdb.DB), "20270301000000", "a failed migration is not recorded")
	assert.Contains(t, appliedNames(t, tdb.DB), "20270101000200", "the files before it are")

	writeMigFile(t, dir, failing+".tx.up.sql", "SET LOCAL lock_timeout = '5s';\nALTER TABLE sample_notes ADD COLUMN IF NOT EXISTS fixed int;\n")
	res, err := m.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{failing}, groupNames(res.Group), "the fixed file runs on the next up")
	assert.True(t, hasColumn(t, tdb.DB, "sample_notes", "fixed"))
}

func TestMigrations_AfterFreeze_RefusesEditedFile(t *testing.T) {
	t.Parallel()
	for _, devLike := range []bool{true, false} {
		tdb := testutil.NewEmptyDB(t)
		ctx := context.Background()
		dir := newFrozenDir(t, true, sampleMigrations...)
		m := newMigrator(t, tdb.DB, dir, migrator.Options{DevLike: devLike})
		_, err := m.Up(ctx)
		require.NoError(t, err)
		before := catalogEntries(t, tdb.DB)
		applied := appliedNames(t, tdb.DB)

		writeMigFile(t, dir, "20270101000000_sample_notes.tx.down.sql", "SET LOCAL lock_timeout = '5s';\nSELECT 1;\n")
		_, err = m.Up(ctx)
		require.Error(t, err, "devLike=%t", devLike)
		assert.Contains(t, err.Error(), migsum.EditedMessage)
		_, err = m.Down(ctx, nil)
		require.Error(t, err, "down refuses too (devLike=%t)", devLike)
		assert.Contains(t, err.Error(), migsum.EditedMessage)
		assert.Equal(t, applied, appliedNames(t, tdb.DB))
		assert.Empty(t, diffCatalogs(before, catalogEntries(t, tdb.DB)), "nothing changed")
	}
}

// TestMigrations_Down_RefusesOrphanInLastGroup: bun computes the last group over the files it finds; an
// applied file renamed away (a lane renaming its unpinned pair) would make down skip that group and undo an
// older one. The migrator refuses instead and names the migration.
func TestMigrations_Down_RefusesOrphanInLastGroup(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewEmptyDB(t)
	ctx := context.Background()
	dir := newFrozenDir(t, true, sampleMigrations...)
	m := newMigrator(t, tdb.DB, dir, migrator.Options{DevLike: true})
	_, err := m.Up(ctx)
	require.NoError(t, err)
	unpinnedPair(t, dir)
	// bun discovers the files when the migrator is made (one per cmd/migrator run): a new one sees new files.
	res, err := newMigrator(t, tdb.DB, dir, migrator.Options{DevLike: true}).Up(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), res.Group.ID)

	for _, suffix := range []string{".tx.up.sql", ".tx.down.sql"} {
		require.NoError(t, os.Rename(filepath.Join(dir, "20270401000000_unpinned"+suffix),
			filepath.Join(dir, "20270501000000_unpinned"+suffix)))
	}
	before := appliedNames(t, tdb.DB)
	m = newMigrator(t, tdb.DB, dir, migrator.Options{DevLike: true})
	_, err = m.Down(ctx, func(*migrate.MigrationGroup) error {
		t.Error("down must refuse before it asks")
		return nil
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "migration 20270401000000 (group 2) is applied but its file is gone")
	assert.Equal(t, before, appliedNames(t, tdb.DB), "nothing was rolled back")
	assert.True(t, hasColumn(t, tdb.DB, "sample_notes", "note"), "the older group stays")
}

// unpinnedPair adds a newer pair that the sum does not list yet (a worker's file before migsum add).
func unpinnedPair(t *testing.T, dir string) {
	t.Helper()
	writeMigFile(t, dir, "20270401000000_unpinned.tx.up.sql", "SET LOCAL lock_timeout = '5s';\nALTER TABLE sample_notes ADD COLUMN IF NOT EXISTS unpinned int;\n")
	writeMigFile(t, dir, "20270401000000_unpinned.tx.down.sql", "SET LOCAL lock_timeout = '5s';\nALTER TABLE sample_notes DROP COLUMN IF EXISTS unpinned;\n")
}

func TestMigrations_DevLike_UnpinnedNewerAppliesWithWarning(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewEmptyDB(t)
	ctx := context.Background()
	dir := newFrozenDir(t, true, sampleMigrations...)
	unpinnedPair(t, dir)

	res, err := newMigrator(t, tdb.DB, dir, migrator.Options{DevLike: true}).Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"20270401000000_unpinned.tx.down.sql: not pinned yet: run go run ./cmd/tools/migsum add when final",
		"20270401000000_unpinned.tx.up.sql: not pinned yet: run go run ./cmd/tools/migsum add when final",
	}, res.Warnings)
	assert.True(t, hasColumn(t, tdb.DB, "sample_notes", "unpinned"))

	problems, err := migsum.Check(dir)
	require.NoError(t, err)
	requireProblem(t, problems, "20270401000000_unpinned.tx.up.sql", migsum.UnlistedMessage)
}

func TestMigrations_DevLike_RefusesUnpinnedOlder(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewEmptyDB(t)
	dir := newFrozenDir(t, true, sampleMigrations...)
	writeMigFile(t, dir, "20260601000000_older.tx.up.sql", "SET LOCAL lock_timeout = '5s';\n")
	writeMigFile(t, dir, "20260601000000_older.tx.down.sql", "SET LOCAL lock_timeout = '5s';\n")

	_, err := newMigrator(t, tdb.DB, dir, migrator.Options{DevLike: true}).Up(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "20260601000000_older.tx.up.sql")
	assert.Contains(t, err.Error(), migsum.OrderMessage)
	assert.Empty(t, applicationTables(t, tdb.DB), "nothing ran")
}

func TestMigrations_ProductionLike_RefusesUnpinned(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewEmptyDB(t)
	ctx := context.Background()
	dir := newFrozenDir(t, true, sampleMigrations...)
	m := newMigrator(t, tdb.DB, dir, migrator.Options{DevLike: false})
	_, err := m.Up(ctx)
	require.NoError(t, err)
	before := catalogEntries(t, tdb.DB)
	applied := appliedNames(t, tdb.DB)

	unpinnedPair(t, dir)
	_, err = m.Up(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "20270401000000_unpinned.tx.up.sql: "+migsum.UnlistedMessage)
	assert.Equal(t, applied, appliedNames(t, tdb.DB))
	assert.Empty(t, diffCatalogs(before, catalogEntries(t, tdb.DB)), "the database is unchanged")
	assert.False(t, hasColumn(t, tdb.DB, "sample_notes", "unpinned"))
}

// TestMigrations_NonTxLockTimeoutDoesNotLeak: a non-transactional file sets lock_timeout for its session on a
// pooled connection; the migrator resets it, so no connection of the pool keeps it after the run (later
// files and the seed start from the server default).
func TestMigrations_NonTxLockTimeoutDoesNotLeak(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewEmptyDB(t)
	ctx := context.Background()
	db := secondPool(t, tdb, 2) // the lock connection + one working connection
	var defaultTimeout string
	require.NoError(t, db.NewRaw("SELECT reset_val FROM pg_settings WHERE name = 'lock_timeout'").Scan(ctx, &defaultTimeout))

	res, err := newMigrator(t, db, newFrozenDir(t, true, sampleMigrations...), migrator.Options{}).Up(ctx)
	require.NoError(t, err)
	require.Len(t, res.Group.Migrations, 4)

	conns := make([]bun.Conn, 2)
	for i := range conns {
		c, err := db.Conn(ctx)
		require.NoError(t, err)
		conns[i] = c
	}
	for i, c := range conns {
		var got string
		require.NoError(t, c.QueryRowContext(ctx, "SELECT setting FROM pg_settings WHERE name = 'lock_timeout'").Scan(&got))
		assert.Equal(t, defaultTimeout, got, "pool connection %d keeps a migration's lock_timeout", i)
	}
	for _, c := range conns {
		require.NoError(t, c.Close())
	}
}

// A migration file that holds no statement (only blank and "--" lines) runs as an empty file: the init
// migration of a tree without the auth and access modules is all comments, and PostgreSQL refuses a
// comments-only query as empty. Up records it, down undoes it.
func TestMigrations_StatementlessFileRunsAsEmpty(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewEmptyDB(t)
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "migrations")
	up := initUpName(t)
	writeMigFile(t, dir, up, "-- The init migration.\n\n-- >>> module: gone\n   -- indented comment\n-- <<< module: gone\n")
	writeMigFile(t, dir, strings.Replace(up, ".up.sql", ".down.sql", 1), "-- The down script.\n")
	m := newMigrator(t, tdb.DB, dir, migrator.Options{DevLike: true})

	res, err := m.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{initTimestamp(t) + "_init_schema"}, groupNames(res.Group))
	assert.Equal(t, []string{initTimestamp(t)}, appliedNames(t, tdb.DB))
	assert.Empty(t, applicationTables(t, tdb.DB))

	group, err := m.Down(ctx, nil)
	require.NoError(t, err)
	assert.Len(t, group.Migrations, 1)
	assert.Empty(t, appliedNames(t, tdb.DB))
}

// HasStatement: only blank and "--" lines are no statement; anything else (a block comment included) is.
func TestMigrations_HasStatement(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		"":                               false,
		"\n  \n\t\n":                     false,
		"-- a\n\n   -- b\n--bun:split\n": false,
		"SELECT 1":                       true,
		"-- a\nCREATE TABLE x ();\n":     true,
		"/* only a block comment */":     true,
		"  ;":                            true,
	} {
		assert.Equal(t, want, migrator.HasStatement(text), "%q", text)
	}
}
