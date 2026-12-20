package ws_test

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/modules/ws"
)

// failingPubSub counts publishes and fails them while down.
type failingPubSub struct {
	mu       sync.Mutex
	down     bool
	attempts int
}

func (p *failingPubSub) Publish(context.Context, string, []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts++
	if p.down {
		return errors.New("redis: connection refused")
	}
	return nil
}

func (p *failingPubSub) Subscribe(ctx context.Context, _ string, _ func([]byte)) error {
	<-ctx.Done()
	return nil
}

func (p *failingPubSub) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.attempts
}

// The publish circuit (fake clock): a failure opens it; while open, sends skip the PubSub at once and one
// probe per PublishProbeInterval tries it; the first successful probe closes it. The opening and the
// closing are each logged once, a skipped message never. Not parallel: it owns the log output.
func TestWSHub_PublishCircuitBreaker(t *testing.T) {
	sink := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(sink)
	t.Cleanup(func() { log.SetOutput(prev) })

	ps := &failingPubSub{down: true}
	cfg := &config.Config{WS: config.WSConfig{MaxMessageBytes: config.DefaultWSMaxMessageBytes}}
	hub, err := ws.NewHub(cfg, ps, nil)
	require.NoError(t, err)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hub.ClockForTests = func() time.Time { return now }
	send := func(n int) {
		for i := 0; i < n; i++ {
			require.NoError(t, hub.SendToUser(context.Background(), 7, note("x")))
		}
	}

	send(5)
	assert.Equal(t, 1, ps.count(), "the first failure opens the circuit; the next four skip without trying")
	now = now.Add(ws.PublishProbeInterval - time.Millisecond)
	send(3)
	assert.Equal(t, 1, ps.count(), "no probe before the interval")
	now = now.Add(time.Millisecond)
	send(3)
	assert.Equal(t, 2, ps.count(), "one probe per interval (it fails: still open)")

	ps.mu.Lock()
	ps.down = false
	ps.mu.Unlock()
	now = now.Add(ws.PublishProbeInterval)
	send(1)
	assert.Equal(t, 3, ps.count(), "the probe succeeds and closes the circuit")
	send(4)
	assert.Equal(t, 7, ps.count(), "closed: every send publishes")

	out := sink.String()
	assert.Equal(t, 1, strings.Count(out, "circuit open"), out)
	assert.Equal(t, 1, strings.Count(out, "circuit closed"), out)
	assert.Contains(t, out, "(9 messages skipped meanwhile)")
	assert.Equal(t, 2, strings.Count(out, "ws: "), "no line per skipped message: %s", out)
}
