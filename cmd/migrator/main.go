// Command migrator applies the SQL migrations in migrations/.
//
//	go run ./cmd/migrator up       apply every pending migration
//	go run ./cmd/migrator status   list the migrations and their state
//	go run ./cmd/migrator create X create an empty pair of files (only after the switch to
//	                               numbered migrations; until then edit the init migration)
//	go run ./cmd/migrator down     roll the last group back: needs an interactive terminal and the
//	                               typed database name, plus ALLOW_SCHEMA_DOWN=true in a
//	                               production-like environment
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"

	"github.com/uptrace/bun/migrate"

	"new_project/internal/core/clock"
	"new_project/internal/core/config"
	"new_project/internal/core/database"
	"new_project/internal/tools/migratorguard"
)

// migratorReadTimeoutSeconds is the driver read timeout of the migrator (two hours): DDL on a
// big table must never be cut by the client.
const migratorReadTimeoutSeconds = 7200

// migrationNamePattern is the accepted name of a new migration.
var migrationNamePattern = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("give a command: up, down, status or create")
	}
	cmd := migratorguard.Command(os.Args[1])
	switch cmd {
	case migratorguard.CommandUp, migratorguard.CommandDown, migratorguard.CommandStatus, migratorguard.CommandCreate:
	default:
		log.Fatalf("unknown command %q: use up, down, status or create", cmd)
	}
	if cmd == migratorguard.CommandCreate {
		if err := create(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}

	cfg := config.Load()
	// Only the database and flag checks: migrations need no JWT or bot settings.
	if err := errors.Join(cfg.ValidateEnvFiles(), cfg.ValidateDatabase(), cfg.ValidateFlags()); err != nil {
		log.Fatalf("invalid configuration, refusing to migrate: %v", err)
	}
	cfg.Database.StatementTimeoutSeconds = 0
	cfg.Database.ReadTimeoutSeconds = migratorReadTimeoutSeconds
	guardDestructiveCommand(cfg, cmd)

	if err := run(context.Background(), cfg, cmd); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, cfg *config.Config, cmd migratorguard.Command) (err error) {
	db, err := database.NewPostgresDB(cfg.Database)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()

	migrations := migrate.NewMigrations()
	if err := migrations.Discover(os.DirFS("migrations")); err != nil {
		return fmt.Errorf("discover migrations: %w", err)
	}
	migrator := migrate.NewMigrator(db, migrations)
	if err := migrator.Init(ctx); err != nil {
		return fmt.Errorf("init migrator: %w", err)
	}
	if err := migrator.Lock(ctx); err != nil {
		return fmt.Errorf("lock migrations: %w", err)
	}
	defer func() { err = errors.Join(err, migrator.Unlock(ctx)) }()

	switch cmd {
	case migratorguard.CommandUp:
		group, err := migrator.Migrate(ctx)
		if err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
		if group.IsZero() {
			log.Println("the database is up to date")
		} else {
			log.Printf("migrated %d files", len(group.Migrations))
		}
	case migratorguard.CommandDown:
		group, err := migrator.Rollback(ctx)
		if err != nil {
			return fmt.Errorf("rollback: %w", err)
		}
		if group.IsZero() {
			log.Println("no applied migration to roll back")
		} else {
			log.Printf("rolled back %d files", len(group.Migrations))
		}
	case migratorguard.CommandStatus:
		ms, err := migrator.MigrationsWithStatus(ctx)
		if err != nil {
			return fmt.Errorf("status: %w", err)
		}
		log.Printf("migrations:\n%s", ms)
	}
	return nil
}

// create writes an empty up/down pair named <UTC timestamp>_<name>.
func create(args []string) error {
	name := strings.Join(args, "_")
	if !migrationNamePattern.MatchString(name) {
		return errors.New("give a migration name of 1 to 64 characters a-z, 0-9 and _")
	}
	timestamp := clock.NowUTC().Format("20060102150405")
	up := fmt.Sprintf("migrations/%s_%s.up.sql", timestamp, name)
	down := fmt.Sprintf("migrations/%s_%s.down.sql", timestamp, name)
	if err := os.WriteFile(up, []byte("-- UP migration: every statement idempotent (IF NOT EXISTS)\n"), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(down, []byte("-- DOWN migration: every statement idempotent (IF EXISTS)\n"), 0o644); err != nil {
		return err
	}
	log.Printf("created %s and %s", up, down)
	return nil
}

// guardDestructiveCommand exits non-zero unless cmd may run: safe commands pass, destructive
// ones need the migratorguard conditions and the typed database name.
func guardDestructiveCommand(cfg *config.Config, cmd migratorguard.Command) {
	needsConfirmation, err := migratorguard.Check(cmd, cfg.AppEnv, cfg.AllowSchemaDown, stdinIsTerminal())
	if err != nil {
		log.Fatalf("refusing %q: %v", cmd, err)
	}
	if !needsConfirmation {
		return
	}
	fmt.Printf("%q drops data in database %q (APP_ENV=%s).\nType the database name to confirm: ", cmd, cfg.Database.Name, cfg.AppEnv)
	typed, readErr := bufio.NewReader(os.Stdin).ReadString('\n')
	if readErr != nil && typed == "" {
		log.Fatalf("refusing %q: no confirmation read: %v", cmd, readErr)
	}
	if err := migratorguard.ConfirmDatabaseName(typed, cfg.Database.Name); err != nil {
		log.Fatalf("refusing %q: %v", cmd, err)
	}
}

// stdinIsTerminal reports whether stdin is an interactive terminal (a character device).
func stdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}
