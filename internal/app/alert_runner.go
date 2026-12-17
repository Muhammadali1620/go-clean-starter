package app

import (
	"context"
	"log"

	"new_project/internal/core/container"
	"new_project/internal/modules/alert"
)

// The alert module's part of the app: one Alerter per process, installed before the container is
// built (every mode), uninstalled when the app closes (after waiting for the alerts in flight).
// Remove this file with the alert module (MODULARITY.md).
func init() {
	depsHooks = append(depsHooks, installAlerts)
}

func installAlerts(_ context.Context, a *App, _ *container.Deps) error {
	al := alert.New(a.Config.Alert, alert.Options{})
	if al.TelegramEnabled() {
		log.Println("alerts: ERROR log lines and Telegram")
	} else {
		log.Println("alerts: Telegram off (ALERT_TELEGRAM_BOT_TOKEN or ALERT_TELEGRAM_CHAT_IDS empty): ERROR log lines only")
	}
	uninstall := alert.Install(al)
	a.addCloser(func() error {
		uninstall()
		return nil
	})
	return nil
}
