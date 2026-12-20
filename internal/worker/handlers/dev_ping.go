package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/hibiken/asynq"

	"new_project/internal/worker/tasks"
)

// DevPingHandler processes the worker smoke check (tasks.TypeDevPing): one log line with the task id.
type DevPingHandler struct{}

// NewDevPingHandler returns the dev ping handler.
//
// @inject
func NewDevPingHandler() *DevPingHandler { return &DevPingHandler{} }

// TaskType is tasks.TypeDevPing.
func (h *DevPingHandler) TaskType() string { return tasks.TypeDevPing }

// ProcessTask logs the task id. A payload it cannot read is never retried.
func (h *DevPingHandler) ProcessTask(_ context.Context, t *asynq.Task) error {
	var p tasks.DevPingPayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		return errors.Join(fmt.Errorf("dev ping payload: %w", err), asynq.SkipRetry)
	}
	if p.ID == "" {
		return errors.Join(errors.New("dev ping payload has no id"), asynq.SkipRetry)
	}
	log.Printf("dev ping task processed: %s", p.ID)
	return nil
}
