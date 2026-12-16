package testutil

import (
	"context"
	"sync"
	"testing"

	"new_project/internal/core/container"
	"new_project/internal/providers/firebase"
)

const fakePushKey = "push"

// The push part of the harness. Remove this file with the firebase module.
func init() {
	appDepsHooks = append(appDepsHooks, func(_ testing.TB, app *App, deps *container.Deps) {
		p := &FakePushSender{}
		app.fakes[fakePushKey] = p
		deps.Push = p
	})
}

// Push returns the app's fake push sender.
func (a *App) Push() *FakePushSender {
	return a.fakes[fakePushKey].(*FakePushSender)
}

// SentPush is one push the fake saw.
type SentPush struct {
	Token   string
	Message firebase.Message
}

// FakePushSender records pushes instead of sending them.
type FakePushSender struct {
	mu   sync.Mutex
	sent []SentPush
	err  error
}

var _ firebase.PushSender = (*FakePushSender)(nil)

// Enabled is true: flows behave as with a configured Firebase.
func (p *FakePushSender) Enabled() bool { return true }

// Send records the push, or returns the error set by FailWith.
func (p *FakePushSender) Send(_ context.Context, token string, msg firebase.Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.sent = append(p.sent, SentPush{Token: token, Message: msg})
	return nil
}

// FailWith makes every later Send return err (nil restores success).
func (p *FakePushSender) FailWith(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

// Sent returns a copy of the recorded pushes.
func (p *FakePushSender) Sent() []SentPush {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]SentPush(nil), p.sent...)
}
