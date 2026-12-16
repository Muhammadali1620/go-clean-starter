package testutil

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunConcurrently_Barrier(t *testing.T) {
	t.Parallel()
	const n = 32
	var started, arrived atomic.Int32
	var startedBeforeRelease int32 = -1

	errs := runConcurrently(n, func(i int) error {
		started.Add(1)
		// Every goroutine waits for all others: a helper that ran fn serially would time out here.
		arrived.Add(1)
		deadline := time.Now().Add(5 * time.Second)
		for arrived.Load() < n {
			if time.Now().After(deadline) {
				return errors.New("goroutines were not released together")
			}
			time.Sleep(time.Millisecond)
		}
		if i%2 == 1 {
			return errors.New("odd")
		}
		return nil
	}, func() {
		startedBeforeRelease = started.Load()
	})

	assert.Equal(t, int32(0), startedBeforeRelease, "no fn may run before all goroutines are parked")
	require.Len(t, errs, n)
	for i, err := range errs {
		if i%2 == 1 {
			assert.EqualError(t, err, "odd", "index %d", i)
		} else {
			assert.NoError(t, err, "index %d", i)
		}
	}
}

func TestRunConcurrently_Zero(t *testing.T) {
	assert.Empty(t, RunConcurrently(0, func(int) error { return errors.New("never called") }))
}
