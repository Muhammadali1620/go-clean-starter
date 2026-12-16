package testutil

import (
	"context"
	"testing"
	"time"

	"github.com/uptrace/bun"
)

// WaitForLockWaiter waits until another session of db's database waits on a lock (pg_stat_activity), at most
// bound: the fact a "let it reach the lock" sleep only hoped for.
func WaitForLockWaiter(t testing.TB, db *bun.DB, bound time.Duration) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for {
		var waiting int
		if err := db.NewRaw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND pid <> pg_backend_pid()`).
			Scan(context.Background(), &waiting); err != nil {
			t.Fatalf("testutil: reading pg_stat_activity: %v", err)
		}
		if waiting > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("testutil: nothing waited on a lock within %s", bound)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
