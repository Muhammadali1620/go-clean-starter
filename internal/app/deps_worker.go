package app

import (
	"context"

	"github.com/hibiken/asynq"

	"new_project/internal/core/config"
	"new_project/internal/core/container"
	"new_project/internal/worker/client"
)

// The task queue part of the app: every mode gets a distributor (a disabled one without Redis,
// whose enqueues fail instead of dropping tasks). Remove this file with the worker module.
func init() {
	depsHooks = append(depsHooks, func(_ context.Context, a *App, deps *container.Deps) error {
		if !a.Config.Redis.Enabled() {
			deps.Distributor = client.NewDisabledDistributor()
			return nil
		}
		d := client.NewRedisTaskDistributor(redisClientOpt(a.Config.Redis))
		a.addCloser(d.Close)
		deps.Distributor = d
		return nil
	})
}

// redisClientOpt is the asynq connection of cfg.
func redisClientOpt(cfg config.RedisConfig) asynq.RedisClientOpt {
	return asynq.RedisClientOpt{Addr: cfg.Addr(), Password: cfg.Password, DB: cfg.DB, TLSConfig: cfg.TLSConfig()}
}

// requireRedis refuses a mode that needs the task queue without Redis.
func requireRedis(cfg *config.Config) error {
	if !cfg.Redis.Enabled() {
		return errRedisRequired
	}
	return nil
}
