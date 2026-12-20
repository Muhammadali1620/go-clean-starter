package schema_test

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"new_project/internal/tools/migrator"
	"new_project/tests/internal/testutil"
)

// execScript runs a migration script as the migrator does: a script with no statement (only blank and
// "--" lines: the init file of a tree without the auth and access modules) runs as nothing.
func execScript(ctx context.Context, db bun.IDB, sql string) error {
	if !migrator.HasStatement(sql) {
		return nil
	}
	_, err := db.ExecContext(ctx, sql)
	return err
}

// initUpName is the one init migration's up script (*_init_schema.up.sql); there is exactly one
// until the switch to numbered migrations.
func initUpName(t *testing.T) string {
	t.Helper()
	root, err := testutil.RepoRoot()
	require.NoError(t, err)
	matches, err := filepath.Glob(filepath.Join(root, "migrations", "*_init_schema.up.sql"))
	require.NoError(t, err)
	require.Len(t, matches, 1, "exactly one init migration")
	return filepath.Base(matches[0])
}

func readMigration(t *testing.T, name string) string {
	t.Helper()
	root, err := testutil.RepoRoot()
	require.NoError(t, err)
	raw, err := os.ReadFile(filepath.Join(root, "migrations", name))
	require.NoError(t, err)
	return string(raw)
}

// TestInitMigration_RerunIsIdempotent applies the init file twice to one database. Every
// statement must be idempotent, so the catalog stays identical. It also covers
// the old "block duplicated by mistake" hazard in general.
func TestInitMigration_RerunIsIdempotent(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	before := catalogEntries(t, tdb.DB)

	require.NoError(t, execScript(context.Background(), tdb.DB, readMigration(t, initUpName(t))))

	diff := diffCatalogs(before, catalogEntries(t, tdb.DB))
	require.Empty(t, diff, "a second run of the init file changed:\n%s", strings.Join(diff, "\n"))
}

var (
	lineCommentRe = regexp.MustCompile(`(?m)--.*$`)
	alterTableRe  = regexp.MustCompile(`(?i)\bALTER\s+TABLE\b[^;]*`)
	doBlockRe     = regexp.MustCompile(`(?i)\bDO\s+\$\$`)
)

// initFileSurvivors are the only ALTER TABLE / DO blocks the init migration may contain, each
// with the reason it cannot be part of its CREATE TABLE (a NOT VALID foreign key would be one:
// CREATE TABLE accepts the keyword but always creates the constraint validated).
// A new entry needs a reason of that kind and a note in CONTRIBUTING.md.
var initFileSurvivors = []struct{ contains, reason string }{}

// TestInitMigration_NoAlterOrDo enforces the layout rule: the init migration is written only in
// its final form (CREATE TABLE with every column and constraint, then its indexes, then
// functions and triggers). An ALTER TABLE or DO block is allowed only for a listed survivor.
func TestInitMigration_NoAlterOrDo(t *testing.T) {
	t.Parallel()
	for _, f := range alterOrDoFindings(readMigration(t, initUpName(t))) {
		t.Errorf("an ALTER TABLE or DO block in the init migration is not an allowed survivor "+
			"(write the change into the final CREATE TABLE / index form instead): %s", f)
	}
}

// The check finds a planted ALTER TABLE and DO block, ignores both inside comments, and passes the
// final form.
func TestInitMigration_NoAlterOrDo_FindsPlanted(t *testing.T) {
	t.Parallel()
	planted := `CREATE TABLE IF NOT EXISTS a (id BIGINT PRIMARY KEY);
-- ALTER TABLE a ADD COLUMN commented INT;
ALTER TABLE a ADD COLUMN IF NOT EXISTS b INT;
DO $$ BEGIN PERFORM 1; END $$;
CREATE INDEX IF NOT EXISTS a_b_idx ON a (b);`
	got := alterOrDoFindings(planted)
	require.Len(t, got, 2, "%v", got)
	assert.Contains(t, got[0], "ALTER TABLE a ADD COLUMN IF NOT EXISTS b INT")
	assert.Contains(t, got[1], "DO $$")
	assert.Empty(t, alterOrDoFindings("CREATE TABLE IF NOT EXISTS a (id INT);"))
}

// alterOrDoFindings returns the ALTER TABLE statements and DO blocks of an init script that are no
// allowed survivor.
func alterOrDoFindings(script string) []string {
	sql := lineCommentRe.ReplaceAllString(script, "")
	var out []string

	allowed := func(stmt string) bool {
		for _, s := range initFileSurvivors {
			if strings.Contains(stmt, s.contains) {
				return true
			}
		}
		return false
	}
	for _, m := range alterTableRe.FindAllString(sql, -1) {
		if !allowed(m) {
			out = append(out, shorten(m))
		}
	}
	for _, loc := range doBlockRe.FindAllStringIndex(sql, -1) {
		end := strings.Index(sql[loc[1]:], "END $$")
		if end < 0 {
			out = append(out, "unterminated DO block: "+shorten(sql[loc[0]:]))
			continue
		}
		if block := sql[loc[0] : loc[1]+end]; !allowed(block) {
			out = append(out, shorten(block))
		}
	}
	return out
}
