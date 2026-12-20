package testutil_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"new_project/internal/core/database"
	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

// createUsers inserts n clients and returns their ids (fixture work, not measured).
func createUsers(t testing.TB, db bun.IDB, n int) []int64 {
	ids := make([]int64, n)
	for i := range ids {
		ids[i] = testutil.CreateUser(t, db, auth.RoleUser).ID
	}
	return ids
}

// loadUsersOneByOne is a deliberate N+1: one SELECT per id.
func loadUsersOneByOne(db bun.IDB, ids []int64) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		for _, id := range ids {
			var u auth.User
			if err := db.NewSelect().Model(&u).Where("id = ?", id).Scan(ctx); err != nil {
				return err
			}
		}
		return nil
	}
}

// loadUsersBatch loads all ids with one query.
func loadUsersBatch(db bun.IDB, ids []int64) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		var users []auth.User
		return db.NewSelect().Model(&users).Where("id IN (?)", bun.In(ids)).Scan(ctx)
	}
}

func TestQueryCounter_DetectsNPlusOne(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)

	result := testutil.MeasureGrowth(t, tdb, testutil.NPlusOne{
		Sizes: []int{1, 5, 20},
		Prepare: func(t testing.TB, n int) func(ctx context.Context) error {
			return loadUsersOneByOne(tdb.DB, createUsers(t, tdb.DB, n))
		},
	})

	assert.Equal(t, []int{1, 5, 20}, result.Counts())
	require.True(t, result.Grows(0), "an N+1 loop must be detected")
	assert.False(t, result.Grows(19), "growth of 19 is within a tolerance of 19")

	shapes := result.GrowingShapes()
	require.Len(t, shapes, 1)
	assert.True(t, strings.HasPrefix(shapes[0], "+19 (1 -> 20)"), shapes[0])
	assert.Contains(t, shapes[0], `WHERE (id = ?)`)
	assert.Contains(t, result.Report(0), "sizes [1 5 20] -> queries [1 5 20]")
}

func TestQueryCounter_BatchPasses(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)

	result := testutil.AssertNoNPlusOne(t, tdb, testutil.NPlusOne{
		Sizes: []int{1, 5, 20},
		Prepare: func(t testing.TB, n int) func(ctx context.Context) error {
			return loadUsersBatch(tdb.DB, createUsers(t, tdb.DB, n))
		},
	})
	assert.Equal(t, []int{1, 1, 1}, result.Counts())
}

func TestQueryCounter_CountsInsideTransactions(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	ids := createUsers(t, tdb.DB, 3)
	transactor := database.NewBunTransactor(tdb.DB)

	m := testutil.CountQueries(t, tdb, func(ctx context.Context) error {
		return transactor.RunInTx(ctx, func(ctxTx context.Context) error {
			tx, ok := database.ExtractTx(ctxTx)
			require.True(t, ok)
			return loadUsersOneByOne(tx, ids)(ctxTx)
		})
	})

	assert.Equal(t, 5, m.Count(), "BEGIN + 3 selects + COMMIT:\n%s", m)
	assert.Equal(t, 2, m.TxControl())
	assert.Equal(t, "BEGIN", m.Statements[0].Query)
	assert.Equal(t, "COMMIT", m.Statements[4].Query)
}

func TestQueryCounter_AssertMaxQueries(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	ids := createUsers(t, tdb.DB, 4)

	m := testutil.AssertMaxQueries(t, tdb, 1, loadUsersBatch(tdb.DB, ids))
	assert.Equal(t, 1, m.Count())

	// The failure path is checked with a recorder instead of the real *testing.T.
	rec := &recordingTB{TB: t}
	testutil.AssertMaxQueries(rec, tdb, 3, loadUsersOneByOne(tdb.DB, ids))
	assert.True(t, rec.failed.Load(), "4 queries must exceed a limit of 3")
}

func TestQueryCounter_ConcurrentQueriesAreAllCounted(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	ids := createUsers(t, tdb.DB, 1)

	const workers, perWorker = 8, 10
	m := testutil.CountQueries(t, tdb, func(ctx context.Context) error {
		errs := testutil.RunConcurrently(workers, func(int) error {
			return loadUsersOneByOne(tdb.DB, repeat(ids[0], perWorker))(ctx)
		})
		for _, err := range errs {
			if err != nil {
				return err
			}
		}
		return nil
	})
	assert.Equal(t, workers*perWorker, m.Count())
}

func repeat(id int64, n int) []int64 {
	ids := make([]int64, n)
	for i := range ids {
		ids[i] = id
	}
	return ids
}

// recordingTB captures Errorf/Fatalf without failing the enclosing test.
type recordingTB struct {
	testing.TB
	failed atomic.Bool
}

func (r *recordingTB) Helper()               {}
func (r *recordingTB) Errorf(string, ...any) { r.failed.Store(true) }
func (r *recordingTB) Fatalf(string, ...any) { r.failed.Store(true) }
