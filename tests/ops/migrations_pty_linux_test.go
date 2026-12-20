//go:build linux

package ops_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOps_CreateMigration_AfterFreeze(t *testing.T) {
	t.Parallel()
	f := newCodeFolder(t)
	freeze(f)
	p := f.startPTY(t, nil, "create-migration", "add_notes")
	p.waitFor("Type yes to go on")
	out := p.out.String()
	assert.Contains(t, out, "This makes a new migration pair in migrations/ (add_notes).")
	assert.Contains(t, out, "When they are final, pin them: go run ./cmd/tools/migsum add")
	p.send("yes")
	require.Equal(t, 0, p.wait(), p.out.String())
	assert.Equal(t, []string{stub("go", "run", "./cmd/migrator", "create", "add_notes")}, f.calls(),
		"the migrator writes the pair; nothing connects to a database")
}

func TestOps_MigrateDown_PhaseText(t *testing.T) {
	t.Parallel()
	for _, frozen := range []bool{false, true} {
		f := newCodeFolder(t)
		if frozen {
			freeze(f)
		}
		p := f.startPTY(t, nil, "migrate-down")
		p.waitFor("Type " + f.dbName + " to go on")
		out := p.out.String()
		if frozen {
			assert.Contains(t, out, "undoes the last group of migrations of the dev database")
			assert.Contains(t, out, "(the files applied by the last up)")
			assert.NotContains(t, out, "DELETES ALL TABLES")
		} else {
			assert.Contains(t, out, "The last migration is the whole schema: this DELETES ALL TABLES")
			assert.NotContains(t, out, "last group")
		}
		p.send("no")
		require.Equal(t, 4, p.wait(), p.out.String())
		assert.Empty(t, f.calls())
	}
}

func TestOps_ServerMigrateDown_PhaseText(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		phase, want, never string
	}{
		{"frozen", "undoes the last group of migrations of the SERVER database", "DELETES ALL SERVER DATA"},
		{"open", "The last migration is the whole schema: this DELETES ALL SERVER DATA", "last group"},
	} {
		f := newServerFolder(t)
		env := []string{"ALLOW_SCHEMA_DOWN=true", "STUB_PRINT_MATCH=" + phaseMatch, "STUB_PRINT=" + c.phase}
		p := f.startPTY(t, env, "server-migrate-down")
		p.waitFor("Type " + f.dbName + " to go on")
		out := p.out.String()
		assert.Contains(t, out, c.want, c.phase)
		assert.NotContains(t, out, c.never, c.phase)
		p.send(f.dbName)
		require.Equal(t, 0, p.wait(), p.out.String())
		assert.Equal(t, []string{dc(serverPhaseArgs...), dc("run", "--rm", "-e", "ALLOW_SCHEMA_DOWN", "migrator", "down")}, f.calls(), c.phase)
	}

	// An answer that is neither phase, or a failed read: nothing is asked and nothing runs.
	for _, env := range [][]string{
		{"STUB_PRINT_MATCH=" + phaseMatch, "STUB_PRINT=maybe"},
		{"STUB_FAIL_MATCH=" + phaseMatch},
	} {
		f := newServerFolder(t)
		p := f.startPTY(t, append([]string{"ALLOW_SCHEMA_DOWN=true"}, env...), "server-migrate-down")
		require.Equal(t, 1, p.wait(), p.out.String())
		assert.Contains(t, p.out.String(), "Nothing was changed.")
		assert.NotContains(t, p.out.String(), "to go on")
		assert.Len(t, f.calls(), 1, "only the phase read")
	}
}
