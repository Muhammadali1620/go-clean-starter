package testutil_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

func TestNewTestDB_IsMigratedAndIsolated(t *testing.T) {
	t.Parallel()
	a := testutil.NewTestDB(t)
	b := testutil.NewTestDB(t)
	ctx := context.Background()

	require.NotEqual(t, a.Name, b.Name)
	assert.True(t, strings.HasPrefix(a.Name, "app_test_"))

	// Both clones carry the migrated schema.
	for _, tdb := range []*testutil.TestDB{a, b} {
		var tables int
		require.NoError(t, tdb.DB.NewRaw("SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = 'users'").
			Scan(ctx, &tables))
		assert.Equal(t, 1, tables)
	}

	// Writes to one clone are invisible in the other.
	testutil.CreateUser(t, a.DB, auth.RoleUser)
	countA, err := a.DB.NewSelect().Model((*auth.User)(nil)).Count(ctx)
	require.NoError(t, err)
	countB, err := b.DB.NewSelect().Model((*auth.User)(nil)).Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, countA)
	assert.Equal(t, 0, countB)
}

func TestNewTestDB_IsDroppedOnCleanup(t *testing.T) {
	var name string
	t.Run("owner", func(t *testing.T) {
		name = testutil.NewTestDB(t).Name
	})

	probe := testutil.NewTestDB(t)
	var exists bool
	require.NoError(t, probe.DB.NewRaw("SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = ?)", name).
		Scan(context.Background(), &exists))
	assert.False(t, exists, "database %s must be dropped after its test", name)
}
