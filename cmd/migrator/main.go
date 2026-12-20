// Command migrator applies the SQL migrations in migrations/ (internal/tools/migrator is the one code path,
// shared with the test harness: the lock, the check after the freeze, the repeatable permissions seed).
//
//	go run ./cmd/migrator up       apply every pending migration, then the permissions seed
//	go run ./cmd/migrator status   list the migrations and their state
//	go run ./cmd/migrator create X write a new numbered pair (only after the freeze, migrations.sum;
//	                               until then edit the init migration)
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
	"strings"

	"github.com/uptrace/bun/migrate"

	"new_project/internal/core/clock"
	"new_project/internal/core/config"
	"new_project/internal/core/database"
	"new_project/internal/tools/migrator"
	"new_project/internal/tools/migratorguard"
	"new_project/internal/tools/migsum"
)

// migratorReadTimeoutSeconds is the driver read timeout of the migrator (two hours): DDL on a
// big table must never be cut by the client.
const migratorReadTimeoutSeconds = 7200

// migrationsDir is read relative to the working directory (the repository root, or /app in the image).
const migrationsDir = "migrations"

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
	// create writes files only: it never connects, and before the freeze it refuses.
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
	// The destructive command's conditions are checked before connecting; the name is typed once the
	// group to undo is known.
	needsConfirmation := checkDestructiveCommand(cfg, cmd)

	if err := run(context.Background(), cfg, cmd, needsConfirmation); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, cfg *config.Config, cmd migratorguard.Command, needsConfirmation bool) (err error) {
	db, err := database.NewPostgresDB(cfg.Database)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()

	m, err := migrator.New(db, migrationsDir, migrator.Options{DevLike: config.IsDevLikeEnv(cfg.AppEnv)})
	if err != nil {
		return err
	}
	switch cmd {
	case migratorguard.CommandUp:
		res, err := m.Up(ctx)
		for _, w := range res.Warnings {
			log.Printf("WARNING: %s", w)
		}
		if err != nil {
			return err
		}
		if res.Group.IsZero() {
			log.Println("the database is up to date")
		} else {
			log.Printf("migrated %d files (group %d): %s", len(res.Group.Migrations), res.Group.ID, migrator.GroupFiles(res.Group))
		}
		if res.HasSeed {
			log.Printf("Permissions seed: %d new codes", res.SeedRows)
		}
	case migratorguard.CommandDown:
		group, err := m.Down(ctx, func(g *migrate.MigrationGroup) error {
			log.Printf("the last group (#%d) is: %s", g.ID, migrator.GroupFiles(g))
			if needsConfirmation {
				return confirmDatabaseName(cfg, cmd)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if group.IsZero() {
			log.Println("no applied migration to roll back")
		} else {
			log.Printf("rolled back %d files", len(group.Migrations))
		}
	case migratorguard.CommandStatus:
		st, err := m.Status(ctx)
		if err != nil {
			return fmt.Errorf("status: %w", err)
		}
		log.Printf("migrations:\n%s", st)
	}
	return nil
}

// create writes a new numbered pair after the freeze (migsum.Create); before it, it refuses.
func create(args []string) error {
	if len(args) < 1 {
		return errors.New("give a name for the migration, e.g. go run ./cmd/migrator create add_user_notes")
	}
	files, err := migsum.Create(migrationsDir, strings.Join(args, "_"), clock.NowUTC())
	if err != nil {
		return fmt.Errorf("create refused: %w", err)
	}
	log.Printf("created in %s/: %s; edit them, and when final pin them: %s", migrationsDir, strings.Join(files, ", "), migsum.AddCommand)
	return nil
}

// checkDestructiveCommand exits non-zero unless cmd may run, before anything connects: safe commands pass;
// destructive ones need the migratorguard conditions and report that the database name must be typed.
func checkDestructiveCommand(cfg *config.Config, cmd migratorguard.Command) bool {
	needsConfirmation, err := migratorguard.Check(cmd, cfg.AppEnv, cfg.AllowSchemaDown, stdinIsTerminal())
	if err != nil {
		log.Fatalf("refusing %q: %v", cmd, err)
	}
	return needsConfirmation
}

// confirmDatabaseName asks for the typed database name; a wrong or missing answer is the refusal.
func confirmDatabaseName(cfg *config.Config, cmd migratorguard.Command) error {
	fmt.Printf("%q drops data in database %q (APP_ENV=%s).\nType the database name to confirm: ", cmd, cfg.Database.Name, cfg.AppEnv)
	typed, readErr := bufio.NewReader(os.Stdin).ReadString('\n')
	if readErr != nil && typed == "" {
		return fmt.Errorf("refusing %q: no confirmation read: %w", cmd, readErr)
	}
	if err := migratorguard.ConfirmDatabaseName(typed, cfg.Database.Name); err != nil {
		return fmt.Errorf("refusing %q: %w", cmd, err)
	}
	return nil
}

// stdinIsTerminal reports whether stdin is an interactive terminal (a character device).
func stdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}
