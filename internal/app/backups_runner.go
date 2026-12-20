package app

import (
	"context"
	"log"

	"new_project/internal/core/config"
	"new_project/internal/modules/backups"
)

// The backups module's part of the app: the start check of its settings (every mode) and the
// status checker beside the HTTP server (the http mode, alone or in a list), started and stopped with it.
// Remove this file with the backups module (MODULARITY.md).

// backupTelegram is the checker's Telegram outlet: set by backups_alert.go (the alert module's
// glue); nil without the alert module.
var backupTelegram backups.Notify

func init() {
	configChecks = append(configChecks, func(cfg *config.Config) error {
		return backups.StartCheck(cfg, backupTelegram != nil)
	})
	httpBackground = append(httpBackground, runBackupChecker)
}

// runBackupChecker runs the status checker until ctx ends; off, it only waits for the end.
func runBackupChecker(ctx context.Context, a *App) error {
	mode, line := backups.Decide(a.Config, backupTelegram != nil)
	log.Println(line)
	if mode == backups.ModeOff {
		<-ctx.Done()
		return nil
	}
	notify := backups.Notify(backups.LogOnly)
	if mode == backups.ModeTelegram {
		notify = backupTelegram
	}
	return backups.NewChecker(a.Config.Backup, a.Config.AppEnv, notify, backups.Options{}).Run(ctx)
}
