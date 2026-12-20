package tools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/tools/migsum"
)

// The freeze tool. Freeze writes migrations.sum once; Add appends the files it does not list yet and never
// changes a line; Create writes a numbered pair after the freeze only.

const (
	migInitUp   = "20261216000000_init_schema.up.sql"
	migInitDown = "20261216000000_init_schema.down.sql"
	migNewUp    = "20270101000000_add_note.tx.up.sql"
	migNewDown  = "20270101000000_add_note.tx.down.sql"
	migNewUp2   = "20270201000000_add_more.tx.up.sql"
	migNewDown2 = "20270201000000_add_more.tx.down.sql"
	migBody     = "SET LOCAL lock_timeout = '5s';\nALTER TABLE users ADD COLUMN IF NOT EXISTS note text;\n"
)

// newMigDir is a migrations folder before the freeze: the init pair and the repeatable seed.
func newMigDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "migrations")
	writeMig(t, dir, migInitUp, "CREATE TABLE IF NOT EXISTS users (id int);\n")
	writeMig(t, dir, migInitDown, "DROP TABLE IF EXISTS users;\n")
	writeMig(t, dir, filepath.Join(migsum.RepeatableDir, migsum.SeedFile), "SELECT 1;\n")
	return dir
}

func writeMig(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func readSum(t *testing.T, dir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, migsum.SumFile))
	require.NoError(t, err)
	return string(raw)
}

func sumLine(t *testing.T, dir, name string) string {
	t.Helper()
	hash, err := migsum.HashFile(filepath.Join(dir, name))
	require.NoError(t, err)
	return hash + "  " + name + "\n"
}

func TestMigsum_Freeze_WritesSortedSum(t *testing.T) {
	t.Parallel()
	dir := newMigDir(t)
	files, err := migsum.Freeze(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{migInitDown, migInitUp}, files)
	assert.Equal(t, sumLine(t, dir, migInitDown)+sumLine(t, dir, migInitUp), readSum(t, dir),
		"sha256sum format, sorted by name, the repeatable seed never listed")
	frozen, err := migsum.IsFrozen(dir)
	require.NoError(t, err)
	assert.True(t, frozen)
	problems, err := migsum.Check(dir)
	require.NoError(t, err)
	assert.Empty(t, problems, "a fresh freeze is clean")
}

func TestMigsum_Freeze_RefusesSecondFreeze(t *testing.T) {
	t.Parallel()
	dir := newMigDir(t)
	_, err := migsum.Freeze(dir)
	require.NoError(t, err)
	before := readSum(t, dir)
	_, err = migsum.Freeze(dir)
	require.ErrorIs(t, err, migsum.ErrFrozen)
	assert.Equal(t, before, readSum(t, dir))
}

func TestMigsum_Freeze_RefusesExtraFiles(t *testing.T) {
	t.Parallel()
	dir := newMigDir(t)
	writeMig(t, dir, migNewUp, migBody)
	_, err := migsum.Freeze(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), migNewUp)
	_, statErr := os.Stat(filepath.Join(dir, migsum.SumFile))
	assert.True(t, os.IsNotExist(statErr), "no sum is written")
}

// frozenDir is newMigDir after the freeze.
func frozenDir(t *testing.T) string {
	t.Helper()
	dir := newMigDir(t)
	_, err := migsum.Freeze(dir)
	require.NoError(t, err)
	return dir
}

func TestMigsum_Add_AppendsOnlyNewFiles(t *testing.T) {
	t.Parallel()
	dir := frozenDir(t)
	frozen := readSum(t, dir)
	writeMig(t, dir, migNewUp, migBody)
	writeMig(t, dir, migNewDown, "SET LOCAL lock_timeout = '5s';\nALTER TABLE users DROP COLUMN IF EXISTS note;\n")

	added, err := migsum.Add(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{migNewDown, migNewUp}, added)
	assert.Equal(t, frozen+sumLine(t, dir, migNewDown)+sumLine(t, dir, migNewUp), readSum(t, dir),
		"the frozen lines stay as they were; the new ones are appended, sorted")

	writeMig(t, dir, migNewUp2, migBody)
	writeMig(t, dir, migNewDown2, migBody)
	added, err = migsum.Add(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{migNewDown2, migNewUp2}, added)
	assert.True(t, strings.HasPrefix(readSum(t, dir), frozen+sumLine(t, dir, migNewDown)+sumLine(t, dir, migNewUp)))
}

func TestMigsum_Add_RefusesChangedListedFile(t *testing.T) {
	t.Parallel()
	dir := frozenDir(t)
	writeMig(t, dir, migNewUp, migBody)
	writeMig(t, dir, migNewDown, migBody)
	_, err := migsum.Add(dir)
	require.NoError(t, err)
	pinned := readSum(t, dir)

	writeMig(t, dir, migNewUp, migBody+"-- a fix in place\n")
	writeMig(t, dir, migNewUp2, migBody)
	writeMig(t, dir, migNewDown2, migBody)
	_, err = migsum.Add(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), migNewUp+": "+migsum.EditedMessage)
	assert.Equal(t, pinned, readSum(t, dir), "the sum is unchanged: no line rewritten, nothing appended")
}

func TestMigsum_Add_RefusesMissingListedFile(t *testing.T) {
	t.Parallel()
	dir := frozenDir(t)
	before := readSum(t, dir)
	require.NoError(t, os.Remove(filepath.Join(dir, migInitDown)))
	_, err := migsum.Add(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), migInitDown+": "+migsum.MissingMessage)
	assert.Equal(t, before, readSum(t, dir))
}

func TestMigsum_Add_RefusesOlderNamedFile(t *testing.T) {
	t.Parallel()
	dir := frozenDir(t)
	writeMig(t, dir, migNewUp2, migBody)
	writeMig(t, dir, migNewDown2, migBody)
	_, err := migsum.Add(dir)
	require.NoError(t, err)
	before := readSum(t, dir)

	// Another lane's file landed first with a newer timestamp: this one must be renamed.
	writeMig(t, dir, migNewUp, migBody)
	writeMig(t, dir, migNewDown, migBody)
	_, err = migsum.Add(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), migNewUp+": sorts before "+migNewUp2+": "+migsum.OrderMessage)
	assert.Equal(t, before, readSum(t, dir))
}

func TestMigsum_Add_RefusesWithoutSum(t *testing.T) {
	t.Parallel()
	dir := newMigDir(t)
	_, err := migsum.Add(dir)
	require.ErrorIs(t, err, migsum.ErrNotFrozen)
	_, statErr := os.Stat(filepath.Join(dir, migsum.SumFile))
	assert.True(t, os.IsNotExist(statErr))
}

func TestMigsum_Add_SecondRunNoDiff(t *testing.T) {
	t.Parallel()
	dir := frozenDir(t)
	writeMig(t, dir, migNewUp, migBody)
	writeMig(t, dir, migNewDown, migBody)
	_, err := migsum.Add(dir)
	require.NoError(t, err)
	first := readSum(t, dir)
	added, err := migsum.Add(dir)
	require.NoError(t, err)
	assert.Empty(t, added)
	assert.Equal(t, first, readSum(t, dir))
}

func TestMigsum_Create_RefusedBeforeFreeze(t *testing.T) {
	t.Parallel()
	dir := newMigDir(t)
	_, err := migsum.Create(dir, "add_note", time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	require.ErrorIs(t, err, migsum.ErrNotFrozen)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 3, "no file was written")
}

func TestMigsum_Create_WritesPairThatPassesTheRules(t *testing.T) {
	t.Parallel()
	dir := frozenDir(t)
	files, err := migsum.Create(dir, "add_note", time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	assert.Equal(t, []string{migNewUp, migNewDown}, files)
	raw, err := os.ReadFile(filepath.Join(dir, migNewUp))
	require.NoError(t, err)
	assert.Contains(t, string(raw), "SET LOCAL lock_timeout = '5s';")
	assert.Contains(t, string(raw), "go run ./cmd/tools/migsum add")

	r, err := migsum.CheckAfterFreeze(dir, true)
	require.NoError(t, err)
	assert.Empty(t, r.Problems, "the template passes every numbered-file rule")
	assert.Equal(t, []string{migNewDown, migNewUp}, r.Unpinned, "created, not pinned")

	_, err = migsum.Create(dir, "add_note", time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	require.Error(t, err, "an existing file is never overwritten")
	_, err = migsum.Create(dir, "Bad-Name", time.Now())
	require.Error(t, err)
}

// A tree without the access module has no permissions seed: it is clean before and after the freeze, and
// repeatable/ still admits nothing else.
func TestMigsum_NoSeedIsClean(t *testing.T) {
	t.Parallel()
	dir := newMigDir(t)
	require.NoError(t, os.Remove(filepath.Join(dir, migsum.RepeatableDir, migsum.SeedFile)))
	problems, err := migsum.Check(dir)
	require.NoError(t, err)
	assert.Empty(t, problems, "before the freeze")
	_, err = migsum.Freeze(dir)
	require.NoError(t, err)
	problems, err = migsum.Check(dir)
	require.NoError(t, err)
	assert.Empty(t, problems, "after the freeze")

	writeMig(t, dir, filepath.Join(migsum.RepeatableDir, "other.sql"), "SELECT 1;\n")
	problems, err = migsum.Check(dir)
	require.NoError(t, err)
	require.Len(t, problems, 1)
	assert.Contains(t, problems[0], "repeatable/other.sql: only "+migsum.SeedFile)
}
