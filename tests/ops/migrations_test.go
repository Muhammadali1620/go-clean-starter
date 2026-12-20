package ops_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// ops follows the migration phase. The phase is ONE committed file, migrations/migrations.sum; the server
// folder has no migrations/, so there ops asks the image.

// phaseMatch selects the image's phase read in STUB_PRINT_MATCH / STUB_FAIL_MATCH.
const phaseMatch = "migrations/migrations.sum"

// serverPhaseArgs is the docker compose call that reads the phase from the image.
var serverPhaseArgs = []string{"run", "--rm", "--no-deps", "-T", "--entrypoint", "sh", "migrator", "-c",
	"if [ -f migrations/migrations.sum ]; then echo frozen; else echo open; fi"}

// freeze puts the phase marker into a code folder (after the freeze).
func freeze(f *fixture) { touch(f, "migrations/migrations.sum") }

func TestOps_CreateMigration_RefusedBeforeFreeze(t *testing.T) {
	t.Parallel()
	f := newCodeFolder(t)
	r := f.run(nil, "", "create-migration", "add_notes")
	assert.Equal(t, 1, r.code, r.out)
	assert.Contains(t, r.out, "before the freeze (no migrations/migrations.sum) there are no new migration files: change the init migration")
	assert.Empty(t, f.calls(), "nothing is created")
}
