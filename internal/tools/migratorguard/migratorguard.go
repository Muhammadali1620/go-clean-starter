// Package migratorguard decides whether a cmd/migrator command may run. It is
// pure (no I/O) so every combination is unit-tested from tests/tools.
package migratorguard

import (
	"errors"
	"strings"

	"new_project/internal/core/config"
)

// Command is a cmd/migrator sub-command (os.Args[1]).
type Command string

const (
	CommandUp     Command = "up"
	CommandDown   Command = "down"
	CommandStatus Command = "status"
	CommandCreate Command = "create"
)

// IsSafe reports whether cmd never drops data. It is a fail-closed allowlist:
// only up, status and create are safe; down, unknown and empty commands are
// destructive and must pass the guard.
func IsSafe(cmd Command) bool {
	switch cmd {
	case CommandUp, CommandStatus, CommandCreate:
		return true
	}
	return false
}

// Check decides whether cmd may run. A safe command always runs without
// confirmation. A destructive command:
//   - in a production-like environment requires ALLOW_SCHEMA_DOWN=true;
//   - in EVERY environment requires stdin to be an interactive terminal, so a
//     script or agent without a TTY can never drop the schema, not even the dev
//     database;
//   - and then needs the operator to type the database name (needsConfirmation;
//     see ConfirmDatabaseName).
func Check(cmd Command, appEnv config.AppEnv, allowSchemaDown, stdinIsTerminal bool) (needsConfirmation bool, err error) {
	if IsSafe(cmd) {
		return false, nil
	}
	if config.IsProductionLike(appEnv) && !allowSchemaDown {
		return false, errors.New("refusing to run a destructive migrator command in a production-like environment: set ALLOW_SCHEMA_DOWN=true to allow it")
	}
	if !stdinIsTerminal {
		return false, errors.New("refusing to run a destructive migrator command: stdin is not an interactive terminal (the database name must be typed to confirm)")
	}
	return true, nil
}

// ConfirmDatabaseName accepts the operator's typed confirmation only when it
// equals dbName exactly (case-sensitive) after trimming surrounding whitespace.
func ConfirmDatabaseName(typed, dbName string) error {
	typed = strings.TrimSpace(typed)
	if typed == "" || dbName == "" || typed != dbName {
		return errors.New("confirmation failed: the typed name does not match the database name")
	}
	return nil
}
