package app

import (
	"context"
	"fmt"
	"log"

	"new_project/internal/core/container"
	"new_project/internal/core/database"
)

// The Redis part of the app: a configured Redis must be reachable at start. Remove this file with
// the Redis module.
func init() {
	depsHooks = append(depsHooks, func(_ context.Context, a *App, deps *container.Deps) error {
		if !a.Config.Redis.Enabled() {
			log.Println("Redis is not configured (REDIS_HOST is empty)")
			return nil
		}
		cfg := a.Config.Redis
		rdb, err := database.NewRedisClient(cfg.Addr(), cfg.Password, cfg.DB, cfg.TLSConfig())
		if err != nil {
			return fmt.Errorf("redis: %w", err)
		}
		a.addCloser(rdb.Close)
		deps.Redis = rdb
		return nil
	})
}
