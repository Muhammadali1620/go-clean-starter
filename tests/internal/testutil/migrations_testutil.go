package testutil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"
)

// DiscoverMigrations loads migrations/ from the repository root exactly like cmd/migrator does.
func DiscoverMigrations() (*migrate.Migrations, error) {
	root, err := RepoRoot()
	if err != nil {
		return nil, err
	}
	migrations := migrate.NewMigrations()
	if err := migrations.Discover(os.DirFS(filepath.Join(root, "migrations"))); err != nil {
		return nil, fmt.Errorf("failed to discover migrations: %w", err)
	}
	return migrations, nil
}

// NewMigrator returns an initialised bun migrator (bookkeeping tables created) for db.
func NewMigrator(ctx context.Context, db *bun.DB) (*migrate.Migrator, error) {
	migrations, err := DiscoverMigrations()
	if err != nil {
		return nil, err
	}
	migrator := migrate.NewMigrator(db, migrations)
	if err := migrator.Init(ctx); err != nil {
		return nil, fmt.Errorf("failed to initialise migrator: %w", err)
	}
	return migrator, nil
}

// MigrateUp applies all pending migrations, like `go run ./cmd/migrator up`.
func MigrateUp(ctx context.Context, db *bun.DB) (*migrate.MigrationGroup, error) {
	migrator, err := NewMigrator(ctx, db)
	if err != nil {
		return nil, err
	}
	return migrator.Migrate(ctx)
}

// MigrateDown rolls back the last migration group, like `go run ./cmd/migrator down`.
func MigrateDown(ctx context.Context, db *bun.DB) (*migrate.MigrationGroup, error) {
	migrator, err := NewMigrator(ctx, db)
	if err != nil {
		return nil, err
	}
	return migrator.Rollback(ctx)
}
