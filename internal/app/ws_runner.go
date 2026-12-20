package app

import "context"

// The WebSocket module's part of the app, active only when WS_ENABLED=true. In every mode with a
// container the hub becomes the auth module's revocation notifier (a logout in the API, or a
// deactivation in a worker, closes the session's connections on every process); in the http mode
// (alone or in a list) the hub runs beside the server (its PubSub subscription and the session re-check) and
// closes every connection with 1001 at shutdown: http.Server.Shutdown does not track hijacked
// connections. Remove this file with the ws module.
func init() {
	readyHooks = append(readyHooks, func(a *App) error {
		if a.Config.WS.Enabled {
			a.Container.Auth.RevocationHooks.Add(a.Container.Ws.Hub)
		}
		return nil
	})
	httpBackground = append(httpBackground, func(ctx context.Context, a *App) error {
		if !a.Config.WS.Enabled {
			// A background job that returns ends the HTTP server: an idle one waits for the end.
			<-ctx.Done()
			return nil
		}
		return a.Container.Ws.Hub.Run(ctx)
	})
}
