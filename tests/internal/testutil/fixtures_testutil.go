package testutil

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/uptrace/bun"

	"new_project/internal/core/utils"
)

// Fixtures are inserted directly through bun models (or SQL), never through production services,
// so they stay stable when service behaviour changes. Every value a test relies on is written
// explicitly.

var fixtureSeq atomic.Int64

// NextSeq returns a process-unique number for fixture values (names, emails, codes).
func NextSeq() int64 { return fixtureSeq.Add(1) }

// Insert writes model with one bun INSERT and fails the test on error.
func Insert(t testing.TB, db bun.IDB, model any) {
	t.Helper()
	if _, err := db.NewInsert().Model(model).Exec(context.Background()); err != nil {
		t.Fatalf("fixture insert %T failed: %v", model, err)
	}
}

var (
	passwordHashMu sync.Mutex
	passwordHashes = map[string]string{}
)

// PasswordHash returns a bcrypt hash of password at the harness's fast cost, cached per password.
func PasswordHash(t testing.TB, password string) string {
	t.Helper()
	passwordHashMu.Lock()
	defer passwordHashMu.Unlock()
	if hash, ok := passwordHashes[password]; ok {
		return hash
	}
	hash, err := utils.HashPassword(password)
	if err != nil {
		t.Fatalf("testutil: failed to hash a password: %v", err)
	}
	passwordHashes[password] = hash
	return hash
}
