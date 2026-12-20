package schema_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/tools/migsum"
	"new_project/tests/internal/testutil"
)

// The migration phase guards. Before the freeze (no migrations/migrations.sum) migrations/ holds only the init
// pair and (with the access module) the repeatable seed; after it every file is pinned by its sha256 and every numbered file follows the
// rules of CONTRIBUTING.md "Migrations and the freeze". The logic lives in internal/tools/migsum (the migrator
// runs the same check before up and down); these tests run it on the real tree and on planted copies.

// sampleMigrations are the numbered sample files of testdata/migrations, in name order. They create and
// change their own table (sample_notes), so they run in every tree, with or without the optional modules.
var sampleMigrations = []string{
	"20270101000000_sample_notes.tx.down.sql",
	"20270101000000_sample_notes.tx.up.sql",
	"20270101000100_sample_notes_index.down.sql",
	"20270101000100_sample_notes_index.up.sql",
	"20270101000200_sample_notes_comment.tx.down.sql",
	"20270101000200_sample_notes_comment.tx.up.sql",
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	raw, err := os.ReadFile(from)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(to), 0o755))
	require.NoError(t, os.WriteFile(to, raw, 0o644))
}

func writeMigFile(t *testing.T, dir, name, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
}

// newPhase1Dir copies the real init pair and the repeatable seed (when the tree has one) into a temp
// migrations folder (a copy of today's tree before the freeze).
func newPhase1Dir(t *testing.T) string {
	t.Helper()
	realDir, err := testutil.MigrationsDir()
	require.NoError(t, err)
	dir := filepath.Join(t.TempDir(), "migrations")
	up := initUpName(t)
	for _, name := range []string{up, strings.Replace(up, ".up.sql", ".down.sql", 1)} {
		copyFile(t, filepath.Join(realDir, name), filepath.Join(dir, name))
	}
	if _, err := os.Stat(migsum.SeedPath(realDir)); err == nil {
		copyFile(t, migsum.SeedPath(realDir), migsum.SeedPath(dir))
	}
	return dir
}

// newFrozenDir is newPhase1Dir after the freeze, plus the given testdata/mig1 samples, pinned with Add when
// pin is true.
func newFrozenDir(t *testing.T, pin bool, samples ...string) string {
	t.Helper()
	dir := newPhase1Dir(t)
	_, err := migsum.Freeze(dir)
	require.NoError(t, err)
	for _, s := range samples {
		copyFile(t, filepath.Join("testdata", "migrations", s), filepath.Join(dir, s))
	}
	if pin && len(samples) > 0 {
		_, err := migsum.Add(dir)
		require.NoError(t, err)
	}
	return dir
}

func requireProblem(t *testing.T, problems []string, parts ...string) {
	t.Helper()
	for _, p := range problems {
		ok := true
		for _, part := range parts {
			ok = ok && strings.Contains(p, part)
		}
		if ok {
			return
		}
	}
	require.Failf(t, "problem not reported", "want a problem with %q, got:\n%s", parts, strings.Join(problems, "\n"))
}

// TestMigrationsGuard_Tree runs the check of the tree's own phase, strictly: before the freeze only the init
// pair and the repeatable seed; after it every file pinned and every numbered file within the rules.
func TestMigrationsGuard_Tree(t *testing.T) {
	t.Parallel()
	dir, err := testutil.MigrationsDir()
	require.NoError(t, err)
	problems, err := migsum.Check(dir)
	require.NoError(t, err)
	assert.Empty(t, problems, "migrations/ fails its phase check")
}

func TestMigrationsGuard_BeforeFreeze_Planted(t *testing.T) {
	t.Parallel()
	clean := newPhase1Dir(t)
	problems, err := migsum.CheckBeforeFreeze(clean)
	require.NoError(t, err)
	assert.Empty(t, problems, "a copy of the real tree is clean")

	cases := []struct {
		name  string
		plant func(dir string)
		want  []string
	}{
		{"extra numbered file", func(dir string) {
			writeMigFile(t, dir, "20270101000000_add_note.tx.up.sql", "SET LOCAL lock_timeout = '5s';\n")
		}, []string{"20270101000000_add_note.tx.up.sql", migsum.BeforeFreezeMessage}},
		{"a numbered seed", func(dir string) {
			writeMigFile(t, dir, "20261001114152_seed_permissions.up.sql", "SELECT 1;\n")
		}, []string{"20261001114152_seed_permissions.up.sql", migsum.BeforeFreezeMessage}},
		{"extra folder", func(dir string) {
			writeMigFile(t, dir, "old/x.sql", "SELECT 1;\n")
		}, []string{"old/"}},
		{"numbered file in repeatable", func(dir string) {
			writeMigFile(t, dir, "repeatable/20270101000000_x.up.sql", "SELECT 1;\n")
		}, []string{"repeatable/20270101000000_x.up.sql"}},
		{"stray file", func(dir string) { writeMigFile(t, dir, "notes.txt", "x\n") }, []string{"notes.txt"}},
		{"another file in repeatable", func(dir string) {
			writeMigFile(t, dir, "repeatable/roles_seed.sql", "SELECT 1;\n")
		}, []string{"repeatable/roles_seed.sql", "only " + migsum.SeedFile}},
		{"init down missing", func(dir string) {
			require.NoError(t, os.Remove(filepath.Join(dir, strings.Replace(initUpName(t), ".up.sql", ".down.sql", 1))))
		}, []string{"found 1 up and 0 down"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := newPhase1Dir(t)
			c.plant(dir)
			problems, err := migsum.CheckBeforeFreeze(dir)
			require.NoError(t, err)
			requireProblem(t, problems, c.want...)
		})
	}
}

func TestMigrationsGuard_AfterFreeze_Planted(t *testing.T) {
	t.Parallel()
	clean := newFrozenDir(t, true, sampleMigrations...)
	r, err := migsum.CheckAfterFreeze(clean, false)
	require.NoError(t, err)
	assert.Empty(t, r.Problems, "a frozen copy with the pinned samples is clean")
	assert.Empty(t, r.Unpinned)
	problems, err := migsum.Check(clean)
	require.NoError(t, err)
	assert.Empty(t, problems, "Check dispatches on the marker")

	note := "20270101000000_sample_notes.tx.up.sql"
	initUp := initUpName(t)
	cases := []struct {
		name  string
		plant func(dir string)
		want  []string
	}{
		{"edited frozen file", func(dir string) {
			f, err := os.OpenFile(filepath.Join(dir, initUp), os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = f.WriteString("-- edited\n")
			require.NoError(t, err)
			require.NoError(t, f.Close())
		}, []string{initUp, migsum.EditedMessage}},
		{"edited numbered file", func(dir string) {
			writeMigFile(t, dir, note, "SET LOCAL lock_timeout = '5s';\nSELECT 2;\n")
		}, []string{note, migsum.EditedMessage}},
		{"listed file missing", func(dir string) {
			require.NoError(t, os.Remove(filepath.Join(dir, note)))
		}, []string{note, migsum.MissingMessage}},
		{"unlisted", func(dir string) {
			writeMigFile(t, dir, "20270201000000_more.tx.up.sql", "SET LOCAL lock_timeout = '5s';\n")
			writeMigFile(t, dir, "20270201000000_more.tx.down.sql", "SET LOCAL lock_timeout = '5s';\n")
		}, []string{"20270201000000_more.tx.up.sql", migsum.UnlistedMessage}},
		{"missing down", func(dir string) {
			writeMigFile(t, dir, "20270201000000_more.tx.up.sql", "SET LOCAL lock_timeout = '5s';\n")
		}, []string{"20270201000000_more", "no 20270201000000_more.tx.down.sql"}},
		{"up and down of different kinds", func(dir string) {
			writeMigFile(t, dir, "20270201000000_more.tx.up.sql", "SET LOCAL lock_timeout = '5s';\n")
			writeMigFile(t, dir, "20270201000000_more.down.sql", "SET lock_timeout = '5s';\n--bun:split\nDROP INDEX CONCURRENTLY IF EXISTS x;\n")
		}, []string{"no 20270201000000_more.tx.down.sql"}},
		{"older-named new file", func(dir string) {
			writeMigFile(t, dir, "20260601000000_older.tx.up.sql", "SET LOCAL lock_timeout = '5s';\n")
			writeMigFile(t, dir, "20260601000000_older.tx.down.sql", "SET LOCAL lock_timeout = '5s';\n")
		}, []string{"20260601000000_older.tx.up.sql", migsum.OrderMessage}},
		{"sum out of order", func(dir string) {
			raw, err := os.ReadFile(filepath.Join(dir, migsum.SumFile))
			require.NoError(t, err)
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			lines[0], lines[len(lines)-1] = lines[len(lines)-1], lines[0]
			writeMigFile(t, dir, migsum.SumFile, strings.Join(lines, "\n")+"\n")
		}, []string{migsum.OrderMessage}},
		{"shared timestamp", func(dir string) {
			writeMigFile(t, dir, "20270201000000_a.tx.up.sql", "SET LOCAL lock_timeout = '5s';\n")
			writeMigFile(t, dir, "20270201000000_a.tx.down.sql", "SET LOCAL lock_timeout = '5s';\n")
			writeMigFile(t, dir, "20270201000000_b.tx.up.sql", "SET LOCAL lock_timeout = '5s';\n")
			writeMigFile(t, dir, "20270201000000_b.tx.down.sql", "SET LOCAL lock_timeout = '5s';\n")
		}, []string{"20270201000000", migsum.SharedTSMessage}},
		{"missing lock_timeout", func(dir string) {
			writeMigFile(t, dir, "20270201000000_more.tx.up.sql", "ALTER TABLE users ADD COLUMN IF NOT EXISTS x int;\n")
			writeMigFile(t, dir, "20270201000000_more.tx.down.sql", "SET LOCAL lock_timeout = '5s';\n")
		}, []string{"20270201000000_more.tx.up.sql", migsum.LockMessageTx}},
		{"tx file with a session lock_timeout", func(dir string) {
			writeMigFile(t, dir, "20270201000000_more.tx.up.sql", "SET lock_timeout = '5s';\n")
			writeMigFile(t, dir, "20270201000000_more.tx.down.sql", "SET LOCAL lock_timeout = '5s';\n")
		}, []string{"20270201000000_more.tx.up.sql", migsum.LockMessageTx}},
		{"non-tx file without lock_timeout", func(dir string) {
			writeMigFile(t, dir, "20270201000000_ix.up.sql", "CREATE INDEX CONCURRENTLY IF NOT EXISTS x ON users (id);\n")
			writeMigFile(t, dir, "20270201000000_ix.down.sql", "SET lock_timeout = '5s';\n--bun:split\nDROP INDEX CONCURRENTLY IF EXISTS x;\n")
		}, []string{"20270201000000_ix.up.sql", migsum.LockMessageNoTx}},
		{"CONCURRENTLY in a tx file", func(dir string) {
			writeMigFile(t, dir, "20270201000000_ix.tx.up.sql", "SET LOCAL lock_timeout = '5s';\nCREATE INDEX CONCURRENTLY IF NOT EXISTS x ON users (id);\n")
			writeMigFile(t, dir, "20270201000000_ix.tx.down.sql", "SET LOCAL lock_timeout = '5s';\n")
		}, []string{"20270201000000_ix.tx.up.sql", "CONCURRENTLY cannot run in a transaction"}},
		{"non-tx file without CONCURRENTLY", func(dir string) {
			writeMigFile(t, dir, "20270201000000_more.up.sql", "SET lock_timeout = '5s';\n--bun:split\nALTER TABLE users ADD COLUMN IF NOT EXISTS x int;\n")
			writeMigFile(t, dir, "20270201000000_more.down.sql", "SET lock_timeout = '5s';\n--bun:split\nALTER TABLE users DROP COLUMN IF EXISTS x;\n")
		}, []string{"20270201000000_more.up.sql", "only for CREATE / DROP INDEX CONCURRENTLY"}},
		{"non-tx file with two statements in a chunk", func(dir string) {
			writeMigFile(t, dir, "20270201000000_ix.up.sql", "SET lock_timeout = '5s';\n--bun:split\nDROP INDEX CONCURRENTLY IF EXISTS x; CREATE INDEX CONCURRENTLY IF NOT EXISTS x ON users (id);\n")
			writeMigFile(t, dir, "20270201000000_ix.down.sql", "SET lock_timeout = '5s';\n--bun:split\nDROP INDEX CONCURRENTLY IF EXISTS x;\n")
		}, []string{"20270201000000_ix.up.sql", "one statement per --bun:split chunk"}},
		{"not idempotent", func(dir string) {
			writeMigFile(t, dir, "20270201000000_more.tx.up.sql", "SET LOCAL lock_timeout = '5s';\n"+
				"-- CREATE TABLE in a comment is fine\nCREATE TABLE t (id int);\nALTER TABLE t ADD COLUMN x int;\n"+
				"SELECT 'DROP TABLE in a string is fine';\n")
			writeMigFile(t, dir, "20270201000000_more.tx.down.sql", "SET LOCAL lock_timeout = '5s';\nDROP TABLE t;\n")
		}, []string{"CREATE TABLE without IF NOT EXISTS"}},
		{"stray folder", func(dir string) { writeMigFile(t, dir, "drafts/x.sql", "SELECT 1;\n") }, []string{"drafts/"}},
		{"CONCURRENTLY without the drop first", func(dir string) {
			writeMigFile(t, dir, "20270201000000_ix.up.sql", "SET lock_timeout = '5s';\n--bun:split\nCREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS ux ON users (id);\n")
			writeMigFile(t, dir, "20270201000000_ix.down.sql", "SET lock_timeout = '5s';\n--bun:split\nDROP INDEX CONCURRENTLY IF EXISTS ux;\n")
		}, []string{"20270201000000_ix.up.sql", "needs a DROP INDEX CONCURRENTLY IF EXISTS ux before it"}},
		{"CONCURRENTLY with the drop after it", func(dir string) {
			writeMigFile(t, dir, "20270201000000_ix.up.sql", "SET lock_timeout = '5s';\n--bun:split\nCREATE INDEX CONCURRENTLY IF NOT EXISTS ix ON users (id);\n--bun:split\nDROP INDEX CONCURRENTLY IF EXISTS ix;\n")
			writeMigFile(t, dir, "20270201000000_ix.down.sql", "SET lock_timeout = '5s';\n--bun:split\nDROP INDEX CONCURRENTLY IF EXISTS ix;\n")
		}, []string{"20270201000000_ix.up.sql", "needs a DROP INDEX CONCURRENTLY IF EXISTS ix before it"}},
		{"unknown bun directive", func(dir string) {
			writeMigFile(t, dir, "20270201000000_ix.up.sql", "SET lock_timeout = '5s';\n--bun:split \nDROP INDEX CONCURRENTLY IF EXISTS ix;\n--bun:split\nCREATE INDEX CONCURRENTLY IF NOT EXISTS ix ON users (id);\n")
			writeMigFile(t, dir, "20270201000000_ix.down.sql", "SET lock_timeout = '5s';\n--bun:split\nDROP INDEX CONCURRENTLY IF EXISTS ix;\n")
		}, []string{"20270201000000_ix.up.sql", "a --bun: line other than exactly --bun:split"}},
		{"lock_timeout 0", func(dir string) {
			writeMigFile(t, dir, "20270201000000_more.tx.up.sql", "SET LOCAL lock_timeout = '0';\n")
			writeMigFile(t, dir, "20270201000000_more.tx.down.sql", "SET LOCAL lock_timeout = 0;\n")
		}, []string{"20270201000000_more.tx.up.sql", "lock_timeout 0 waits forever"}},
		{"timestamp of another length", func(dir string) {
			writeMigFile(t, dir, "2027020100000_short.tx.up.sql", "SET LOCAL lock_timeout = '5s';\n")
		}, []string{"2027020100000_short.tx.up.sql", "not a migration file name"}},
		{"a new pair named like the init", func(dir string) {
			writeMigFile(t, dir, "20270201000000_init_schema.up.sql", "ALTER TABLE users ADD COLUMN IF NOT EXISTS x int;\n")
			writeMigFile(t, dir, "20270201000000_init_schema.down.sql", "ALTER TABLE users DROP COLUMN IF EXISTS x;\n")
		}, []string{"20270201000000_init_schema.up.sql", migsum.LockMessageNoTx}},
		{"a sum line that is no migration file", func(dir string) {
			f, err := os.OpenFile(filepath.Join(dir, migsum.SumFile), os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = f.WriteString(strings.Repeat("a", 64) + "  repeatable/permissions_seed.sql\n")
			require.NoError(t, err)
			require.NoError(t, f.Close())
		}, []string{"repeatable/permissions_seed.sql", "not a migration file name"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := newFrozenDir(t, true, sampleMigrations...)
			c.plant(dir)
			r, err := migsum.CheckAfterFreeze(dir, false)
			require.NoError(t, err)
			requireProblem(t, r.Problems, c.want...)
		})
	}

	t.Run("not idempotent names every form", func(t *testing.T) {
		t.Parallel()
		dir := newFrozenDir(t, true, sampleMigrations...)
		writeMigFile(t, dir, "20270201000000_more.tx.up.sql", "SET LOCAL lock_timeout = '5s';\n"+
			"-- CREATE TABLE in a comment is fine\nCREATE TABLE t (id int);\nALTER TABLE t ADD COLUMN x int;\n"+
			"CREATE UNIQUE INDEX i ON t (id);\nSELECT 'DROP TABLE in a string is fine';\n"+
			"SELECT E'it\\'s; DROP TABLE in an E-string is fine';\n"+
			"CREATE OR REPLACE FUNCTION f() RETURNS int LANGUAGE sql AS $$ SELECT 1; DROP TABLE nothing $$;\n")
		writeMigFile(t, dir, "20270201000000_more.tx.down.sql", "SET LOCAL lock_timeout = '5s';\nDROP TABLE t;\nALTER TABLE u DROP CONSTRAINT c;\n")
		r, err := migsum.CheckAfterFreeze(dir, false)
		require.NoError(t, err)
		var mine []string
		for _, p := range r.Problems {
			if strings.HasPrefix(p, "20270201000000_more.") && !strings.Contains(p, migsum.UnlistedMessage) {
				mine = append(mine, p)
			}
		}
		assert.ElementsMatch(t, []string{
			"20270201000000_more.tx.up.sql: CREATE TABLE without IF NOT EXISTS",
			"20270201000000_more.tx.up.sql: ADD COLUMN without IF NOT EXISTS",
			"20270201000000_more.tx.up.sql: CREATE INDEX without IF NOT EXISTS",
			"20270201000000_more.tx.down.sql: DROP TABLE without IF EXISTS",
			"20270201000000_more.tx.down.sql: DROP CONSTRAINT without IF EXISTS",
		}, mine, "comments, strings and dollar-quoted bodies are not statements")
	})

	t.Run("dev-like accepts only newer unpinned files", func(t *testing.T) {
		t.Parallel()
		dir := newFrozenDir(t, true, sampleMigrations...)
		writeMigFile(t, dir, "20270201000000_more.tx.up.sql", "SET LOCAL lock_timeout = '5s';\n")
		writeMigFile(t, dir, "20270201000000_more.tx.down.sql", "SET LOCAL lock_timeout = '5s';\n")
		r, err := migsum.CheckAfterFreeze(dir, true)
		require.NoError(t, err)
		assert.Empty(t, r.Problems)
		assert.Equal(t, []string{"20270201000000_more.tx.down.sql", "20270201000000_more.tx.up.sql"}, r.Unpinned)

		writeMigFile(t, dir, "20260601000000_older.tx.up.sql", "SET LOCAL lock_timeout = '5s';\n")
		writeMigFile(t, dir, "20260601000000_older.tx.down.sql", "SET LOCAL lock_timeout = '5s';\n")
		r, err = migsum.CheckAfterFreeze(dir, true)
		require.NoError(t, err)
		requireProblem(t, r.Problems, "20260601000000_older.tx.up.sql", migsum.OrderMessage)
	})
}
