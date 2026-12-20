package app

import (
	"context"
	"log"
	"os"

	"new_project/internal/core/config"
	"new_project/internal/modules/access/superadmin"
)

// ModeCreateSuperAdmin creates the first super admin at the terminal and exits (the access module;
// remove this file with it). It needs only PostgreSQL.
const ModeCreateSuperAdmin Mode = "create-super-admin"

func init() {
	registerMode(ModeCreateSuperAdmin, runner{
		dbOnly: true,
		// The SQL log stays off: the login would be in it.
		check: func(cfg *config.Config) error {
			cfg.Database.SQLLog = config.SQLLogOff
			return nil
		},
		run: func(ctx context.Context, a *App, _ func(string)) error {
			return superadmin.Main(ctx, a.DB, os.Stdin, os.Stderr, log.Default())
		},
	})
}
