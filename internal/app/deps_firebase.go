package app

import (
	"context"

	"new_project/internal/core/container"
	"new_project/internal/providers/firebase"
)

// The push part of the app: push is enabled when the credentials file exists and loads, and
// disabled (one log line) otherwise; never a start error. Remove this file with the firebase module.
func init() {
	depsHooks = append(depsHooks, func(ctx context.Context, a *App, deps *container.Deps) error {
		deps.Push = firebase.NewPushSender(ctx, a.Config.FirebaseCredentialsFile)
		return nil
	})
}
