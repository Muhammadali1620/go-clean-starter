package testutil

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestAssertTestDBName(t *testing.T) {
	const dev = "app_db"
	for _, tc := range []struct {
		name    string
		wantErr bool
	}{
		{"app_test_123_456_1", false},
		{"app_test_tpl_123_456", false},
		{dev, true},
		{"postgres", true},
		{"template1", true},
		{"app_test", true},
		{"app_test_", true},
		{"APP_TEST_1", true},
		{"app_test_1; DROP DATABASE x", true},
		{"xapp_test_1", true},
	} {
		err := assertTestDBName(tc.name, dev)
		assert.Equal(t, tc.wantErr, err != nil, "name %q: err=%v", tc.name, err)
	}

	assert.Error(t, assertTestDBName("app_test_dev", "app_test_dev"), "the application database must be refused even with the prefix")
}

func TestCheckLoopbackHost(t *testing.T) {
	for _, host := range []string{"localhost", "127.0.0.1", "127.0.0.2", "::1", "[::1]"} {
		assert.NoError(t, checkLoopbackHost(host, false), host)
	}
	for _, host := range []string{"db", "postgres-db", "10.0.0.5", "example.com", ""} {
		assert.Error(t, checkLoopbackHost(host, false), host)
		assert.NoError(t, checkLoopbackHost(host, true), "%s with remote allowed", host)
	}
}

func TestIsStaleTestDB(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	recent := now.Add(-time.Minute).Unix()
	old := now.Add(-staleAfter - time.Minute).Unix()

	alive := func(pid int) (bool, bool) { return pid == 100, true }
	unknown := func(int) (bool, bool) { return false, false }

	for _, tc := range []struct {
		desc  string
		name  string
		alive func(int) (bool, bool)
		want  bool
	}{
		{"own database", nameFor(7, recent, true), alive, false},
		{"live owner", nameFor(100, recent, true), alive, false},
		{"dead owner", nameFor(200, recent, true), alive, true},
		{"dead owner template", nameFor(200, recent, false), alive, true},
		{"live owner but too old", nameFor(100, old, true), alive, true},
		{"own but too old", nameFor(7, old, true), alive, true},
		{"unknown liveness, recent", nameFor(200, recent, true), unknown, false},
		{"unknown liveness, old", nameFor(200, old, true), unknown, true},
		{"unparseable", "app_test_manual", alive, false},
		{"foreign name", "app_db", alive, false},
	} {
		assert.Equal(t, tc.want, isStaleTestDB(tc.name, now, 7, tc.alive), tc.desc)
	}
}

func nameFor(pid int, started int64, clone bool) string {
	if clone {
		return fmt.Sprintf("%s%d_%d_1", testDBPrefix, pid, started)
	}
	return fmt.Sprintf("%stpl_%d_%d", testDBPrefix, pid, started)
}

func TestProcessAlive(t *testing.T) {
	if alive, known := processAlive(os.Getpid()); known {
		assert.True(t, alive, "the current process must be alive")
	}
	if alive, known := processAlive(1 << 30); known {
		assert.False(t, alive, "a pid this large cannot exist")
	}
}

func TestNormalizeQuery(t *testing.T) {
	assert.Equal(t,
		`SELECT "u"."id" FROM "users" AS "u" WHERE ("u"."id" = ?) AND (phone = ?)`,
		NormalizeQuery(`SELECT "u"."id" FROM "users" AS "u" WHERE ("u"."id" = 42) AND (phone = '901234567')`))
	assert.Equal(t,
		`SELECT * FROM "users" WHERE id IN (...)`,
		NormalizeQuery(`SELECT * FROM "users" WHERE id IN (1, 2, 3)`))
	assert.Equal(t,
		NormalizeQuery(`INSERT INTO "t" ("a", "b") VALUES (1, 'x')`),
		NormalizeQuery(`INSERT INTO "t" ("a", "b") VALUES (1, 'x'), (2, 'y'), (3, 'it''s')`))
}
