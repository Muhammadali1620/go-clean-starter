package app

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/hibiken/asynq"

	workerServer "new_project/internal/worker/server"
)

var errRedisRequired = errors.New("this mode needs Redis: set REDIS_HOST")

// Worker concurrency and queue weights.
const workerConcurrency = 10

var workerQueues = map[string]int{"critical": 6, "default": 3, "low": 1}

func init() {
	registerMode(ModeTaskWorker, runner{run: runWorker, check: requireRedis})
}

// runWorker processes background tasks until ctx ends.
func runWorker(ctx context.Context, a *App) error {
	srv := asynq.NewServer(redisClientOpt(a.Config.Redis), asynq.Config{
		Concurrency: workerConcurrency,
		Queues:      workerQueues,
	})
	mux := asynq.NewServeMux()
	if err := workerServer.RegisterAllHandlers(mux, a.Container.WorkerHandlers); err != nil {
		return err
	}
	if err := srv.Start(mux); err != nil {
		return fmt.Errorf("start task worker: %w", err)
	}
	log.Println("task worker started")
	a.ready("")
	<-ctx.Done()
	srv.Shutdown()
	log.Println("task worker stopped")
	return nil
}
