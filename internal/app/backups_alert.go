package app

import (
	"context"

	"new_project/internal/modules/alert"
)

// The glue between the backups module and the alert module: the backup checker's Telegram outlet
// is alert.Send. Remove this file with either module (MODULARITY.md); without it the backups
// module refuses BACKUP_ALERTS=telegram in a production-like environment.
func init() {
	backupTelegram = func(ctx context.Context, text string) { alert.Send(ctx, alert.KindBackup, text) }
}
