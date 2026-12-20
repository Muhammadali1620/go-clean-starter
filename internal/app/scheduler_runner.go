package app

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/hibiken/asynq"

	"new_project/internal/worker/scheduler"
)

func init() {
	registerMode(ModeScheduler, runner{run: runScheduler, check: requireRedis, stopRank: 3, stopBound: stopMargin})
}

// runScheduler enqueues the periodic tasks (cron times in UTC) until ctx ends.
func runScheduler(ctx context.Context, a *App, ready func(addr string)) error {
	s := asynq.NewScheduler(redisClientOpt(a.Config.Redis), &asynq.SchedulerOpts{Location: time.UTC})
	if err := scheduler.RegisterAllPeriodicTasks(s); err != nil {
		return err
	}
	if err := s.Start(); err != nil {
		return fmt.Errorf("start scheduler: %w", err)
	}
	log.Println("scheduler started (UTC)")
	ready("")
	<-ctx.Done()
	s.Shutdown()
	log.Println("scheduler stopped")
	return nil
}
