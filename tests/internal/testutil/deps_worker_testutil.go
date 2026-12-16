package testutil

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/hibiken/asynq"

	"new_project/internal/core/container"
	"new_project/internal/worker/client"
)

const fakeDistributorKey = "distributor"

// The task queue part of the harness. Remove this file with the worker module.
func init() {
	appDepsHooks = append(appDepsHooks, func(_ testing.TB, app *App, deps *container.Deps) {
		d := NewFakeDistributor()
		app.fakes[fakeDistributorKey] = d
		deps.Distributor = d
	})
}

// Distributor returns the app's fake task queue.
func (a *App) Distributor() *FakeDistributor {
	return a.fakes[fakeDistributorKey].(*FakeDistributor)
}

// RecordedTask is one enqueued task as the fake saw it.
type RecordedTask struct {
	Type    string
	Payload json.RawMessage
	Options int
}

// FakeDistributor records every enqueued task instead of sending it to Redis. FailNext makes the
// next n enqueues fail (an outage), so a test can prove a flow's behaviour when enqueueing fails.
type FakeDistributor struct {
	mu       sync.Mutex
	tasks    []RecordedTask
	failLeft int
	failErr  error
}

var _ client.TaskDistributor = (*FakeDistributor)(nil)

// NewFakeDistributor returns an empty fake.
func NewFakeDistributor() *FakeDistributor { return &FakeDistributor{} }

// FailNext makes the next n Enqueue calls return err (and record nothing).
func (d *FakeDistributor) FailNext(n int, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failLeft, d.failErr = n, err
}

// Enqueue records the task.
func (d *FakeDistributor) Enqueue(_ context.Context, taskType string, payload any, opts ...asynq.Option) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failLeft > 0 {
		d.failLeft--
		return d.failErr
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	d.tasks = append(d.tasks, RecordedTask{Type: taskType, Payload: raw, Options: len(opts)})
	return nil
}

// Close does nothing.
func (d *FakeDistributor) Close() error { return nil }

// Tasks returns a copy of the recorded tasks, oldest first.
func (d *FakeDistributor) Tasks() []RecordedTask {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]RecordedTask(nil), d.tasks...)
}

// TasksOf returns the recorded tasks of one type.
func (d *FakeDistributor) TasksOf(taskType string) []RecordedTask {
	var out []RecordedTask
	for _, task := range d.Tasks() {
		if task.Type == taskType {
			out = append(out, task)
		}
	}
	return out
}
