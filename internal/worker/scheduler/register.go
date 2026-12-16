// Package scheduler registers the periodic tasks of the scheduler mode. The scheduler runs on
// UTC: cron times are UTC times.
package scheduler

import (
	"fmt"
	"time"

	"github.com/hibiken/asynq"
)

// PeriodicTaskSpec is one cron registration: the schedule and the task it enqueues. Unique > 0
// registers the task with asynq.Unique(Unique): one queued or running copy at a time.
type PeriodicTaskSpec struct {
	Cron     string
	TaskType string
	Unique   time.Duration
}

// PeriodicTaskSpecs lists every periodic task. Tests assert over this list, so registrations stay
// data, not code. A project adds its entries here.
func PeriodicTaskSpecs() []PeriodicTaskSpec {
	return []PeriodicTaskSpec{}
}

// RegisterAllPeriodicTasks registers every spec; a bad spec is an error (the mode refuses to start).
func RegisterAllPeriodicTasks(s *asynq.Scheduler) error {
	for _, spec := range PeriodicTaskSpecs() {
		var opts []asynq.Option
		if spec.Unique > 0 {
			opts = append(opts, asynq.Unique(spec.Unique))
		}
		if _, err := s.Register(spec.Cron, asynq.NewTask(spec.TaskType, nil), opts...); err != nil {
			return fmt.Errorf("register periodic task %s: %w", spec.TaskType, err)
		}
	}
	return nil
}
