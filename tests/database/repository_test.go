package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"new_project/internal/core/database"
	"new_project/internal/models"
	"new_project/tests/internal/testutil"
)

// A lock timeout under one millisecond is refused (0 would disable the bound).
func TestSetLocalLockTimeout_RefusesSubMillisecond(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	tr := database.NewBunTransactor(app.DB)
	err := tr.RunInTx(context.Background(), func(ctx context.Context) error {
		return database.SetLocalLockTimeout(ctx, 500*time.Microsecond)
	})
	assert.True(t, models.IsErrorType(err, models.ErrorTypeInternal), "%v", err)
}
