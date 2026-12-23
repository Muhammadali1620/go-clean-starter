package repositories_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/database"
	"new_project/internal/repositories"
)

// The Redis PubSub (the redis module; remove this file with it): a message reaches a subscriber of
// another client (another process); a Redis restart ends the subscription, which comes back by itself
// (bounded backoff) and carries messages again; the end of ctx returns nil.
func TestPubSub_RedisDeliversAndRecovers(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	pub := redis.NewClient(database.NewRedisOptions(mr.Addr(), "", 0, nil))
	sub := redis.NewClient(database.NewRedisOptions(mr.Addr(), "", 0, nil))
	t.Cleanup(func() {
		assert.NoError(t, pub.Close())
		assert.NoError(t, sub.Close())
	})
	publisher := repositories.NewRedisPubSubRepository(pub)
	subscriber := repositories.NewRedisPubSubRepositoryWith(sub, 200*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan string, 16)
	var wg sync.WaitGroup
	var subErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		subErr = subscriber.Subscribe(ctx, "ch", func(p []byte) { got <- string(p) })
	}()
	subscribed := func() bool { return mr.PubSubNumSub("ch")["ch"] == 1 }
	waitFor(t, "the subscription", subscribed)
	require.NoError(t, publisher.Publish(context.Background(), "ch", []byte("before")))
	assert.Equal(t, "before", receive(t, got))

	mr.Close()
	assert.Error(t, publisher.Publish(context.Background(), "ch", []byte("lost")), "Redis is down")
	require.NoError(t, mr.Restart())
	waitFor(t, "the subscription after the restart", subscribed)
	require.NoError(t, publisher.Publish(context.Background(), "ch", []byte("after")))
	assert.Equal(t, "after", receive(t, got))

	cancel()
	wg.Wait()
	require.NoError(t, subErr, "the end of ctx is not an error")
}

func receive(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case m := <-ch:
		return m
	case <-time.After(30 * time.Second):
		t.Fatal("no message")
		return ""
	}
}
