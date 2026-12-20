package repositories

import (
	"context"
	"sync"
)

// PubSub carries best-effort messages between the processes of one deployment (the WebSocket hub's
// sends and kicks). Delivery is at most once: a message published while a subscriber is
// disconnected is lost, so every consumer keeps its own backstop.
//
// Two implementations: Redis (pubsub_redis_repository.go, part of the redis module; every process
// that subscribes to a channel gets every message) and the in-process store below (a message reaches
// only the subscribers of the same process). Without the redis module, or with REDIS_HOST empty, the
// in-process store is used.
type PubSub interface {
	// Publish sends payload to every current subscriber of channel.
	Publish(ctx context.Context, channel string, payload []byte) error
	// Subscribe calls handle for every message of channel until ctx ends, then returns nil. A lost
	// connection is subscribed again after a bounded backoff: one subscription per call, never a
	// goroutine per message. handle runs on the subscriber's goroutine and must not block.
	Subscribe(ctx context.Context, channel string, handle func(payload []byte)) error
}

// memoryPubSubRepository is the in-process PubSub: Publish calls the handlers of the channel's
// subscribers in the publisher's goroutine.
type memoryPubSubRepository struct {
	mu     sync.RWMutex
	nextID int
	subs   map[string]map[int]func([]byte)
}

// NewMemoryPubSubRepository returns the in-process PubSub. digen provides it when the redis module is
// absent; the Redis provider returns it when REDIS_HOST is empty.
func NewMemoryPubSubRepository() PubSub {
	return &memoryPubSubRepository{subs: map[string]map[int]func([]byte){}}
}

func (m *memoryPubSubRepository) Publish(_ context.Context, channel string, payload []byte) error {
	m.mu.RLock()
	handlers := make([]func([]byte), 0, len(m.subs[channel]))
	for _, h := range m.subs[channel] {
		handlers = append(handlers, h)
	}
	m.mu.RUnlock()
	for _, h := range handlers {
		h(payload)
	}
	return nil
}

// Subscribers is how many subscriptions channel has now (tests wait for a subscription with it).
func (m *memoryPubSubRepository) Subscribers(channel string) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.subs[channel])
}

func (m *memoryPubSubRepository) Subscribe(ctx context.Context, channel string, handle func([]byte)) error {
	m.mu.Lock()
	id := m.nextID
	m.nextID++
	if m.subs[channel] == nil {
		m.subs[channel] = map[int]func([]byte){}
	}
	m.subs[channel][id] = handle
	m.mu.Unlock()

	<-ctx.Done()

	m.mu.Lock()
	delete(m.subs[channel], id)
	if len(m.subs[channel]) == 0 {
		delete(m.subs, channel)
	}
	m.mu.Unlock()
	return nil
}
