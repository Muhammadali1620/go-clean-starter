package testutil

import (
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"new_project/internal/core/container"
	"new_project/internal/core/database"
)

const fakeRedisKey = "redis"

// The Redis part of the harness: an isolated miniredis per app, behind the production client
// options (so context deadlines behave as in production). Remove this file with the Redis module.
func init() {
	appDepsHooks = append(appDepsHooks, func(t testing.TB, app *App, deps *container.Deps) {
		var mr *miniredis.Miniredis
		if app.first != nil {
			mr = app.first.Redis() // another process of the same deployment: the same Redis
		} else {
			mr = miniredis.RunT(t)
		}
		rdb := redis.NewClient(database.NewRedisOptions(mr.Addr(), "", 0, nil))
		t.Cleanup(func() {
			if err := rdb.Close(); err != nil {
				t.Errorf("testutil: failed to close the redis client: %v", err)
			}
		})
		app.fakes[fakeRedisKey] = mr
		deps.Redis = rdb
	})
}

// Redis returns the app's in-memory Redis (FastForward for TTL tests).
func (a *App) Redis() *miniredis.Miniredis {
	return a.fakes[fakeRedisKey].(*miniredis.Miniredis)
}
