package auth_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

// LiveSessionIDs keeps exactly the sessions CheckSession would accept: not revoked, not expired, of an
// existing active user; an unknown id is simply absent.
func TestLiveSessionIDs_KeepsOnlyLiveSessions(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	ctx := context.Background()
	repo := app.Container.Auth.UserRepository
	user := testutil.CreateUser(t, app.DB, auth.RoleUser)
	_, live := app.Session(t, user)
	_, revoked := app.Session(t, user)
	_, expired := app.Session(t, user)
	inactiveUser := testutil.CreateUser(t, app.DB, auth.RoleUser, testutil.WithInactive())
	_, inactive := app.Session(t, inactiveUser)
	deletedUser := testutil.CreateUser(t, app.DB, auth.RoleUser)
	_, deleted := app.Session(t, deletedUser)
	_, err := app.DB.ExecContext(ctx, "UPDATE user_sessions SET revoked_at = now(), revoke_reason = ? WHERE id = ?", auth.RevokeLogout, revoked)
	require.NoError(t, err)
	_, err = app.DB.ExecContext(ctx, "UPDATE user_sessions SET expires_at = now() - interval '1 second' WHERE id = ?", expired)
	require.NoError(t, err)
	require.NoError(t, repo.Delete(ctx, deletedUser.ID, deletedUser.ID))

	got, err := repo.LiveSessionIDs(ctx, []int64{live, revoked, expired, inactive, deleted, 987654321}, time.Now().UTC())
	require.NoError(t, err)
	assert.Equal(t, []int64{live}, got)
	got, err = app.Container.Auth.Guard.LiveSessions(ctx, []int64{live, revoked})
	require.NoError(t, err)
	assert.Equal(t, []int64{live}, got)
	got, err = repo.LiveSessionIDs(ctx, nil, time.Now().UTC())
	require.NoError(t, err)
	assert.Empty(t, got, "no ids, no query result")
}

// The ids go in chunks of LiveSessionsChunk: 50 ids are one query, LiveSessionsChunk+1 ids two.
func TestLiveSessionIDs_ChunkedQueries(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	repo := app.Container.Auth.UserRepository
	ids := func(n int) []int64 {
		out := make([]int64, n)
		for i := range out {
			out[i] = int64(i + 1)
		}
		return out
	}
	for _, c := range []struct{ ids, queries int }{{50, 1}, {auth.LiveSessionsChunk, 1}, {auth.LiveSessionsChunk + 1, 2}} {
		m := testutil.CountQueries(t, app.TestDB, func(ctx context.Context) error {
			_, err := repo.LiveSessionIDs(ctx, ids(c.ids), time.Now().UTC())
			return err
		})
		assert.Equal(t, c.queries, m.Count(), "%d ids", c.ids)
	}
}
