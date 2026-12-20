package client

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"

	"new_project/internal/worker/tasks"
)

// devPingRetention keeps a processed dev ping in the queue's completed set for an hour, where a test or a
// person can see that it ran.
const devPingRetention = time.Hour

// EnqueueDevPing enqueues one worker smoke check (tasks.TypeDevPing) under a new task id and returns the id.
func EnqueueDevPing(ctx context.Context, d TaskDistributor) (string, error) {
	id := uuid.NewString()
	err := d.Enqueue(ctx, tasks.TypeDevPing, tasks.DevPingPayload{ID: id}, asynq.TaskID(id), asynq.Retention(devPingRetention))
	if err != nil {
		return "", err
	}
	return id, nil
}
