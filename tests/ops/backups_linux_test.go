//go:build linux

package ops_test

// The ops side of the backups module (docs/server_deploy.md "Backups"): its commands, the lock that keeps schema
// changes and restores away from a running dump, and the restore's refusals. This file goes with the module
// (MODULARITY.md).

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testDump  = "db-20261214T230000Z.dump"
	mainCount = `PGUSER=$POSTGRES_USER PGDATABASE=$POSTGRES_DB psql -X -At -v ON_ERROR_STOP=1 -c "SELECT count(*) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p') AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%'"`
)

// localDump puts one dump name into the server folder's backup folder (the content does not matter: ops only
// lists).
func localDump(f *fixture) { touch(f, "docker/.volumes/backups/local/"+testDump) }

func init() {
	moduleServerParts = append(moduleServerParts, "backup", "backup-copy")
	moduleSafeCases = append(moduleSafeCases, func() []cmdCase {
		return []cmdCase{
			{name: "server-backups", folder: serverFolder, prepare: localDump, want: []string{dc("run", "--rm", "--no-deps", "-T", "backup-copy", "list")}}, // ls is the real one
			{name: "server-backups", folder: serverFolder, want: []string{dc("run", "--rm", "--no-deps", "-T", "backup-copy", "list")}},                     // no dump folder yet
			{name: "server-backup-remote-check", folder: serverFolder, want: []string{dc("run", "--rm", "--no-deps", "-T", "backup-copy", "check")}},
		}
	})
	moduleDangerCases = append(moduleDangerCases, func() []dangerCase {
		return []dangerCase{
			{cmdCase{name: "server-backup-now", folder: serverFolder, want: []string{
				dc("run", "--rm", "backup", "now"), dc("run", "--rm", "--no-deps", "backup-copy", "copy-now"),
			}}, false, "yes"},
			{cmdCase{name: "server-restore", args: []string{"local", testDump, "new"}, folder: serverFolder, prepare: localDump,
				want: []string{dc("run", "--rm", "-T", "backup", "restore", "local/"+testDump, "new")}}, true, "{DB}"},
			{cmdCase{name: "server-restore", args: []string{"local", testDump, "main"}, folder: serverFolder, prepare: localDump,
				env:  []string{"STUB_PRINT_MATCH=postgres-db", "STUB_PRINT=0"},
				pre:  []string{dc("exec", "-T", "postgres-db", "sh", "-c", mainCount)},
				want: []string{dc("exec", "-T", "postgres-db", "sh", "-c", mainCount), dc("run", "--rm", "-T", "backup", "restore", "local/"+testDump, "main")}}, true, "{DB}"},
			{cmdCase{name: "server-restore", args: []string{"remote", testDump, "new"}, folder: serverFolder,
				env: []string{"STUB_PRINT_MATCH=backup-copy names", "STUB_PRINT=" + testDump},
				pre: []string{dc("run", "--rm", "--no-deps", "-T", "backup-copy", "names")},
				want: []string{dc("run", "--rm", "--no-deps", "-T", "backup-copy", "names"), dc("run", "--rm", "--no-deps", "-T", "backup-copy", "fetch", testDump),
					dc("run", "--rm", "-T", "backup", "restore", "restore/"+testDump, "new")}}, true, "{DB}"},
		}
	})
}

// holdBackupLock takes the backup service's lock (a flock on docker/backup) the way the running backup does, and
// returns the release.
func holdBackupLock(t *testing.T, f *fixture) func() {
	t.Helper()
	d, err := os.Open(filepath.Join(f.dir, "docker", "backup"))
	require.NoError(t, err)
	require.NoError(t, syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	released := false
	release := func() {
		if !released {
			released = true
			require.NoError(t, d.Close()) // closing the only descriptor releases the flock
		}
	}
	t.Cleanup(release)
	return release
}

// TestOps_SchemaChangesWaitForTheBackup: while a backup holds the lock, server-update, server-migrate and
// server-migrate-down refuse with a plain message and call nothing; after it, they reach their confirmation again.
func TestOps_SchemaChangesWaitForTheBackup(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args []string
		env  []string
	}{
		{[]string{"server-update", "1.2.3"}, nil},
		{[]string{"server-migrate"}, nil},
		{[]string{"server-migrate-down"}, []string{"ALLOW_SCHEMA_DOWN=true"}},
	}
	for _, c := range cases {
		t.Run(c.args[0], func(t *testing.T) {
			t.Parallel()
			f := newServerFolder(t)
			release := holdBackupLock(t, f)
			r := f.run(c.env, "", c.args...)
			assert.Equal(t, 1, r.code, r.out)
			assert.Contains(t, r.out, "a database backup is running now. Database updates and restores wait for it")
			assert.NotContains(t, r.out, "DANGER", "refused before the box")
			assert.Empty(t, f.calls())
			release()
			r = f.run(c.env, "", c.args...)
			assert.Equal(t, 3, r.code, "after the backup it reaches the confirmation: %s", r.out)
			assert.Empty(t, f.calls())
		})
	}
}

// TestOps_BackupEnvFile: env/backup.env is required and read like env/.env (a $ outside single quotes is refused,
// named by variable, never by value); a backup variable exported in the shell is refused.
func TestOps_BackupEnvFile(t *testing.T) {
	t.Parallel()
	value := "opssecret-dollar-" + randomHex(t)
	f := newServerFolder(t)
	p := filepath.Join(f.dir, "env", "backup.env")
	b, err := os.ReadFile(p)
	require.NoError(t, err)
	writeFile(t, p, string(b)+"RCLONE_CONFIG_OFFSITE_PASSWORD2=a$b"+value+"\n", 0o600)
	r := f.run(nil, "", "server-status")
	assert.Equal(t, 1, r.code, r.out)
	assert.Contains(t, r.out, "RCLONE_CONFIG_OFFSITE_PASSWORD2 in env/backup.env")
	assert.NotContains(t, r.out, value)
	assert.Empty(t, f.calls())

	f = newServerFolder(t)
	require.NoError(t, os.Remove(filepath.Join(f.dir, "env", "backup.env")))
	r = f.run(nil, "", "server-status")
	assert.Equal(t, 1, r.code, r.out)
	assert.Contains(t, r.out, "env/backup.env is missing")
	assert.Empty(t, f.calls())

	f = newServerFolder(t)
	r = f.run([]string{"BACKUP_TZ=UTC"}, "", "server-status")
	assert.Equal(t, 1, r.code, r.out)
	assert.Contains(t, r.out, "BACKUP_TZ is set in this shell")
	assert.Empty(t, f.calls())
}

// TestOps_BackupValues: server-restore's values come from its lists; nothing runs on a wrong one.
func TestOps_BackupValues(t *testing.T) {
	t.Parallel()
	f := newServerFolder(t)
	r := f.run(nil, "", "server-restore")
	assert.Equal(t, 2, r.code, r.out)
	assert.Contains(t, r.out, "missing value: <from>")
	r = f.run(nil, "", "server-restore", "cloud")
	assert.Equal(t, 2, r.code, r.out)
	assert.Contains(t, r.out, "<from> must be one of: local remote")
	r = f.run(nil, "", "server-restore", "local", testDump, "new", "more")
	assert.Equal(t, 2, r.code, r.out)
	assert.Contains(t, r.out, "too many values")
	for _, c := range []string{"server-backups", "server-backup-now", "server-backup-remote-check"} {
		r = f.run(nil, "", c, "x")
		assert.Equal(t, 2, r.code, "%s: %s", c, r.out)
		assert.Contains(t, r.out, "this command takes no value")
	}
	assert.Empty(t, f.calls())
}

// TestOps_BackupsShowsTheLastRun: server-backups shows the local dumps and the last result of the dump and of the
// copy; a final failure says NO BACKUP TODAY / NO OFF-SERVER COPY TODAY, and an OK older than 26 hours is an alarm.
func TestOps_BackupsShowsTheLastRun(t *testing.T) {
	t.Parallel()
	f := newServerFolder(t)
	localDump(f)
	status := func(kind, line string) {
		writeFile(t, filepath.Join(f.dir, "docker", ".volumes", "backups", "status", kind), line+"\n", 0o644)
	}
	r := f.run(nil, "", "server-backups")
	require.Equal(t, 0, r.code, r.out)
	assert.Contains(t, r.out, testDump)
	assert.Contains(t, r.out, "Last dump: none yet.")
	status("dump", "2026-12-15T23:45:00Z dump FAILED step=check class=UNREADABLE try=4/4 file=-: NO BACKUP TODAY")
	status("copy", "2026-12-14T23:01:00Z copy OK step=check class=- try=1/4 file="+testDump)
	r = f.run(nil, "", "server-backups")
	require.Equal(t, 0, r.code, r.out)
	assert.Contains(t, r.out, "Last dump: 2026-12-15T23:45:00Z dump FAILED step=check class=UNREADABLE try=4/4 file=-: NO BACKUP TODAY")
	assert.Contains(t, r.out, "Last copy: 2026-12-14T23:01:00Z copy OK")
	assert.Contains(t, r.out, "That is older than 26 hours (or unreadable): the copy is not running.")
	fresh := time.Now().UTC().Add(-2 * time.Hour).Format("2006-01-02T15:04:05Z")
	status("copy", fresh+" copy OK step=check class=- try=1/4 file="+testDump)
	status("dump", fresh+" dump OK step=check class=- try=1/4 file="+testDump)
	r = f.run(nil, "", "server-backups")
	require.Equal(t, 0, r.code, r.out)
	assert.NotContains(t, r.out, "older than 26 hours", "a fresh OK is no alarm")
	// A failing remote list is said plainly; the local part was shown already.
	r = f.run([]string{"STUB_FAIL_MATCH=backup-copy list"}, "", "server-backups")
	assert.Equal(t, 0, r.code, r.out)
	assert.Contains(t, r.out, "The off-server list failed")
	f.calls()
}

// TestOpsPTY_RestoreRefusals: a restore into the main database is allowed only when it has no tables, and no
// restore runs during a backup: both refuse BEFORE the box, on a real terminal, and run no restore.
func TestOpsPTY_RestoreRefusals(t *testing.T) {
	t.Parallel()
	count := dc("exec", "-T", "postgres-db", "sh", "-c", mainCount)
	cases := []struct {
		name  string
		env   []string
		lock  bool
		msg   string
		calls []string
	}{
		{"the main database has tables", []string{"STUB_PRINT_MATCH=postgres-db", "STUB_PRINT=3"}, false,
			"has tables: a restore never overwrites live data", []string{count}},
		{"the check fails", []string{"STUB_FAIL_MATCH=postgres-db"}, false,
			"cannot tell whether the main database is empty: refused", []string{count}},
		{"the check answers nothing", nil, false, "has tables: a restore never overwrites live data", []string{count}},
		{"a backup runs", []string{"STUB_PRINT_MATCH=postgres-db", "STUB_PRINT=0"}, true,
			"a database backup is running now", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newServerFolder(t)
			localDump(f)
			if c.lock {
				holdBackupLock(t, f)
			}
			p := f.startPTY(t, c.env, "server-restore", "local", testDump, "main")
			require.Equal(t, 1, p.wait(), p.out.String())
			assert.Contains(t, p.out.String(), c.msg)
			assert.NotContains(t, p.out.String(), "DANGER", "refused before the box")
			assert.Equal(t, f.expand(c.calls), f.calls(), "no restore")
		})
	}
}

// TestOpsPTY_BackupsRed: on a terminal, the copy loop's own config failure (a missing or non-crypt remote) is red,
// and a fresh OK dump is not.
func TestOpsPTY_BackupsRed(t *testing.T) {
	t.Parallel()
	f := newServerFolder(t)
	fresh := time.Now().UTC().Add(-2 * time.Hour).Format("2006-01-02T15:04:05Z")
	writeFile(t, filepath.Join(f.dir, "docker", ".volumes", "backups", "status", "dump"),
		fresh+" dump OK step=check class=- try=1/4 file="+testDump+"\n", 0o644)
	writeFile(t, filepath.Join(f.dir, "docker", ".volumes", "backups", "status", "copy"),
		fresh+" copy FAILED step=config class=REMOTE_NOT_CRYPT try=-/- file=-: NO OFF-SERVER COPY TODAY (fix env, then recreate the service)\n", 0o644)
	p := f.startPTY(t, nil, "server-backups")
	require.Equal(t, 0, p.wait(), p.out.String())
	assert.Contains(t, p.out.String(), escRed+"Last copy: "+fresh+" copy FAILED step=config class=REMOTE_NOT_CRYPT", "red on a terminal")
	assert.NotContains(t, p.out.String(), escRed+"Last dump:")
}
