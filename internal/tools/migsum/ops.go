package migsum

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ErrFrozen is Freeze's refusal when the sum exists.
var ErrFrozen = errors.New(SumFile + " exists: the freeze is done once")

// ErrNotFrozen is the refusal of Add and Create before the freeze.
var ErrNotFrozen = errors.New("no " + SumFile + ": before the freeze there are no numbered migrations: change the init file (AGENTS.md \"Database and migrations\")")

// Freeze writes the sum of dir once (the first-install day): one line per top-level .sql file, sorted by name.
// It refuses when the sum exists or when dir fails the phase-1 check (only the init pair and the repeatable
// seed may be frozen).
func Freeze(dir string) ([]string, error) {
	frozen, err := IsFrozen(dir)
	if err != nil {
		return nil, err
	}
	if frozen {
		return nil, ErrFrozen
	}
	problems, err := CheckBeforeFreeze(dir)
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("refusing to freeze:\n  %s", strings.Join(problems, "\n  "))
	}
	l, err := readLayout(dir)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, name := range l.sqlFiles {
		hash, err := HashFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b, "%s  %s\n", hash, name)
	}
	if err := writeNew(filepath.Join(dir, SumFile), b.String()); err != nil {
		return nil, err
	}
	return l.sqlFiles, nil
}

// Add appends the lines of the files the sum does not list yet, sorted, and never changes an existing line.
// It refuses (naming the files) when any check of the tree fails: a listed file edited or missing, a new file
// sorting before the last listed line, a broken pair or a numbered-file rule. A second run adds nothing.
func Add(dir string) ([]string, error) {
	frozen, err := IsFrozen(dir)
	if err != nil {
		return nil, err
	}
	if !frozen {
		return nil, ErrNotFrozen
	}
	r, err := CheckAfterFreeze(dir, true)
	if err != nil {
		return nil, err
	}
	if len(r.Problems) > 0 {
		return nil, fmt.Errorf("refusing to add:\n  %s", strings.Join(r.Problems, "\n  "))
	}
	if len(r.Unpinned) == 0 {
		return nil, nil
	}
	var b strings.Builder
	for _, name := range r.Unpinned {
		hash, err := HashFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b, "%s  %s\n", hash, name)
	}
	if err := appendTo(filepath.Join(dir, SumFile), b.String()); err != nil {
		return nil, err
	}
	return r.Unpinned, nil
}

// createNameRe is the name part a new migration may use (./ops create-migration allows the same).
var createNameRe = regexp.MustCompile(`^[a-z0-9_]+$`)

// Create writes a new transactional pair <timestamp>_<name>.tx.up.sql / .tx.down.sql with the header
// template, after the freeze only. It does not pin the files: Add does that when they are final.
func Create(dir, name string, now time.Time) ([]string, error) {
	frozen, err := IsFrozen(dir)
	if err != nil {
		return nil, err
	}
	if !frozen {
		return nil, ErrNotFrozen
	}
	if !createNameRe.MatchString(name) {
		return nil, fmt.Errorf("migration name %q: use only a-z, 0-9 and _", name)
	}
	if name == initComment {
		return nil, fmt.Errorf("migration name %q is the init migration's", name)
	}
	ts := now.UTC().Format("20060102150405")
	up := fmt.Sprintf("%s_%s.tx.up.sql", ts, name)
	down := fmt.Sprintf("%s_%s.tx.down.sql", ts, name)
	if err := writeNew(filepath.Join(dir, up), fileTemplate(name, "UP")); err != nil {
		return nil, err
	}
	if err := writeNew(filepath.Join(dir, down), fileTemplate(name, "DOWN (undoes the up file)")); err != nil {
		if rmErr := os.Remove(filepath.Join(dir, up)); rmErr != nil {
			return nil, errors.Join(err, rmErr)
		}
		return nil, err
	}
	return []string{up, down}, nil
}

func fileTemplate(name, what string) string {
	return fmt.Sprintf(`-- %s: %s. Transactional (.tx.): bun runs the whole file in one transaction.
-- Rules (CONTRIBUTING.md "Migrations and the freeze"):
--   * idempotent: IF [NOT] EXISTS on every CREATE / ADD COLUMN / DROP; an ADD CONSTRAINT
--     follows a DROP CONSTRAINT IF EXISTS of the same name;
--   * a big table: expand / contract (a nullable column -> a batched backfill by a task ->
--     a NOT VALID constraint -> VALIDATE), never a table rewrite under a lock;
--   * CREATE INDEX CONCURRENTLY: alone in a non-transactional pair (.up.sql / .down.sql);
--   * when final: %s (a pinned file is never edited again).
SET LOCAL lock_timeout = '%s';

`, name, what, AddCommand, LockTimeout)
}

// writeNew creates path with content; it never overwrites an existing file.
func writeNew(path, content string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		return errors.Join(err, f.Close())
	}
	return f.Close()
}

// appendTo appends content to the existing file path.
func appendTo(path, content string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		return errors.Join(err, f.Close())
	}
	return f.Close()
}
