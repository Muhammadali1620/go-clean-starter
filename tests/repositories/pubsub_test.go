package repositories_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/repositories"
)

// subscriberCounter is the memory store's view of its subscriptions (tests wait on it).
type subscriberCounter interface {
	Subscribers(channel string) int
}

// waitFor polls a fact with a generous bound.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The in-process PubSub: every subscriber of the channel gets every message, another channel's
// subscriber none; Subscribe returns nil when its ctx ends and leaves the channel.
func TestPubSub_MemoryFanOut(t *testing.T) {
	t.Parallel()
	ps := repositories.NewMemoryPubSubRepository()
	counter, ok := ps.(subscriberCounter)
	require.True(t, ok)
	require.NoError(t, ps.Publish(context.Background(), "a", []byte("nobody")), "no subscriber is not an error")

	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex
	got := map[string][]string{}
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i, sub := range []struct{ name, channel string }{{"s1", "a"}, {"s2", "a"}, {"s3", "b"}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = ps.Subscribe(ctx, sub.channel, func(p []byte) {
				mu.Lock()
				defer mu.Unlock()
				got[sub.name] = append(got[sub.name], string(p))
			})
		}()
	}
	waitFor(t, "three subscriptions", func() bool { return counter.Subscribers("a") == 2 && counter.Subscribers("b") == 1 })
	require.NoError(t, ps.Publish(context.Background(), "a", []byte("m1")))
	cancel()
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, map[string][]string{"s1": {"m1"}, "s2": {"m1"}}, got)
	assert.Zero(t, counter.Subscribers("a"), "an ended subscription leaves the channel")
}
