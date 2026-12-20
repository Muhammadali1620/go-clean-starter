// Package worker_test tests the background task handlers.
package worker_test

import (
	"context"
	"errors"
	"testing"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/worker/handlers"
	"new_project/internal/worker/tasks"
	"new_project/tests/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// The dev ping handler processes a ping and never retries a payload it cannot read.
func TestDevPingHandler_BadPayloadIsSkipRetry(t *testing.T) {
	t.Parallel()
	h := handlers.NewDevPingHandler()
	assert.Equal(t, tasks.TypeDevPing, h.TaskType())
	require.NoError(t, h.ProcessTask(context.Background(), asynq.NewTask(tasks.TypeDevPing, []byte(`{"id":"abc"}`))))
	for _, bad := range []string{`{`, `{}`, `{"id":""}`, `[]`} {
		err := h.ProcessTask(context.Background(), asynq.NewTask(tasks.TypeDevPing, []byte(bad)))
		require.Error(t, err, bad)
		assert.True(t, errors.Is(err, asynq.SkipRetry), "%s: never retried", bad)
	}
}
