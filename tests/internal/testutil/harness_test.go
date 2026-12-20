package testutil_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/tests/internal/testutil"
)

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
