// Package client enqueues background tasks. Enqueue only AFTER the transaction that produced the
// work has committed (a retry of a rolled-back request must not leave a task behind); never start
// a goroutine for background work.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hibiken/asynq"
)

// ErrQueueDisabled is returned by the distributor of a process without Redis.
var ErrQueueDisabled = errors.New("the task queue is not configured (REDIS_HOST is empty)")

// TaskDistributor enqueues tasks. A project adds one typed method per task on top of Enqueue.
type TaskDistributor interface {
	// Enqueue marshals payload to JSON and enqueues a task of taskType. With asynq.TaskID among
	// opts, a task that is already queued under that id counts as success (deduplication).
	Enqueue(ctx context.Context, taskType string, payload any, opts ...asynq.Option) error
	// Close releases the connection.
	Close() error
}

type redisTaskDistributor struct {
	client *asynq.Client
}

// NewRedisTaskDistributor returns the distributor over Redis.
func NewRedisTaskDistributor(redisOpt asynq.RedisClientOpt) TaskDistributor {
	return &redisTaskDistributor{client: asynq.NewClient(redisOpt)}
}

func (d *redisTaskDistributor) Enqueue(ctx context.Context, taskType string, payload any, opts ...asynq.Option) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal %s payload: %w", taskType, err)
	}
	if _, err := d.client.EnqueueContext(ctx, asynq.NewTask(taskType, body), opts...); err != nil {
		if errors.Is(err, asynq.ErrTaskIDConflict) {
			return nil
		}
		return fmt.Errorf("enqueue %s: %w", taskType, err)
	}
	return nil
}

func (d *redisTaskDistributor) Close() error { return d.client.Close() }

// NewDisabledDistributor returns the distributor of a process without Redis: every enqueue fails
// with ErrQueueDisabled, never silently dropping a task.
func NewDisabledDistributor() TaskDistributor { return disabledDistributor{} }

type disabledDistributor struct{}

func (disabledDistributor) Enqueue(context.Context, string, any, ...asynq.Option) error {
	return ErrQueueDisabled
}

func (disabledDistributor) Close() error { return nil }
