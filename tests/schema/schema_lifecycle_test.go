package schema_test

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"new_project/tests/internal/testutil"
)

// bunBookkeepingTables are owned by the bun migrator and survive a rollback.
var bunBookkeepingTables = map[string]bool{"bun_migrations": true, "bun_migration_locks": true}

func publicTables(t *testing.T, db *bun.DB) []string {
	t.Helper()
	var tables []string
	require.NoError(t, db.NewRaw(
		"SELECT table_name FROM information_schema.tables WHERE table_schema = 'public' ORDER BY table_name",
	).Scan(context.Background(), &tables))
	return tables
}

func applicationTables(t *testing.T, db *bun.DB) []string {
	t.Helper()
	var app []string
	for _, name := range publicTables(t, db) {
		if !bunBookkeepingTables[name] {
			app = append(app, name)
		}
	}
	sort.Strings(app)
	return app
}

// TestSchemaLifecycle verifies the migrations on a fresh database: up, the init up script once
// more (a second application changes nothing), down, the down script once more (idempotent too),
// up again (the same schema).
func TestSchemaLifecycle(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewEmptyDB(t)
	ctx := context.Background()

	group, err := testutil.MigrateUp(ctx, tdb.DB)
	require.NoError(t, err)
	require.False(t, group.IsZero(), "a fresh database must have migrations to apply")
	firstUp := applicationTables(t, tdb.DB)
	upName := initUpName(t)
	if createLines(readMigration(t, upName)) > 0 {
		require.NotEmpty(t, firstUp, "the init file creates objects, so up creates tables")
	}
	firstCatalog := catalogEntries(t, tdb.DB)

	require.NoError(t, execScript(ctx, tdb.DB, readMigration(t, upName)), "the init up script runs twice")
	diff := diffCatalogs(firstCatalog, catalogEntries(t, tdb.DB))
	require.Empty(t, diff, "a second up changed:\n%s", strings.Join(diff, "\n"))

	group, err = testutil.MigrateDown(ctx, tdb.DB)
	require.NoError(t, err)
	require.False(t, group.IsZero())
	assert.Empty(t, applicationTables(t, tdb.DB), "down must remove every application table")
	assertNoLeftoverObjects(t, tdb.DB)
	require.NoError(t, execScript(ctx, tdb.DB, readMigration(t, strings.TrimSuffix(upName, ".up.sql")+".down.sql")),
		"the down script runs twice")

	group, err = testutil.MigrateUp(ctx, tdb.DB)
	require.NoError(t, err)
	require.False(t, group.IsZero())
	assert.Equal(t, firstUp, applicationTables(t, tdb.DB), "the second up must recreate the same tables")
	diff = diffCatalogs(firstCatalog, catalogEntries(t, tdb.DB))
	assert.Empty(t, diff, "up after down recreates the same schema:\n%s", strings.Join(diff, "\n"))
}

// assertNoLeftoverObjects verifies that after a rollback no functions (they survive DROP TABLE
// and must be dropped explicitly by the down script), no triggers and no custom types of ours
// remain in the public schema.
func assertNoLeftoverObjects(t *testing.T, db *bun.DB) {
	t.Helper()
	ctx := context.Background()

	var functions []string
	require.NoError(t, db.NewRaw(`
		SELECT p.proname FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'public'`).Scan(ctx, &functions))
	assert.Empty(t, functions, "down must drop every function (DROP TABLE does not)")

	var triggers []string
	require.NoError(t, db.NewRaw(`
		SELECT t.tgname FROM pg_trigger t
		JOIN pg_class c ON c.oid = t.tgrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND NOT t.tgisinternal`).Scan(ctx, &triggers))
	assert.Empty(t, triggers, "down must leave no triggers behind")

	var types []string
	require.NoError(t, db.NewRaw(`
		SELECT t.typname FROM pg_type t
		JOIN pg_namespace n ON n.oid = t.typnamespace
		WHERE n.nspname = 'public' AND t.typtype IN ('e', 'd', 'r')`).Scan(ctx, &types))
	assert.Empty(t, types, "down must leave no enum/domain/range types behind")
}
