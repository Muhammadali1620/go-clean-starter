package repositories

import (
	"context"
	"errors"
	"log"
	"net"
	"time"

	"github.com/redis/go-redis/v9"
)

// The Redis subscription's reconnect backoff and liveness check. A subscription that has received
// nothing for pubSubHealthInterval sends a PING; a second silent interval with the PING unanswered
// is a dead connection (a network cut without a reset never ends a read by itself).
const (
	pubSubMinBackoff     = 100 * time.Millisecond
	pubSubMaxBackoff     = 5 * time.Second
	pubSubHealthInterval = 30 * time.Second
)

var errPubSubStale = errors.New("pubsub: the subscription answered no PING")

type redisPubSubRepository struct {
	client *redis.Client
	health time.Duration // pubSubHealthInterval, or NewRedisPubSubRepositoryWith's
}

// NewRedisPubSubRepository returns the PubSub over client, shared by every process. Without a client
// (REDIS_HOST empty) it returns the in-process store and says so once.
//
// @inject
func NewRedisPubSubRepository(client *redis.Client) PubSub {
	if client == nil {
		log.Println("pubsub: Redis is not configured: messages reach only the process that sends them")
		return NewMemoryPubSubRepository()
	}
	return &redisPubSubRepository{client: client, health: pubSubHealthInterval}
}

// NewRedisPubSubRepositoryWith returns the Redis PubSub with its liveness interval (tests shorten it).
func NewRedisPubSubRepositoryWith(client *redis.Client, health time.Duration) PubSub {
	return &redisPubSubRepository{client: client, health: health}
}

func (r *redisPubSubRepository) Publish(ctx context.Context, channel string, payload []byte) error {
	return r.client.Publish(ctx, channel, payload).Err()
}

// Subscribe holds one subscription to channel until ctx ends. Each loss (an error, a dead
// connection) closes it, waits a backoff (100 ms doubling to 5 s, reset by a confirmed subscription)
// and subscribes again. A loss and a recovery are each logged once.
func (r *redisPubSubRepository) Subscribe(ctx context.Context, channel string, handle func([]byte)) error {
	backoff := pubSubMinBackoff
	lost := false
	for {
		ps := r.client.Subscribe(ctx, channel)
		// A blocking read watches only deadlines, not cancellation: the end of ctx closes the
		// subscription, which ends the read at once.
		unwatch := context.AfterFunc(ctx, func() {
			if err := ps.Close(); err != nil {
				log.Printf("pubsub: close the subscription to %s: %v", channel, err)
			}
		})
		// The first reply confirms the subscription: from here on no message is missed while the
		// connection holds.
		_, err := ps.Receive(ctx)
		if err == nil {
			backoff = pubSubMinBackoff
			if lost {
				log.Printf("pubsub: subscription to %s restored", channel)
				lost = false
			}
			err = r.receive(ctx, ps, handle)
		}
		if !unwatch() {
			return nil // ctx ended: the AfterFunc closes (or closed) the subscription
		}
		closeErr := ps.Close()
		if ctx.Err() != nil {
			return nil
		}
		if !lost {
			log.Printf("pubsub: subscription to %s lost, retrying with backoff: %v", channel, errors.Join(err, closeErr))
			lost = true
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff = min(backoff*2, pubSubMaxBackoff)
	}
}

// receive hands every message to handle until an error, a dead connection or the end of ctx.
func (r *redisPubSubRepository) receive(ctx context.Context, ps *redis.PubSub, handle func([]byte)) error {
	pingPending := false
	for {
		msg, err := ps.ReceiveTimeout(ctx, r.health)
		if err != nil {
			var netErr net.Error
			if !errors.As(err, &netErr) || !netErr.Timeout() || ctx.Err() != nil {
				return err
			}
			if pingPending {
				return errPubSubStale
			}
			if err := ps.Ping(ctx); err != nil {
				return err
			}
			pingPending = true
			continue
		}
		pingPending = false
		if m, ok := msg.(*redis.Message); ok {
			handle([]byte(m.Payload))
		}
	}
}
