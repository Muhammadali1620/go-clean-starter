// Package handlers holds the background task handlers. Each is a struct with an @inject
// constructor; digen collects them into container.WorkerHandlers and the worker mode registers them.
package handlers

import (
	"context"

	"github.com/hibiken/asynq"
)

// WorkerTask is one task handler.
type WorkerTask interface {
	TaskType() string
	ProcessTask(context.Context, *asynq.Task) error
}
