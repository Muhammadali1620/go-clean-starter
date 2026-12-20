// Package migrator is the one migration code path: cmd/migrator and the test harness both run it. It wraps
// bun's migrate package with the rules bun does not have:
//   - one migrator per database at a time: a session advisory lock taken with pg_try_advisory_lock, so a
//     second migrator fails at once and a killed one never leaves a lock behind (bun's own Lock is a table row
//     that would);
//   - after the freeze (migrations/migrations.sum) the tree is checked before up and down: an edited or
//     unpinned file never reaches a production-like database;
//   - a migration is recorded only after it succeeded (bun marks it before running it by default);
//   - lock_timeout is reset around every file, so a non-transactional file's session setting never leaks into
//     later files on bun's pooled connection;
//   - the repeatable permissions seed (the access module's, when present) runs after the numbered files on
//     every up;
//   - a file that holds no statement (only blank and "--" lines: the init migration of a tree without the
//     auth and access modules) runs as an empty file; PostgreSQL would refuse its comments as an empty query.
package migrator

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"strings"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"

	"new_project/internal/tools/migsum"
)

// LockNS is the advisory lock class of the migrator ("MIGR"; key 0). Advisory locks are per database.
const LockNS int32 = 0x4D494752

// unlockTimeout bounds the unlock statement, which runs even when the caller's context is done.
const unlockTimeout = 30 * time.Second

// ErrLocked is returned when another migrator holds the lock of the database.
var ErrLocked = errors.New("another migrator is running")

// Options configure a Migrator.
type Options struct {
	// DevLike accepts unpinned files that sort after the sum's last line, with a warning (a development or
	// testing database runs a new file before it is final). A production-like migrator refuses them.
	DevLike bool
	// AfterLockForTests, when set, runs right after the lock is taken (a test seam; cmd/migrator never sets
	// it).
	AfterLockForTests func()
}

// Migrator runs the migrations of one directory on one database.
type Migrator struct {
	db   *bun.DB
	dir  string
	opts Options
	bun  *migrate.Migrator
}

// New discovers the migrations of dir (bun reads *.up.sql / *.down.sql, subfolders included, so
// repeatable/permissions_seed.sql is not one of them).
func New(db *bun.DB, dir string, opts Options) (*Migrator, error) {
	ms := migrate.NewMigrations()
	if err := ms.Discover(noStatementFS{os.DirFS(dir)}); err != nil {
		return nil, fmt.Errorf("discover migrations in %s: %w", dir, err)
	}
	resetLockTimeout := func(ctx context.Context, conn bun.IConn, _ *migrate.Migration) error {
		if _, err := conn.ExecContext(ctx, "RESET lock_timeout"); err != nil {
			return fmt.Errorf("reset lock_timeout: %w", err)
		}
		return nil
	}
	bm := migrate.NewMigrator(db, ms,
		migrate.WithMarkAppliedOnSuccess(true),
		migrate.BeforeMigration(resetLockTimeout),
		migrate.AfterMigration(resetLockTimeout),
	)
	return &Migrator{db: db, dir: dir, opts: opts, bun: bm}, nil
}

// noStatementFS serves an SQL file that holds no statement as an empty file, which bun skips; every other
// file and folder is served as is. bun opens a migration's file when it runs it.
type noStatementFS struct{ fs.FS }

func (f noStatementFS) Open(name string) (fs.File, error) {
	if !strings.HasSuffix(name, ".sql") {
		return f.FS.Open(name)
	}
	raw, err := fs.ReadFile(f.FS, name)
	if err != nil {
		return nil, err
	}
	file, err := f.FS.Open(name)
	if err != nil || HasStatement(string(raw)) {
		return file, err
	}
	return emptyFile{file}, nil
}

// emptyFile reads as empty; Stat and Close are the real file's.
type emptyFile struct{ fs.File }

func (emptyFile) Read([]byte) (int, error) { return 0, io.EOF }

// HasStatement reports whether SQL text holds anything but blank lines and "--" comment lines. It is
// conservative: any other line (a block comment included) counts as a statement.
func HasStatement(sql string) bool {
	for _, line := range strings.Split(sql, "\n") {
		l := strings.TrimSpace(line)
		if l != "" && !strings.HasPrefix(l, "--") {
			return true
		}
	}
	return false
}

// UpResult is what Up did.
type UpResult struct {
	Group    *migrate.MigrationGroup // the files applied now (empty when none was pending)
	SeedRows int64                   // permission codes the seed inserted
	HasSeed  bool                    // the tree has a seed (the access module is present)
	Warnings []string                // unpinned files a dev-like migrator applied anyway
}

// Up applies the pending migrations as one group, then the repeatable permissions seed, under the lock.
func (m *Migrator) Up(ctx context.Context) (*UpResult, error) {
	res := &UpResult{Group: new(migrate.MigrationGroup)}
	err := m.locked(ctx, func() error {
		warnings, err := m.checkTree()
		if err != nil {
			return err
		}
		res.Warnings = warnings
		group, err := m.bun.Migrate(ctx)
		if err != nil {
			return fmt.Errorf("migration failed: %w", err)
		}
		res.Group = group
		rows, hasSeed, err := m.applySeed(ctx)
		if err != nil {
			return err
		}
		res.SeedRows, res.HasSeed = rows, hasSeed
		return nil
	})
	return res, err
}

// Down rolls back the last group under the lock. confirm (may be nil) sees the group before anything is
// undone; its error aborts the rollback. An empty group is returned without calling confirm.
func (m *Migrator) Down(ctx context.Context, confirm func(*migrate.MigrationGroup) error) (*migrate.MigrationGroup, error) {
	group := new(migrate.MigrationGroup)
	err := m.locked(ctx, func() error {
		if _, err := m.checkTree(); err != nil {
			return err
		}
		ms, err := m.bun.MigrationsWithStatus(ctx)
		if err != nil {
			return err
		}
		last := ms.LastGroup()
		if err := m.refuseOrphanAbove(ctx, last.ID); err != nil {
			return err
		}
		if last.IsZero() {
			return nil
		}
		if confirm != nil {
			if err := confirm(last); err != nil {
				return err
			}
		}
		group, err = m.bun.Rollback(ctx)
		if err != nil {
			return fmt.Errorf("rollback failed: %w", err)
		}
		return nil
	})
	return group, err
}

// Status is the state of the database's migrations.
type Status struct {
	Migrations migrate.MigrationSlice // every discovered migration, ascending, applied ones with their group
	Missing    []string               // applied rows whose file is gone
	HasSeed    bool                   // the tree has the repeatable permissions seed
}

// Status reads the migrations' state. It takes the lock too (bun's tables are created under it on a new
// database), so during a running migrator it fails at once with ErrLocked.
func (m *Migrator) Status(ctx context.Context) (*Status, error) {
	var st *Status
	err := m.locked(ctx, func() error {
		ms, err := m.bun.MigrationsWithStatus(ctx)
		if err != nil {
			return err
		}
		missing, err := m.bun.MissingMigrations(ctx)
		if err != nil {
			return err
		}
		hasSeed, err := m.hasSeed()
		if err != nil {
			return err
		}
		st = &Status{Migrations: ms, HasSeed: hasSeed}
		for _, mig := range missing {
			st.Missing = append(st.Missing, mig.Name)
		}
		return nil
	})
	return st, err
}

// refuseOrphanAbove refuses a rollback while an applied migration whose file is gone sits in the last group or
// above: bun computes the last group over the files it finds, so it would
// skip that group and undo an older one (a lane renamed an applied, unpinned file).
func (m *Migrator) refuseOrphanAbove(ctx context.Context, lastGroup int64) error {
	missing, err := m.bun.MissingMigrations(ctx)
	if err != nil {
		return err
	}
	for _, mig := range missing {
		if mig.GroupID < lastGroup {
			continue
		}
		return fmt.Errorf("refusing to roll back: migration %s (group %d) is applied but its file is gone, so down "+
			"would skip it and undo an older group; put the file back under its old name, roll it back, then rename it", mig.Name, mig.GroupID)
	}
	return nil
}

// Pending returns the names of the discovered migrations not applied yet.
func (s *Status) Pending() []string {
	var names []string
	for _, mig := range s.Migrations.Unapplied() {
		names = append(names, mig.String())
	}
	return names
}

// String renders the status for the operator.
func (s *Status) String() string {
	var b strings.Builder
	for _, mig := range s.Migrations {
		if mig.IsApplied() {
			fmt.Fprintf(&b, "  applied  group %d  %s\n", mig.GroupID, mig.String())
		} else {
			fmt.Fprintf(&b, "  pending           %s\n", mig.String())
		}
	}
	if len(s.Migrations.Unapplied()) == 0 {
		b.WriteString("Nothing pending.\n")
	}
	for _, name := range s.Missing {
		fmt.Fprintf(&b, "WARNING: migration %s is applied but its file is missing\n", name)
	}
	if s.HasSeed {
		fmt.Fprintf(&b, "Permissions seed (%s/%s): applied by every up.\n", migsum.RepeatableDir, migsum.SeedFile)
	}
	return b.String()
}

// GroupFiles lists a group's migrations for the operator.
func GroupFiles(g *migrate.MigrationGroup) string {
	names := make([]string, 0, len(g.Migrations))
	for _, mig := range g.Migrations {
		names = append(names, mig.String())
	}
	return strings.Join(names, ", ")
}

// checkTree checks the directory after the freeze; before it there is nothing to check here (the gate's
// guard owns the phase-1 rules). It returns the warnings of the unpinned files a dev-like migrator accepts.
func (m *Migrator) checkTree() ([]string, error) {
	frozen, err := migsum.IsFrozen(m.dir)
	if err != nil {
		return nil, err
	}
	if !frozen {
		return nil, nil
	}
	r, err := migsum.CheckAfterFreeze(m.dir, m.opts.DevLike)
	if err != nil {
		return nil, err
	}
	if len(r.Problems) > 0 {
		return nil, fmt.Errorf("refusing to migrate: %s fails its check:\n  %s", m.dir, strings.Join(r.Problems, "\n  "))
	}
	var warnings []string
	for _, name := range r.Unpinned {
		warnings = append(warnings, fmt.Sprintf("%s: not pinned yet: run %s when final", name, migsum.AddCommand))
	}
	return warnings, nil
}

// hasSeed reports whether the tree has the repeatable permissions seed (the access module writes it).
func (m *Migrator) hasSeed() (bool, error) {
	_, err := os.Stat(migsum.SeedPath(m.dir))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("check the permissions seed: %w", err)
}

// applySeed runs the repeatable permissions seed, when the tree has one, in its own transaction (idempotent:
// it inserts only the missing codes). It returns the inserted rows and whether a seed exists.
func (m *Migrator) applySeed(ctx context.Context) (int64, bool, error) {
	path := migsum.SeedPath(m.dir)
	seed, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read the permissions seed: %w", err)
	}
	var rows int64
	err = m.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout = '"+migsum.LockTimeout+"'"); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, string(seed))
		if err != nil {
			return err
		}
		rows, err = res.RowsAffected()
		return err
	})
	if err != nil {
		return 0, true, fmt.Errorf("apply the permissions seed %s: %w", path, err)
	}
	return rows, true, nil
}

// locked runs fn while this process holds the migrator's advisory lock of the database. The lock lives on a
// dedicated connection; a second migrator fails at once (pg_try_advisory_lock never waits). bun's tables are
// created under the lock, so two first runs never race on CREATE TABLE.
func (m *Migrator) locked(ctx context.Context, fn func() error) (err error) {
	if n := m.db.Stats().MaxOpenConnections; n == 1 {
		return errors.New("the migrator needs at least 2 database connections (one holds its lock)")
	}
	conn, err := m.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("migrator lock: %w", err)
	}
	var got bool
	var dbName string
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(?, 0), current_database()", LockNS).Scan(&got, &dbName); err != nil {
		return errors.Join(fmt.Errorf("migrator lock: %w", err), conn.Close())
	}
	if !got {
		if cerr := conn.Close(); cerr != nil {
			log.Printf("migrator: closing the lock connection: %v", cerr)
		}
		return fmt.Errorf("%w on database %s (advisory lock MIGR): wait for it to end, then run again", ErrLocked, dbName)
	}
	defer func() { releaseLock(conn) }()

	if m.opts.AfterLockForTests != nil {
		m.opts.AfterLockForTests()
	}
	if err := m.bun.Init(ctx); err != nil {
		return fmt.Errorf("init bun migration tables: %w", err)
	}
	return fn()
}

// releaseLock unlocks and returns the connection to the pool. When the unlock fails the connection is
// discarded instead: closing a pooled Conn would keep its session, and with it the lock.
func releaseLock(conn bun.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), unlockTimeout)
	defer cancel()
	var released bool
	err := conn.QueryRowContext(ctx, "SELECT pg_advisory_unlock(?, 0)", LockNS).Scan(&released)
	if err == nil && released {
		if cerr := conn.Close(); cerr != nil {
			log.Printf("migrator: closing the lock connection: %v", cerr)
		}
		return
	}
	log.Printf("migrator: unlock failed (released=%t, err=%v): discarding the connection ends its session and the lock", released, err)
	if rerr := conn.Raw(func(any) error { return driver.ErrBadConn }); rerr != nil && !errors.Is(rerr, driver.ErrBadConn) {
		log.Printf("migrator: discarding the lock connection: %v", rerr)
	}
	if cerr := conn.Close(); cerr != nil && !errors.Is(cerr, driver.ErrBadConn) && !errors.Is(cerr, sql.ErrConnDone) {
		log.Printf("migrator: closing the lock connection: %v", cerr)
	}
}
