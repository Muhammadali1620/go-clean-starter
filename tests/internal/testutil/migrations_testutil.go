package testutil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"

	"new_project/internal/tools/migrator"
)

// MigrationsDir is migrations/ of the repository.
func MigrationsDir() (string, error) {
	root, err := RepoRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "migrations"), nil
}

// DiscoverMigrations loads migrations/ from the repository root the way bun's migrator sees it (what
// internal/tools/migrator discovers).
func DiscoverMigrations() (*migrate.Migrations, error) {
	dir, err := MigrationsDir()
	if err != nil {
		return nil, err
	}
	migrations := migrate.NewMigrations()
	if err := migrations.Discover(os.DirFS(dir)); err != nil {
		return nil, fmt.Errorf("failed to discover migrations: %w", err)
	}
	return migrations, nil
}

// NewMigrator returns the shared migrator (internal/tools/migrator, the code path of cmd/migrator) for the
// repository's migrations/. The harness runs it as a dev-like migrator (APP_ENV=testing).
func NewMigrator(db *bun.DB) (*migrator.Migrator, error) {
	dir, err := MigrationsDir()
	if err != nil {
		return nil, err
	}
	return migrator.New(db, dir, migrator.Options{DevLike: true})
}

// MigrateUp applies all pending migrations and the repeatable permissions seed, like `go run ./cmd/migrator up`.
func MigrateUp(ctx context.Context, db *bun.DB) (*migrate.MigrationGroup, error) {
	m, err := NewMigrator(db)
	if err != nil {
		return nil, err
	}
	res, err := m.Up(ctx)
	if err != nil {
		return nil, err
	}
	return res.Group, nil
}

// MigrateDown rolls back the last migration group, like `go run ./cmd/migrator down`.
func MigrateDown(ctx context.Context, db *bun.DB) (*migrate.MigrationGroup, error) {
	m, err := NewMigrator(db)
	if err != nil {
		return nil, err
	}
	return m.Down(ctx, nil)
}
