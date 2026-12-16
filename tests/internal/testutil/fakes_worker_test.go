package testutil_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/tests/internal/testutil"
)

// The fake task queue of the worker module (removed with it).
func TestFakeDistributor_FailNext(t *testing.T) {
	t.Parallel()
	d := testutil.NewFakeDistributor()
	ctx := context.Background()
	boom := errors.New("boom")

	d.FailNext(1, boom)
	assert.ErrorIs(t, d.Enqueue(ctx, "demo:task", map[string]int{"n": 1}), boom)
	assert.NoError(t, d.Enqueue(ctx, "demo:task", map[string]int{"n": 2}))
	tasks := d.TasksOf("demo:task")
	require.Len(t, tasks, 1)
	assert.JSONEq(t, `{"n":2}`, string(tasks[0].Payload))
}
