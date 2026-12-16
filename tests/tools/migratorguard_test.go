package tools_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/tools/migratorguard"
)

// TestMigratorGuard_Matrix runs every combination of command, environment,
// ALLOW_SCHEMA_DOWN and terminal through migratorguard.Check.
func TestMigratorGuard_Matrix(t *testing.T) {
	t.Parallel()
	commands := []migratorguard.Command{
		migratorguard.CommandUp, migratorguard.CommandStatus, migratorguard.CommandCreate,
		migratorguard.CommandDown, "bogus", "", "DOWN", " down",
	}
	envs := []config.AppEnv{config.EnvDevelopment, config.EnvTesting, config.EnvProduction, "", "staging"}
	bools := []bool{false, true}

	for _, cmd := range commands {
		for _, env := range envs {
			for _, allow := range bools {
				for _, tty := range bools {
					name := fmt.Sprintf("cmd=%q env=%q allow=%v tty=%v", cmd, env, allow, tty)
					needs, err := migratorguard.Check(cmd, env, allow, tty)

					safe := cmd == migratorguard.CommandUp || cmd == migratorguard.CommandStatus || cmd == migratorguard.CommandCreate
					prodLike := config.IsProductionLike(env)
					switch {
					case safe:
						assert.NoError(t, err, name)
						assert.False(t, needs, name)
					case prodLike && !allow:
						require.Error(t, err, name)
						assert.Contains(t, err.Error(), "ALLOW_SCHEMA_DOWN", name)
						assert.False(t, needs, name)
					case !tty:
						require.Error(t, err, name)
						assert.Contains(t, err.Error(), "interactive terminal", name)
						assert.False(t, needs, name)
					default:
						assert.NoError(t, err, name)
						assert.True(t, needs, "%s: a destructive command always needs the typed database name", name)
					}
				}
			}
		}
	}
}

// TestMigratorGuard_SafeAllowlist: only up, status and create are safe; anything
// else, including case variants and unknown commands, is destructive.
func TestMigratorGuard_SafeAllowlist(t *testing.T) {
	t.Parallel()
	for _, cmd := range []migratorguard.Command{migratorguard.CommandUp, migratorguard.CommandStatus, migratorguard.CommandCreate} {
		assert.True(t, migratorguard.IsSafe(cmd), "%q", cmd)
	}
	for _, cmd := range []migratorguard.Command{migratorguard.CommandDown, "", "bogus", "UP", "up ", "reset", "rollback", "drop"} {
		assert.False(t, migratorguard.IsSafe(cmd), "%q", cmd)
	}
}

// TestMigratorGuard_DevDownNeedsTerminal: an agent or script without a TTY can
// never run down against the dev database, even with ALLOW_SCHEMA_DOWN.
func TestMigratorGuard_DevDownNeedsTerminal(t *testing.T) {
	t.Parallel()
	for _, env := range []config.AppEnv{config.EnvDevelopment, config.EnvTesting} {
		for _, allow := range []bool{false, true} {
			needs, err := migratorguard.Check(migratorguard.CommandDown, env, allow, false)
			require.Error(t, err)
			assert.False(t, needs)
		}
	}
}

func TestMigratorGuard_ConfirmDatabaseName(t *testing.T) {
	t.Parallel()
	const db = "app_db"
	cases := []struct {
		typed string
		ok    bool
	}{
		{"app_db", true},
		{"app_db\n", true},
		{"  app_db \r\n", true},
		{"APP_DB", false},
		{"app", false},
		{"app_db2", false},
		{"", false},
		{"\n", false},
		{"yes", false},
	}
	for _, tc := range cases {
		err := migratorguard.ConfirmDatabaseName(tc.typed, db)
		if tc.ok {
			assert.NoError(t, err, "typed %q", tc.typed)
		} else {
			assert.Error(t, err, "typed %q", tc.typed)
		}
	}
	assert.Error(t, migratorguard.ConfirmDatabaseName("", ""), "an empty database name never confirms")
	assert.Error(t, migratorguard.ConfirmDatabaseName(" ", ""), "an empty database name never confirms")
	err := migratorguard.ConfirmDatabaseName("other", db)
	require.Error(t, err)
	assert.False(t, strings.Contains(err.Error(), "other"), "the message does not echo the input")
}
