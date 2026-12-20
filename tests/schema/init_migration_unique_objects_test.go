package schema_test

import (
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The init migration creates every named object once. Every statement is idempotent, so a
// duplicated block changes nothing on a database and no lifecycle test notices it; this guard does. Objects: tables, indexes, functions, triggers
// (keyed by their table: trigger names are per table), views, sequences, types, and every named
// constraint. CREATE OR REPLACE twice counts too.

var (
	// dollarBody is a dollar-quoted function body (the file uses $$ only), dropped before the scan:
	// a body may mention CREATE or CONSTRAINT in its text.
	dollarBody   = regexp.MustCompile(`(?s)\$\$.*?\$\$`)
	sqlComment   = regexp.MustCompile(`--[^\n]*`)
	createObject = regexp.MustCompile(`(?is)\bCREATE\s+(?:UNIQUE\s+)?(?:OR\s+REPLACE\s+)?` +
		`(TABLE|INDEX|FUNCTION|TRIGGER|MATERIALIZED\s+VIEW|VIEW|SEQUENCE|TYPE)\s+(?:IF\s+NOT\s+EXISTS\s+)?` +
		`([a-z0-9_."]+)(?:[^;]*?\bON\s+([a-z0-9_."]+))?`)
	namedConstraint = regexp.MustCompile(`(?i)\bCONSTRAINT\s+([a-z0-9_"]+)`)
)

// duplicateObjects returns every object key the script creates more than once ("kind name", a
// trigger "TRIGGER name ON table"), sorted, and the number of objects seen.
func duplicateObjects(sql string) ([]string, int) {
	sql = dollarBody.ReplaceAllString(sql, "$$$$")
	sql = sqlComment.ReplaceAllString(sql, "")
	seen := map[string]int{}
	for _, m := range createObject.FindAllStringSubmatch(sql, -1) {
		kind := strings.ToUpper(strings.Join(strings.Fields(m[1]), " "))
		key := kind + " " + strings.ToLower(m[2])
		if kind == "TRIGGER" {
			key += " ON " + strings.ToLower(m[3])
		}
		seen[key]++
	}
	for _, m := range namedConstraint.FindAllStringSubmatch(sql, -1) {
		seen["CONSTRAINT "+strings.ToLower(m[1])]++
	}
	var dups []string
	for k, n := range seen {
		if n > 1 {
			dups = append(dups, k)
		}
	}
	sort.Strings(dups)
	return dups, len(seen)
}

func initUpScript(t *testing.T) string {
	t.Helper()
	return readMigration(t, initUpName(t))
}

func TestInitMigration_EveryObjectCreatedOnce(t *testing.T) {
	t.Parallel()
	dups, n := duplicateObjects(initUpScript(t))
	assert.Empty(t, dups, "the init migration creates these objects more than once (write each once, in its final form)")
	// The floor follows the tree (a tree without the auth and access modules has an init file with no
	// object): at least one object per CREATE line, counted as plain text, independent of the scan.
	assert.GreaterOrEqual(t, n, createLines(initUpScript(t)), "the scan sees the file's objects (tables, indexes, functions, triggers, constraints)")
}

// createLines counts the lines that start with CREATE (comments aside), as plain text.
func createLines(sql string) int {
	n := 0
	for _, line := range strings.Split(sql, "\n") {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(line)), "CREATE ") {
			n++
		}
	}
	return n
}

// TestInitMigration_EveryObjectCreatedOnce_SelfTest: planted duplicates of every kind are found; a
// trigger name reused on another table, a function body mentioning CREATE / CONSTRAINT and a
// commented-out statement are not duplicates; the real file with its first module block duplicated
// is caught (every object of the block).
func TestInitMigration_EveryObjectCreatedOnce_SelfTest(t *testing.T) {
	t.Parallel()
	planted := `
CREATE TABLE IF NOT EXISTS a (id INT, CONSTRAINT a_pos CHECK (id > 0));
CREATE TABLE IF NOT EXISTS a (id INT);
CREATE UNIQUE INDEX IF NOT EXISTS idx_a ON a (id);
CREATE INDEX IF NOT EXISTS idx_a ON a (id);
CREATE OR REPLACE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  -- CREATE TABLE a (x INT) and CONSTRAINT a_pos in a body are text, not objects
  EXECUTE 'CREATE INDEX idx_a ON a (id)';
  RETURN NEW;
END $$;
CREATE OR REPLACE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER trg_t BEFORE INSERT ON a FOR EACH ROW EXECUTE FUNCTION f();
CREATE TRIGGER trg_t BEFORE INSERT ON a FOR EACH ROW EXECUTE FUNCTION f();
CREATE TRIGGER trg_same BEFORE INSERT ON a FOR EACH ROW EXECUTE FUNCTION f();
CREATE TRIGGER trg_same BEFORE INSERT ON b FOR EACH ROW EXECUTE FUNCTION f();
CREATE SEQUENCE IF NOT EXISTS s;
CREATE SEQUENCE IF NOT EXISTS s;
CREATE TABLE IF NOT EXISTS c (id INT, CONSTRAINT a_pos CHECK (id > 0));
-- CREATE TABLE IF NOT EXISTS c (id INT);
`
	dups, _ := duplicateObjects(planted)
	assert.Equal(t, []string{
		"CONSTRAINT a_pos",
		"FUNCTION f",
		"INDEX idx_a",
		"SEQUENCE s",
		"TABLE a",
		"TRIGGER trg_t ON a",
	}, dups)

	// A duplicated module block of the real file is caught: its first block, whatever the module (a tree
	// may have removed any of them). A file with no block left creates nothing to duplicate.
	sql := initUpScript(t)
	open := moduleMarker.FindStringSubmatchIndex(sql)
	if open == nil {
		_, n := duplicateObjects(sql)
		assert.Zero(t, n, "an init file without module blocks creates no object (only modules own objects)")
		return
	}
	name := sql[open[2]:open[3]]
	start := open[0]
	end := strings.Index(sql, "-- <<< module: "+name)
	require.Greater(t, end, start, "the %s block closes", name)
	_, inBlock := duplicateObjects(sql[start:end])
	require.Positive(t, inBlock, "the %s block creates objects", name)
	twice := sql[:end] + "\n\n" + sql[start:end] + sql[end:]
	dups, _ = duplicateObjects(twice)
	assert.Len(t, dups, inBlock, "every object of the duplicated %s block is caught: %v", name, dups)
}

// moduleMarker is the opening marker of a module block in an SQL file.
var moduleMarker = regexp.MustCompile(`(?m)^-- >>> module: (\S+)`)
