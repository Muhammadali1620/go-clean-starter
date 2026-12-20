package access_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/tools/migrator"
	"new_project/internal/tools/migsum"
	"new_project/tests/internal/testutil"
)

// TestPermissionsSeed_IsRepeatable: the seed is no bun migration (no numbered file of it, so no
// bun_migrations row pins it), it lives at the repeatable path and it is idempotent.
func TestPermissionsSeed_IsRepeatable(t *testing.T) {
	t.Parallel()
	migrations, err := testutil.DiscoverMigrations()
	require.NoError(t, err)
	for _, m := range migrations.Sorted() {
		assert.NotContains(t, m.Comment, "seed", "the permissions seed must not be a numbered migration: %s", m.String())
	}
	dir, err := testutil.MigrationsDir()
	require.NoError(t, err)
	raw, err := os.ReadFile(migsum.SeedPath(dir))
	require.NoError(t, err)
	assert.Contains(t, string(raw), "INSERT INTO permissions (code, description)")
	assert.Contains(t, string(raw), "WHERE NOT EXISTS (SELECT 1 FROM permissions p WHERE p.code = v.code)",
		"a repeat run must not draw ids from the sequence for existing codes")
	assert.True(t, strings.HasSuffix(strings.TrimSpace(string(raw)), "ON CONFLICT (code) DO NOTHING;"),
		"the seed runs on every up: it must be idempotent")
}

// copyMigrations copies the real init pair and the seed into a temp folder (a tree the test may edit).
func copyMigrations(t *testing.T) string {
	t.Helper()
	src, err := testutil.MigrationsDir()
	require.NoError(t, err)
	dir := filepath.Join(t.TempDir(), "migrations")
	matches, err := filepath.Glob(filepath.Join(src, "*_init_schema.*.sql"))
	require.NoError(t, err)
	require.Len(t, matches, 2)
	matches = append(matches, migsum.SeedPath(src))
	for _, from := range matches {
		rel, err := filepath.Rel(src, from)
		require.NoError(t, err)
		raw, err := os.ReadFile(from)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, rel), raw, 0o644))
	}
	return dir
}

// The seed on a database: the first up inserts every code; a second up inserts nothing and draws no
// id from the sequence; a code added later reaches the existing database on the next up.
func TestMigrations_RepeatableSeed_NewCodeReachesExistingDB(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tdb := testutil.NewEmptyDB(t)
	dir := copyMigrations(t)
	m, err := migrator.New(tdb.DB, dir, migrator.Options{DevLike: true})
	require.NoError(t, err)

	res, err := m.Up(ctx)
	require.NoError(t, err)
	require.True(t, res.HasSeed)
	var n int64
	require.NoError(t, tdb.DB.NewRaw("SELECT count(*) FROM permissions").Scan(ctx, &n))
	assert.Positive(t, n)
	assert.Equal(t, n, res.SeedRows)
	var seqBefore, seqAfter int64
	require.NoError(t, tdb.DB.NewRaw("SELECT last_value FROM permissions_id_seq").Scan(ctx, &seqBefore))

	res, err = m.Up(ctx)
	require.NoError(t, err)
	assert.True(t, res.Group.IsZero())
	assert.Zero(t, res.SeedRows)
	require.NoError(t, tdb.DB.NewRaw("SELECT last_value FROM permissions_id_seq").Scan(ctx, &seqAfter))
	assert.Equal(t, seqBefore, seqAfter, "a repeat run draws no id")

	seed, err := os.ReadFile(migsum.SeedPath(dir))
	require.NoError(t, err)
	seed = []byte(strings.Replace(string(seed), "\n) AS v (code, description, ord)",
		",\n\t('ZZ_TEST_CODE', '{\"en\": \"ZZ TEST CODE\"}', 100000)\n) AS v (code, description, ord)", 1))
	require.Contains(t, string(seed), "ZZ_TEST_CODE")
	require.NoError(t, os.WriteFile(migsum.SeedPath(dir), seed, 0o644))
	res, err = m.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), res.SeedRows)
	var found int
	require.NoError(t, tdb.DB.NewRaw("SELECT count(*) FROM permissions WHERE code = 'ZZ_TEST_CODE'").Scan(ctx, &found))
	assert.Equal(t, 1, found)
}
