package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"new_project/internal/core/database"
	"new_project/internal/dto"
	"new_project/internal/models"
	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

// An invalid identifier in query options is an internal error, never a silently dropped filter
// (a dropped scope would return every row).
func TestBuildQuery_InvalidFieldIsAnErrorNotADroppedFilter(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	testutil.CreateUser(t, app.DB, auth.RoleUser)
	repo := app.Container.Auth.User
	for name, opts := range map[string]dto.QueryOptions{
		"filter": {Filters: map[string]any{"meta->>'owner-id'": 1}},
		"in":     {InFilters: map[string][]any{"role; drop table users": {"USER"}}},
		"order":  {Orders: []dto.OrderOption{{Field: "id desc, (select 1)", Direction: dto.OrderAsc}}},
		"search": {Search: &dto.SearchOption{Query: "x", Fields: []string{"role'"}}},
	} {
		_, _, err := repo.FindAll(context.Background(), opts)
		require.Error(t, err, name)
		assert.True(t, models.IsErrorType(err, models.ErrorTypeInternal), "%s: %v", name, err)
	}
	users, total, err := repo.FindAll(context.Background(), dto.QueryOptions{Filters: map[string]any{"role": auth.RoleUser}})
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	assert.Len(t, users, 1)
}

// Writes: an empty column list is refused, a missing row is a 404, a soft delete stamps the
// audit columns.
func TestBaseRepository_WritesAreExplicit(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	repo := app.Container.Auth.User
	ctx := context.Background()
	u := testutil.CreateUser(t, app.DB, auth.RoleUser)

	assert.True(t, models.IsErrorType(repo.UpdateColumns(ctx, u), models.ErrorTypeInternal), "an empty column list")
	ghost := &auth.User{AuditModel: models.AuditModel{ID: u.ID + 1000}}
	assert.True(t, models.IsErrorType(repo.UpdateColumns(ctx, ghost, "is_active"), models.ErrorTypeNotFound))
	assert.True(t, models.IsErrorType(repo.Delete(ctx, u.ID+1000), models.ErrorTypeNotFound))

	before := u.UpdatedAt
	require.NoError(t, repo.Delete(ctx, u.ID, 7))
	var row struct {
		UpdatedBy *int64    `bun:"updated_by"`
		UpdatedAt time.Time `bun:"updated_at"`
		DeletedAt time.Time `bun:"deleted_at"`
	}
	require.NoError(t, app.DB.NewRaw("SELECT updated_by, updated_at, deleted_at FROM users WHERE id = ?", u.ID).Scan(ctx, &row))
	require.NotNil(t, row.UpdatedBy)
	assert.Equal(t, int64(7), *row.UpdatedBy)
	assert.True(t, row.UpdatedAt.After(before), "updated_at stamped")
	assert.False(t, row.DeletedAt.IsZero())
}

// The FK KEY SHARE trap, proven deterministically: a child insert takes FOR KEY SHARE on its
// parent. FOR NO KEY UPDATE on the parent lets it through; FOR UPDATE blocks it (here bounded by a
// lock_timeout, so the blocked insert fails with 55P03 instead of waiting).
func TestLocks_NoKeyUpdateDoesNotBlockChildInserts(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	ctx := context.Background()
	_, err := app.DB.ExecContext(ctx, "CREATE TABLE probe_child (id BIGSERIAL PRIMARY KEY, user_id BIGINT NOT NULL REFERENCES users (id))")
	require.NoError(t, err)
	u := testutil.CreateUser(t, app.DB, auth.RoleUser)

	insertChild := func() error {
		return app.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout = 500"); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, "INSERT INTO probe_child (user_id) VALUES (?)", u.ID)
			return err
		})
	}
	hold := func(lock func(ctx context.Context) error) func() {
		tr := database.NewBunTransactor(app.DB)
		locked := make(chan error, 1)
		release := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = tr.RunInTx(ctx, func(ctx context.Context) error {
				err := lock(ctx)
				locked <- err
				<-release
				return err
			})
		}()
		require.NoError(t, <-locked)
		return func() { close(release); <-done }
	}

	release := hold(func(ctx context.Context) error {
		_, err := app.Container.Auth.User.FindByIDForNoKeyUpdate(ctx, u.ID)
		return err
	})
	assert.NoError(t, insertChild(), "FOR NO KEY UPDATE on the parent never blocks a child insert")
	release()

	release = hold(func(ctx context.Context) error {
		_, err := app.Container.Auth.User.FindByIDForUpdate(ctx, u.ID)
		return err
	})
	err = insertChild()
	release()
	require.Error(t, err, "FOR UPDATE on the parent blocks the child insert (the deadlock trap)")
	testutil.AssertSQLState(t, err, database.SQLStateLockNotAvailable)
}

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
