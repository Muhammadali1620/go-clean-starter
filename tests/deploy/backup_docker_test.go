//go:build dockerimage && linux

package deploy_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/database"
	"new_project/internal/modules/auth"
	"new_project/internal/modules/backups"
	"new_project/tests/internal/testutil"
)

// The backups module: docker/backup/backup.sh in the REAL images of docker/docker-compose.yml (the backup service's
// PostgreSQL image, the pinned rclone), against a throwaway PostgreSQL on its own network. Every container, network
// and folder has a random new_project_dt_bk_* name and is removed at the end; nothing touches the dev or test server
// except the harness's own temporary databases. Each test has its own copy of the script folder, so the locks never
// collide. (The restore drill on the app's own schema, which needs the app image, is TestDockerImage/BackupRestoreDrill.)
// This file goes with the module (MODULARITY.md).

type bkEnv struct {
	t        *testing.T
	id       string
	net, pg  string
	password string // the database password (a secret: never in any output)
	dir      string // host folder: backup/ (the script, the lock), backups/, remoteA/, remoteB/, stubs/
	pass1    string // crypt passwords (obscured)
	pass2    string
	secrets  []string
	// remoteReadOnly mounts the local target read-only: rclone reaches it, lists it, and cannot write (a failing
	// copy against a remote that WOULD allow deletes).
	remoteReadOnly bool
}

func newBackupEnv(t *testing.T) *bkEnv {
	t.Helper()
	e := &bkEnv{t: t, id: hexID(t), dir: t.TempDir()}
	e.net, e.pg = dtPrefix+"bk_net_"+e.id, dtPrefix+"bk_pg_"+e.id
	e.password = `pw "q' $x ` + hexID(t)
	e.secrets = append(e.secrets, e.password)
	for _, d := range []string{"backup", "backups", "remoteA", "remoteB", "stubs"} {
		require.NoError(t, os.MkdirAll(filepath.Join(e.dir, d), 0o755))
	}
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "docker", "backup", "backup.sh"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(e.dir, "backup", "backup.sh"), b, 0o755))
	// Files made by the containers belong to root: removed through docker, before TempDir's cleanup.
	t.Cleanup(func() {
		_, _ = docker(t, nil, "run", "--rm", "-v", e.dir+":/d", "alpine:3", "sh", "-c", "rm -rf /d/backups /d/remoteA /d/remoteB") // test cleanup
	})
	mustDocker(t, nil, "network", "create", e.net)
	t.Cleanup(func() { _, _ = docker(t, nil, "network", "rm", e.net) }) // test cleanup
	mustDocker(t, []string{"POSTGRES_PASSWORD=" + e.password}, "run", "-d", "--name", e.pg, "--network", e.net,
		"-e", "POSTGRES_USER=appu", "-e", "POSTGRES_PASSWORD", "-e", "POSTGRES_DB=appdb", serverCompose(t).Services["postgres-db"].Image)
	t.Cleanup(func() { _, _ = docker(t, nil, "rm", "-f", "-v", e.pg) }) // test cleanup
	deadline := time.Now().Add(dockerWait)
	for {
		if _, err := docker(t, nil, "exec", e.pg, "pg_isready", "-h", "127.0.0.1", "-U", "appu", "-d", "appdb"); err == nil {
			break
		}
		require.True(t, time.Now().Before(deadline), "PostgreSQL did not start")
		time.Sleep(200 * time.Millisecond) // polling a container's readiness
	}
	e.sql("appdb", "CREATE TABLE t (id serial PRIMARY KEY, v text NOT NULL); INSERT INTO t (v) SELECT md5(g::text) FROM generate_series(1, 2000) g;")
	r := serverCompose(t).Services["backup-copy"].Image
	e.pass1 = strings.TrimSpace(mustDockerIn(t, "crypt one "+hexID(t)+"\n", "run", "--rm", "-i", "--entrypoint", "rclone", r, "obscure", "-"))
	e.pass2 = strings.TrimSpace(mustDockerIn(t, "crypt two "+hexID(t)+"\n", "run", "--rm", "-i", "--entrypoint", "rclone", r, "obscure", "-"))
	e.secrets = append(e.secrets, e.pass1, e.pass2)
	return e
}

func mustDockerIn(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("docker", args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	require.NoError(t, err, "docker %v", args)
	return string(out)
}

func (e *bkEnv) sql(db, q string) string {
	e.t.Helper()
	return strings.TrimSpace(mustDocker(e.t, nil, "exec", e.pg, "psql", "-X", "-q", "-At", "-v", "ON_ERROR_STOP=1", "-U", "appu", "-d", db, "-c", q))
}

// dumpEnv is the backup service's environment (as docker/docker-compose.yml gives it), over plain TCP here.
func (e *bkEnv) dumpEnv(extra map[string]string) map[string]string {
	m := map[string]string{"PGHOST": e.pg, "PGPORT": "5432", "PGSSLMODE": "disable", "PGUSER": "appu", "PGDATABASE": "appdb",
		"PGPASSWORD": e.password, "BACKUP_TZ": "Asia/Tashkent", "BACKUP_RETRY_MINUTES": "0"}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// copyEnv is env/backup.env: the crypt remote offsite over a local folder, set ONLY by variables.
func (e *bkEnv) copyEnv(target string, extra map[string]string) map[string]string {
	m := map[string]string{"RCLONE_CONFIG_OFFSITE_TYPE": "crypt", "RCLONE_CONFIG_OFFSITE_REMOTE": target,
		"RCLONE_CONFIG_OFFSITE_PASSWORD": e.pass1, "RCLONE_CONFIG_OFFSITE_PASSWORD2": e.pass2,
		"RCLONE_CONFIG_LOCALT_TYPE": "local", "BACKUP_RETRY_MINUTES": "0"}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// args builds "docker run" for one service with the compose file's image and entrypoint; values go in as
// -e NAME (never on the command line).
func (e *bkEnv) args(service string, vars map[string]string, detached bool, name string, mode ...string) ([]string, []string) {
	s := serverCompose(e.t).Services[service]
	a := []string{"run"}
	if detached {
		a = append(a, "-d")
	} else {
		a = append(a, "--rm")
	}
	if name != "" {
		a = append(a, "--name", name)
	}
	// The service's own volumes from docker-compose.yml (./backup and ./.volumes/backups... mapped into e.dir), then
	// the test's targets.
	for _, v := range s.Volumes {
		host, rest, ok := strings.Cut(v, ":")
		require.True(e.t, ok, v)
		switch {
		case host == "./backup":
			host = filepath.Join(e.dir, "backup")
		case strings.HasPrefix(host, "./.volumes/backups"):
			host = filepath.Join(e.dir, "backups") + strings.TrimPrefix(host, "./.volumes/backups")
			require.NoError(e.t, os.MkdirAll(host, 0o755))
		default:
			e.t.Fatalf("a volume the test does not map: %s", v)
		}
		a = append(a, "-v", host+":"+rest)
	}
	remoteA := filepath.Join(e.dir, "remoteA") + ":/remoteA"
	if e.remoteReadOnly {
		remoteA += ":ro"
	}
	a = append(a, "-v", remoteA, "-v", filepath.Join(e.dir, "remoteB")+":/remoteB", "-v", filepath.Join(e.dir, "stubs")+":/stubs:ro")
	if service == "backup" {
		a = append(a, "--network", e.net)
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var env []string
	for _, k := range keys {
		a = append(a, "-e", k)
		env = append(env, k+"="+vars[k])
	}
	a = append(a, "--entrypoint", s.Entrypoint[0], s.Image)
	a = append(a, s.Entrypoint[1:]...)
	return append(a, mode...), env
}

// run runs one mode to its end and returns the output and the exit code.
func (e *bkEnv) run(service string, vars map[string]string, mode ...string) (string, int) {
	e.t.Helper()
	a, env := e.args(service, vars, false, "", mode...)
	out, err := docker(e.t, env, a...)
	code := 0
	if err != nil {
		var ee *exec.ExitError
		require.ErrorAs(e.t, err, &ee, "%s", out)
		code = ee.ExitCode()
	}
	for _, s := range e.secrets {
		assert.NotContains(e.t, out, s, "a secret in the output of %v", mode)
	}
	return out, code
}

// start runs a mode in the background (a named container, removed at the end).
func (e *bkEnv) start(service string, vars map[string]string, mode ...string) string {
	e.t.Helper()
	name := dtPrefix + "bk_" + service + "_" + hexID(e.t)
	a, env := e.args(service, vars, true, name, mode...)
	mustDocker(e.t, env, a...)
	e.t.Cleanup(func() { _, _ = docker(e.t, nil, "rm", "-f", name) }) // test cleanup
	return name
}

// ls lists a folder under e.dir as root sees it (the files are root's, mode 600).
func (e *bkEnv) ls(rel string) []string {
	e.t.Helper()
	out := mustDocker(e.t, nil, "run", "--rm", "-v", e.dir+":/d:ro", "alpine:3", "sh", "-c", "ls -1A /d/"+rel+" 2>/dev/null || true")
	return lines(out)
}

func (e *bkEnv) read(rel string) string {
	e.t.Helper()
	out, _ := docker(e.t, nil, "run", "--rm", "-v", e.dir+":/d:ro", "alpine:3", "cat", "/d/"+rel)
	return out
}

// rootSh runs a shell line as root on e.dir (mounted at /d): the containers' files are root's.
func (e *bkEnv) rootSh(line string) {
	e.t.Helper()
	mustDocker(e.t, nil, "run", "--rm", "-v", e.dir+":/d", "alpine:3", "sh", "-c", line)
}

func (e *bkEnv) eventually(what string, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(dockerWait)
	for !cond() {
		require.True(e.t, time.Now().Before(deadline), "waiting for %s", what)
		time.Sleep(250 * time.Millisecond) // polling a container's files
	}
}

func dumps(names []string) []string {
	var out []string
	for _, n := range names {
		if strings.HasPrefix(n, "db-") && strings.HasSuffix(n, "Z.dump") {
			out = append(out, n)
		}
	}
	return out
}

// TestDockerImageBackup: the backup script in the real images (./ops test-image runs ^TestDockerImage).
func TestDockerImageBackup(t *testing.T) {
	t.Run("DumpCheckRestoreAndRule5", testBackupDumpRestore)
	t.Run("CryptAndSwap", testBackupCryptAndSwap)
	t.Run("Retention", testBackupRetention)
	t.Run("FailureAndRetries", testBackupFailures)
	t.Run("SecretsAndExclusion", testBackupSecretsAndExclusion)
	t.Run("LoopDueOncePerDay", testBackupLoopDue)
	t.Run("TimeZone", testBackupTimeZone)
	t.Run("HistoryWriters", testBackupHistoryWriters)
	t.Run("HistoryLockBound", testBackupHistoryLockBound)
}

// testBackupDumpRestore: one dump by the service's own command, checked; a restore into a NEW database has the same
// rows and a working sequence; the main database with tables is refused.
func testBackupDumpRestore(t *testing.T) {
	e := newBackupEnv(t)
	out, code := e.run("backup", e.dumpEnv(nil), "now")
	require.Equal(t, 0, code, out)
	local := dumps(e.ls("backups/local"))
	require.Len(t, local, 1)
	assert.Contains(t, e.read("backups/status/dump"), "dump OK step=check class=- try=1/1 file="+local[0])
	perm := mustDocker(t, nil, "run", "--rm", "-v", e.dir+":/d:ro", "alpine:3", "stat", "-c", "%a %U", "/d/backups/local/"+local[0])
	assert.Equal(t, "600 root", strings.TrimSpace(perm), "a dump holds secrets: only its owner reads it")

	out, code = e.run("backup", e.dumpEnv(nil), "restore", "local/"+local[0], "new")
	require.Equal(t, 0, code, out)
	assert.Contains(t, out, "Restored into database appdb_restore_")
	restored := e.sql("postgres", "SELECT datname FROM pg_database WHERE datname LIKE 'appdb\\_restore\\_%'")
	require.NotEmpty(t, restored)
	q := "SELECT count(*) || ':' || md5(string_agg(v, ',' ORDER BY id)) FROM t"
	assert.Equal(t, e.sql("appdb", q), e.sql(restored, q))
	assert.Equal(t, "2001", e.sql(restored, "INSERT INTO t (v) VALUES ('new') RETURNING id"), "the sequence was restored")

	// A dump cut short after its table of contents (it passes pg_restore --list): the restore fails, keeps NOTHING
	// (one transaction) and says so; the new database stays empty.
	cut := "db-29991231T000000Z.dump"
	e.rootSh("s=$(stat -c %s /d/backups/local/" + local[0] + "); head -c $((s * 2 / 3)) /d/backups/local/" + local[0] + " > /d/backups/local/" + cut +
		"; chmod 600 /d/backups/local/" + cut)
	pgImage := serverCompose(t).Services["backup"].Image
	o, err := docker(t, nil, "run", "--rm", "-v", e.dir+":/d:ro", pgImage, "pg_restore", "--list", "/d/backups/local/"+cut)
	require.NoError(t, err, "the cut file still has a readable table of contents: %s", o)
	// The new database's name has the UTC second: wait for the next one (a fact, not a fixed sleep).
	firstSecond := time.Now().Unix()
	e.eventually("the next second", func() bool { return time.Now().Unix() > firstSecond })
	out, code = e.run("backup", e.dumpEnv(nil), "restore", "local/"+cut, "new")
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "the restore FAILED; nothing was committed")
	assert.NotContains(t, out, "Restored into database")
	for _, d := range lines(e.sql("postgres", "SELECT datname FROM pg_database WHERE datname LIKE 'appdb\\_restore\\_%' AND datname <> '"+restored+"'")) {
		assert.Equal(t, "0", e.sql(d, "SELECT count(*) FROM pg_tables WHERE schemaname = 'public'"), "%s keeps nothing", d)
	}

	before := e.sql("appdb", q)
	out, code = e.run("backup", e.dumpEnv(nil), "restore", "local/"+local[0], "main")
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "the main database has tables: refused")
	assert.Equal(t, before, e.sql("appdb", q), "the live database is untouched")
}

// testBackupCryptAndSwap: the copy is encrypted (no dump header, no readable name, pg_restore
// cannot read it) and restores with the passwords; then another target is set by environment variables only, with
// no change to the script or the compose file.
func testBackupCryptAndSwap(t *testing.T) {
	e := newBackupEnv(t)
	hashes := func() string {
		h := sha256.New()
		for _, f := range []string{filepath.Join(e.dir, "backup", "backup.sh"), filepath.Join(repoRoot(t), "docker", "docker-compose.yml")} {
			b, err := os.ReadFile(f)
			require.NoError(t, err)
			h.Write(b)
		}
		return hex.EncodeToString(h.Sum(nil))
	}
	start := hashes()
	_, code := e.run("backup", e.dumpEnv(nil), "now")
	require.Equal(t, 0, code)
	name := dumps(e.ls("backups/local"))[0]
	out, code := e.run("backup-copy", e.copyEnv("localt:/remoteA", nil), "copy-now")
	require.Equal(t, 0, code, out)
	assert.Contains(t, e.read("backups/status/copy"), "copy OK step=check class=- try=1/1 file="+name)

	onDisk := e.ls("remoteA")
	require.Len(t, onDisk, 1)
	assert.NotContains(t, onDisk[0], "db-", "the file name is encrypted too")
	head := e.read("remoteA/" + onDisk[0])
	assert.True(t, strings.HasPrefix(head, "RCLONE\x00\x00"), "rclone crypt format")
	assert.NotContains(t, head, "PGDMP", "not a readable dump")
	pgImage := serverCompose(t).Services["backup"].Image
	o, err := docker(t, nil, "run", "--rm", "-v", e.dir+":/d:ro", pgImage, "pg_restore", "--list", "/d/remoteA/"+onDisk[0])
	require.Error(t, err, "pg_restore must not read the encrypted copy: %s", o)
	// The remote lists the real name; wrong passwords cannot read it.
	out, code = e.run("backup-copy", e.copyEnv("localt:/remoteA", nil), "names")
	require.Equal(t, 0, code, out)
	assert.Equal(t, []string{name}, lines(out))
	wrong := e.copyEnv("localt:/remoteA", map[string]string{"RCLONE_CONFIG_OFFSITE_PASSWORD": e.pass2, "RCLONE_CONFIG_OFFSITE_PASSWORD2": e.pass1})
	out, _ = e.run("backup-copy", wrong, "names")
	assert.NotContains(t, out, name, "wrong passwords: no name")
	// With the passwords: fetch, then restore into a new database.
	out, code = e.run("backup-copy", e.copyEnv("localt:/remoteA", nil), "fetch", name)
	require.Equal(t, 0, code, out)
	out, code = e.run("backup", e.dumpEnv(nil), "restore", "restore/"+name, "new")
	require.Equal(t, 0, code, out)
	assert.Empty(t, e.ls("backups/restore"), "the fetched copy is removed after the restore")

	// The swap: another target by environment variables only.
	_, code = e.run("backup", e.dumpEnv(nil), "now")
	require.Equal(t, 0, code)
	other := e.copyEnv("othert:/remoteB", map[string]string{"RCLONE_CONFIG_OTHERT_TYPE": "local"})
	out, code = e.run("backup-copy", other, "copy-now")
	require.Equal(t, 0, code, out)
	assert.Len(t, e.ls("remoteB"), 1)
	assert.Len(t, e.ls("remoteA"), 1, "the old target is not touched")
	assert.Equal(t, start, hashes(), "no code or file change")

	// A target that is not crypt is refused, and so is no target at all.
	out, code = e.run("backup-copy", map[string]string{"RCLONE_CONFIG_OFFSITE_TYPE": "local"}, "copy-now")
	assert.Equal(t, 1, code, out)
	assert.Contains(t, e.read("backups/status/copy"), "class=REMOTE_NOT_CRYPT")
	out, code = e.run("backup-copy", map[string]string{}, "copy-now")
	assert.Equal(t, 1, code, out)
	assert.Contains(t, e.read("backups/status/copy"), "class=NO_REMOTE")
	assert.Len(t, e.ls("remoteB"), 1)
}

// seedLocal writes dump names of earlier days into backups/local (content does not matter to retention).
func seedLocal(t *testing.T, e *bkEnv, days int) []string {
	t.Helper()
	var names []string
	for i := 0; i < days; i++ {
		n := dumpName(time.Date(2026, 1, 1+i, 23, 0, 0, 0, time.UTC))
		require.NoError(t, os.MkdirAll(filepath.Join(e.dir, "backups", "local"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(e.dir, "backups", "local", n), []byte("old"), 0o600))
		names = append(names, n)
	}
	require.NoError(t, os.WriteFile(filepath.Join(e.dir, "backups", "local", "notes.txt"), []byte("mine"), 0o644))
	return names
}

// testBackupRetention: by count, only after a new good dump / copy.
func testBackupRetention(t *testing.T) {
	e := newBackupEnv(t)
	old := seedLocal(t, e, 7)
	out, code := e.run("backup", e.dumpEnv(nil), "now")
	require.Equal(t, 0, code, out)
	local := dumps(e.ls("backups/local"))
	require.Len(t, local, 7)
	assert.NotContains(t, local, old[0], "the 8th oldest goes")
	assert.Equal(t, old[1:], local[:6], "the newest 7 stay")
	assert.Contains(t, e.ls("backups/local"), "notes.txt", "never a file that is not a dump")

	// The remote: 450 days of copies up to yesterday, put there through the crypt remote.
	seed := filepath.Join(e.dir, "seed")
	require.NoError(t, os.MkdirAll(seed, 0o755))
	today := time.Now().UTC()
	all := []string{local[6]} // the new dump, made just now
	for i := 1; i <= 450; i++ {
		n := dumpName(time.Date(today.Year(), today.Month(), today.Day(), 0, 30, 0, 0, time.UTC).AddDate(0, 0, -i))
		require.NoError(t, os.WriteFile(filepath.Join(seed, n), []byte("x"), 0o644))
		all = append(all, n)
	}
	a, env := e.args("backup-copy", e.copyEnv("localt:/remoteA", nil), false, "")
	// Same image and env, rclone itself as the entrypoint, the seed folder mounted.
	for i := range a {
		if a[i] == "--entrypoint" {
			a[i+1] = "rclone"
		}
	}
	a = a[:len(a)-1] // drop /backup/backup.sh
	a = append(a[:1], append([]string{"-v", seed + ":/seed:ro"}, a[1:]...)...)
	mustDocker(t, env, append(a, "copy", "/seed", "offsite:")...)
	require.Len(t, e.ls("remoteA"), 450)

	// A failed copy removes nothing: the target is reachable and listable, but read-only (a full disk, no rights).
	e.remoteReadOnly = true
	out, code = e.run("backup-copy", e.copyEnv("localt:/remoteA", map[string]string{"BACKUP_RETRIES": "0"}), "copy-now")
	e.remoteReadOnly = false
	assert.Equal(t, 1, code, out)
	assert.Contains(t, e.read("backups/status/copy"), "class=COPY_FAILED")
	assert.Len(t, e.ls("remoteA"), 450)
	// A good copy: the newest 30 + the first dump of each of the newest 12 months stay (computed here on its own).
	out, code = e.run("backup-copy", e.copyEnv("localt:/remoteA", nil), "copy-now")
	require.Equal(t, 0, code, out)
	out, code = e.run("backup-copy", e.copyEnv("localt:/remoteA", nil), "names")
	require.Equal(t, 0, code, out)
	kept := lines(out)
	sort.Sort(sort.Reverse(sort.StringSlice(all)))
	want := map[string]bool{}
	for _, n := range all[:30] {
		want[n] = true
	}
	firstOf := map[string]string{}
	var months []string
	for i := len(all) - 1; i >= 0; i-- { // oldest first
		m := all[i][3:9]
		if _, ok := firstOf[m]; !ok {
			firstOf[m] = all[i]
			months = append(months, m)
		}
	}
	for _, m := range months[len(months)-12:] {
		want[firstOf[m]] = true
	}
	var wantList []string
	for n := range want {
		wantList = append(wantList, n)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(wantList)))
	assert.Equal(t, wantList, kept)
	assert.Equal(t, local[6], kept[0], "the new copy is the newest")
	assert.GreaterOrEqual(t, len(kept), 30+10, "30 daily + the older month starts")
}

// testBackupFailures: a failed dump, check or copy is tried 1 + BACKUP_RETRIES times; the bad file is
// deleted at once, never counted or copied; the older dumps stay; the status says NO BACKUP TODAY / NO OFF-SERVER
// COPY TODAY after the last try.
func testBackupFailures(t *testing.T) {
	e := newBackupEnv(t)
	old := seedLocal(t, e, 7)
	// A pg_dump that writes garbage (through PATH; the script has no test switch).
	stub := "#!/bin/sh\nwhile [ $# -gt 0 ]; do [ \"$1\" = -f ] && out=$2; shift; done\nprintf 'not a dump' >\"$out\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(e.dir, "stubs", "pg_dump"), []byte(stub), 0o755))
	cases := []struct {
		name  string
		env   map[string]string
		class string
	}{
		{"unreadable", map[string]string{"PATH": "/stubs:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}, "class=UNREADABLE"},
		{"pg_dump fails", map[string]string{"PGHOST": "dt-bk-no-such-host"}, "class=PG_DUMP_FAILED"},
	}
	for _, c := range cases {
		e.rootSh("rm -rf /d/backups/state /d/backups/status")
		env := e.dumpEnv(c.env)
		env["BACKUP_RETRIES"] = "2"
		env["BACKUP_TIME"] = "00:00"
		name := e.start("backup", env, "loop")
		e.eventually(c.name+": NO BACKUP TODAY", func() bool {
			return strings.Contains(e.read("backups/status/dump"), c.class+" try=3/3 file=-: NO BACKUP TODAY")
		})
		mustDocker(t, nil, "rm", "-f", name)
		hist := e.read("backups/status/history")
		for _, try := range []string{"try=1/3", "try=2/3", "try=3/3"} {
			assert.Contains(t, hist, c.class+" "+try, "%s: %s", c.name, hist)
		}
		assert.Contains(t, e.read("backups/status/dump"), c.class+" try=3/3 file=-: NO BACKUP TODAY")
		assert.Equal(t, append(append([]string{}, old...), "notes.txt"), e.ls("backups/local"), "%s: no bad file, no partial, the old dumps stay", c.name)
	}
	// A failing copy: tried 3 times, the remote keeps what it had, and the loop gives the dump up (no endless tries).
	seed := e.copyEnv("localt:/remoteA", nil)
	_, code := e.run("backup-copy", seed, "copy-now") // copies the newest seeded dump
	require.Equal(t, 0, code)
	_, code = e.run("backup", e.dumpEnv(nil), "now")
	require.Equal(t, 0, code)
	bad := e.copyEnv("nosuchremote:/x", map[string]string{"BACKUP_RETRIES": "2"})
	name := e.start("backup-copy", bad, "copy-loop")
	e.eventually("NO OFF-SERVER COPY TODAY", func() bool {
		return strings.Contains(e.read("backups/status/copy"), "NO OFF-SERVER COPY TODAY")
	})
	mustDocker(t, nil, "rm", "-f", name)
	assert.Contains(t, e.read("backups/status/copy"), "class=COPY_FAILED try=3/3")
	assert.Len(t, e.ls("remoteA"), 1)
	assert.Len(t, dumps(e.ls("backups/local")), 7, "a failed copy removes nothing locally either")

	// ./ops server-backups shows what the REAL script wrote: the dump's last line and the copy's final failure.
	e.rootSh("rm -rf /d/backups/state /d/backups/status")
	env := e.dumpEnv(map[string]string{"PGHOST": "dt-bk-no-such-host", "BACKUP_RETRIES": "0"})
	_, code = e.run("backup", env, "now")
	require.Equal(t, 1, code)
	_, code = e.run("backup-copy", e.copyEnv("nosuchremote:/x", map[string]string{"BACKUP_RETRIES": "0"}), "copy-now")
	require.Equal(t, 1, code)
	srv := t.TempDir()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "ops"))
	require.NoError(t, err)
	files := map[string]string{"ops": string(b), "env/.env": "APP_ENV=production\nPOSTGRES_DB=appdb\nOPS_DOMAIN=api.example.com\n", "env/backup.env": "BACKUP_RETRIES=3\n",
		"docker/backup/backup.sh": "#!/bin/sh\n", "stubs/docker": "#!/bin/sh\nexit 0\n",
		"docker/.volumes/backups/status/dump": e.read("backups/status/dump"), "docker/.volumes/backups/status/copy": e.read("backups/status/copy")}
	for rel, content := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(srv, rel)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(srv, rel), []byte(content), 0o755))
	}
	gitIn(t, srv, srv, "init", "-q")
	cmd := exec.Command(filepath.Join(srv, "ops"), "server-backups")
	cmd.Dir = srv
	cmd.Env = append(gitEnv(srv), "PATH="+filepath.Join(srv, "stubs")+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Regexp(t, `Last dump: \S+ dump FAILED step=dump class=PG_DUMP_FAILED try=1/1 file=-: NO BACKUP TODAY`, string(out))
	assert.Regexp(t, `Last copy: \S+ copy FAILED step=copy class=COPY_FAILED try=1/1 file=\S+: NO OFF-SERVER COPY TODAY`, string(out))
}

// testBackupSecretsAndExclusion: while a dump waits on a table lock, no secret is on any command
// line in the container; the host cannot take the lock (ops would refuse); with the lock held on the host, a dump
// is skipped (LOCKED) and makes no file; after it, the dump runs.
func testBackupSecretsAndExclusion(t *testing.T) {
	e := newBackupEnv(t)
	lockDir := filepath.Join(e.dir, "backup")
	// A session holds the table: pg_dump waits behind it (up to its lock-wait-timeout).
	holder := exec.Command("docker", "exec", e.pg, "psql", "-U", "appu", "-d", "appdb", "-c", "BEGIN; LOCK TABLE t IN ACCESS EXCLUSIVE MODE; SELECT pg_sleep(40);")
	require.NoError(t, holder.Start())
	t.Cleanup(func() { _ = holder.Process.Kill(); _ = holder.Wait() }) // test cleanup
	e.eventually("the table lock", func() bool {
		return e.sql("appdb", "SELECT count(*) FROM pg_locks l JOIN pg_class c ON c.oid = l.relation WHERE c.relname = 't' AND l.mode = 'AccessExclusiveLock' AND l.granted") == "1"
	})
	name := e.start("backup", e.dumpEnv(nil), "now")
	e.eventually("pg_dump waiting", func() bool {
		return e.sql("appdb", "SELECT count(*) FROM pg_stat_activity WHERE application_name = 'pg_dump' AND wait_event_type = 'Lock'") == "1"
	})
	ps := mustDocker(t, nil, "exec", name, "ps", "-o", "args")
	assert.Contains(t, ps, "pg_dump -Fc")
	for _, s := range e.secrets {
		assert.NotContains(t, ps, s, "a secret on a command line")
	}
	// the host's flock on the same folder fails while the dump holds it.
	d, err := os.Open(lockDir)
	require.NoError(t, err)
	err = syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	assert.ErrorIs(t, err, syscall.EWOULDBLOCK, "ops would refuse: the backup holds the lock")
	require.NoError(t, d.Close())
	_ = holder.Process.Kill() // test step: release the table
	_ = holder.Wait()
	mustDocker(t, nil, "exec", e.pg, "psql", "-U", "appu", "-d", "appdb", "-Atc", "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE query LIKE 'BEGIN; LOCK TABLE t%'")
	e.eventually("the dump ends", func() bool { return strings.Contains(e.read("backups/status/dump"), "dump OK") })
	logs, _ := docker(t, nil, "logs", name)
	for _, s := range e.secrets {
		assert.NotContains(t, logs, s, "a secret in the log")
	}
	// The other direction: ops holds the lock (here: the test), the dump skips and makes no file.
	d, err = os.Open(lockDir)
	require.NoError(t, err)
	require.NoError(t, syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	before := dumps(e.ls("backups/local"))
	out, code := e.run("backup", e.dumpEnv(nil), "now")
	assert.Equal(t, 1, code, out)
	assert.Contains(t, e.read("backups/status/dump"), "class=LOCKED")
	assert.Equal(t, before, dumps(e.ls("backups/local")))
	assert.NotContains(t, strings.Join(e.ls("backups/local"), " "), ".partial")
	require.NoError(t, d.Close())
	out, code = e.run("backup", e.dumpEnv(nil), "now")
	require.Equal(t, 0, code, out)
	// Failure output is redacted too: pg_dump's error names the host it could not find; the log shows [hidden].
	host := "dt-bk-secret-host-" + hexID(t)
	e.secrets = append(e.secrets, host)
	out, code = e.run("backup", e.dumpEnv(map[string]string{"PGHOST": host}), "now")
	assert.Equal(t, 1, code)
	assert.Contains(t, out, `could not translate host name "[hidden]"`)
	assert.NotContains(t, out, host)
	for _, f := range []string{"backups/status/dump", "backups/status/history"} {
		for _, s := range e.secrets {
			assert.NotContains(t, e.read(f), s)
		}
	}
}

// testBackupLoopDue: the loop runs once per day from BACKUP_TIME on; a restarted loop the same day does
// not run again.
func testBackupLoopDue(t *testing.T) {
	e := newBackupEnv(t)
	env := e.dumpEnv(map[string]string{"BACKUP_TIME": "00:00"})
	name := e.start("backup", env, "loop")
	e.eventually("the first dump", func() bool { return strings.Contains(e.read("backups/status/dump"), "dump OK") })
	mustDocker(t, nil, "rm", "-f", name)
	day := strings.TrimSpace(e.read("backups/state/dump-day"))
	pgImage := serverCompose(t).Services["backup"].Image
	today := strings.TrimSpace(mustDocker(t, nil, "run", "--rm", "-e", "TZ=Asia/Tashkent", pgImage, "date", "+%Y-%m-%d"))
	assert.Equal(t, today, day, "the day is counted in BACKUP_TZ")
	name = e.start("backup", env, "loop")
	e.eventually("the second loop's check", func() bool {
		logs, _ := docker(t, nil, "logs", name)
		return strings.Contains(logs, "backup: not due now")
	})
	assert.Len(t, dumps(e.ls("backups/local")), 1, "once a day")
}

// testBackupTimeZone: the zone is explicit; an unknown or empty zone is CONFIG and nothing runs.
func testBackupTimeZone(t *testing.T) {
	e := newBackupEnv(t)
	pgImage := serverCompose(t).Services["backup"].Image
	z := mustDocker(t, nil, "run", "--rm", "-e", "TZ=Asia/Tashkent", pgImage, "date", "-d", "@1797289200", "+%z %H%M")
	assert.Equal(t, "+0500 0400", strings.TrimSpace(z), "2026-12-14T23:00Z is 04:00 in Tashkent")
	// Leading zeros: sh arithmetic would read 08 as a bad octal number (a crash loop) and 010 as 8.
	for k, v := range map[string]string{"BACKUP_RETRIES": "08", "BACKUP_KEEP_LOCAL": "010", "BACKUP_RETRY_MINUTES": "09"} {
		out, code := e.run("backup", e.dumpEnv(map[string]string{k: v}), "now")
		assert.Equal(t, 1, code, "%s=%s: %s", k, v, out)
		assert.Contains(t, out, k+" must be a whole number")
		assert.Contains(t, e.read("backups/status/dump"), "class=CONFIG", k)
	}
	for _, tz := range []string{"Nope/Zone", "", "../etc/passwd"} {
		out, code := e.run("backup", e.dumpEnv(map[string]string{"BACKUP_TZ": tz}), "now")
		assert.Equal(t, 1, code, "%q: %s", tz, out)
		assert.Contains(t, e.read("backups/status/dump"), "class=CONFIG", tz)
	}
	assert.Empty(t, dumps(e.ls("backups/local")))
}

// dockerHistoryRig runs the history harness of backup_history_test.go in the real images of the two backup
// services (their busybox sh, flock, sleep and mktemp), on one host folder mounted as docker-compose.yml mounts
// it: the script at /backup, the data at /backups. No PostgreSQL is needed.
type dockerHistoryRig struct {
	t    *testing.T
	dir  string
	data string // the host side of /backups
}

func newDockerHistoryRig(t *testing.T) *dockerHistoryRig {
	t.Helper()
	r := &dockerHistoryRig{t: t, dir: t.TempDir()}
	r.data = filepath.Join(r.dir, "backups")
	for _, d := range []string{"backup", "backups", "stubs"} {
		require.NoError(t, os.MkdirAll(filepath.Join(r.dir, d), 0o755))
	}
	b, err := os.ReadFile(backupScript(t)) // the real script, or a break check's copy (BACKUP_SCRIPT_FOR_BREAK)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(r.dir, "backup", "backup.sh"), b, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(r.dir, "stubs", "history.sh"), []byte(historyHarness), 0o644))
	// Files made by the containers belong to root: removed through docker, before TempDir's cleanup.
	t.Cleanup(func() {
		_, _ = docker(t, nil, "run", "--rm", "-v", r.dir+":/d", "alpine:3", "rm", "-rf", "/d/backups") // test cleanup
	})
	return r
}

// command is "docker run" of the harness in the image of service; values go in as -e NAME.
func (r *dockerHistoryRig) command(service string, env []string) *exec.Cmd {
	image := serverCompose(r.t).Services[service].Image
	require.NotEmpty(r.t, image, service)
	env = append([]string{"HIST_SCRIPT=/backup/backup.sh", "HIST_DATA=/backups"}, env...)
	a := []string{"run", "--rm", "-v", filepath.Join(r.dir, "backup") + ":/backup", "-v", r.data + ":/backups",
		"-v", filepath.Join(r.dir, "stubs") + ":/stubs:ro"}
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		a = append(a, "-e", k)
	}
	a = append(a, "--entrypoint", "sh", image, "/stubs/history.sh")
	cmd := exec.Command("docker", a...)
	cmd.Env = append(os.Environ(), env...)
	return cmd
}

// testBackupHistoryWriters: the writers of TestBackupScript_HistoryConcurrentWriters in the
// real images, at once, across containers: the dump service beside the copy service, and two dump writers.
func testBackupHistoryWriters(t *testing.T) {
	servicesOf := map[string][]string{"two kinds": {"backup", "backup-copy"}, "same kind": {"backup", "backup"}}
	for _, c := range historyWriterCases {
		t.Run(c.name, func(t *testing.T) {
			r := newDockerHistoryRig(t)
			svc := servicesOf[c.name]
			require.Len(t, svc, len(c.writers))
			runs, pollBad := runWritersConcurrently(t, r.data, c.writers, func(i int, env []string) func() historyRun {
				cmd := r.command(svc[i], env)
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				require.NoError(t, cmd.Start())
				return func() historyRun { return finishHistoryRun(t, cmd.Wait(), &stdout, &stderr) }
			})
			assertHistoryAfterWriters(t, r.data, c.writers, historyWritersN, runs, pollBad)
		})
	}
}

// testBackupHistoryLockBound: with the history lock held (here by the host, on the same file), the
// dump service's status returns after the bounded wait with the kind file written, the history unchanged and one
// line on stderr (busybox's flock has no -w: the wait is the flock -n loop).
func testBackupHistoryLockBound(t *testing.T) {
	r := newDockerHistoryRig(t)
	require.NoError(t, os.MkdirAll(filepath.Join(r.data, "state"), 0o755))
	f, err := os.OpenFile(filepath.Join(r.data, "state", "history.lock"), os.O_RDWR|os.O_CREATE, 0o644)
	require.NoError(t, err)
	defer f.Close()
	run := func(w historyWriter, n int) historyRun {
		cmd := r.command("backup", w.env(n))
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		return finishHistoryRun(t, cmd.Run(), &stdout, &stderr)
	}
	first := run(historyWriter{backups.KindDump, "db-20261216T000001Z.dump"}, 3)
	require.Equal(t, 0, first.code, first.stderr)
	require.Empty(t, first.stderr)
	before, err := os.ReadFile(filepath.Join(r.data, "status", "history"))
	require.NoError(t, err)
	require.Len(t, lines(string(before)), 3)

	require.NoError(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX))
	blocked := historyWriter{backups.KindDump, "db-20261216T000009Z.dump"}
	got := run(blocked, 1)
	assert.Equal(t, 0, got.code)
	assert.Equal(t, "backup: the status history stayed locked for 10 s: this dump line is only in status/dump\n", got.stderr)
	kind, err := os.ReadFile(filepath.Join(r.data, "status", "dump"))
	require.NoError(t, err)
	assert.Equal(t, got.stdout, string(kind))
	assert.True(t, strings.HasSuffix(strings.TrimSpace(got.stdout), blocked.finalLineSuffix(1)), got.stdout)
	after, err := os.ReadFile(filepath.Join(r.data, "status", "history"))
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "the history is unchanged")

	require.NoError(t, syscall.Flock(int(f.Fd()), syscall.LOCK_UN))
	next := run(historyWriter{backups.KindDump, "db-20261216T000010Z.dump"}, 1)
	require.Equal(t, 0, next.code, next.stderr)
	assert.Empty(t, next.stderr)
	after, err = os.ReadFile(filepath.Join(r.data, "status", "history"))
	require.NoError(t, err)
	assert.Equal(t, string(before)+next.stdout, string(after), "the next line goes in")
}

func init() {
	moduleImageTests = append(moduleImageTests, struct {
		name string
		run  func(t *testing.T, tag string)
	}{"BackupRestoreDrill", testBackupRestoreDrill})
	moduleRoundTrip = func(id, pgPass string) ([]roundTripCase, map[string]string) {
		cryptPass := `cr$y "z\ ` + id
		return []roundTripCase{
				{"backup", "PGPASSWORD", pgPass},
				{"backup-copy", "RCLONE_CONFIG_OFFSITE_PASSWORD", cryptPass},
			}, map[string]string{
				"env/backup.env": "RCLONE_CONFIG_OFFSITE_TYPE=crypt\nRCLONE_CONFIG_OFFSITE_PASSWORD='" + cryptPass + "'\n",
			}
	}
	moduleRoundTripCheck = func(t *testing.T, run func(service, script string) (string, error)) {
		// The copy has no database or app secret, the dump no rclone one.
		out, err := run("backup-copy", "env | cut -d= -f1 | sort")
		require.NoError(t, err)
		for _, name := range strings.Fields(out) {
			assert.False(t, strings.HasPrefix(name, "POSTGRES_") || strings.HasPrefix(name, "REDIS_") || strings.HasPrefix(name, "PG") ||
				name == "JWT_SECRET", "backup-copy sees %s", name)
		}
		out, err = run("backup", "env | cut -d= -f1 | sort")
		require.NoError(t, err)
		for _, name := range strings.Fields(out) {
			assert.False(t, strings.HasPrefix(name, "RCLONE_") || strings.HasPrefix(name, "REDIS_") || name == "POSTGRES_PASSWORD" ||
				name == "JWT_SECRET", "backup sees %s", name)
		}
	}
}

// drillSchema is put beside the app's own schema in the restore drill: every kind of object a dump must carry (a
// sequence, a trigger and its function, a CHECK, a foreign key, a view).
const drillSchema = `
CREATE TABLE drill_items (
	id bigserial PRIMARY KEY,
	owner_id bigint NOT NULL REFERENCES users (id),
	name text NOT NULL CONSTRAINT drill_items_name_check CHECK (length(name) > 0),
	price numeric(12, 2) NOT NULL,
	version int NOT NULL DEFAULT 0
);
CREATE FUNCTION drill_bump() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	NEW.version := OLD.version + 1;
	RETURN NEW;
END
$$;
CREATE TRIGGER drill_items_bump BEFORE UPDATE ON drill_items FOR EACH ROW EXECUTE FUNCTION drill_bump();
CREATE VIEW drill_totals AS SELECT owner_id, sum(price) AS total FROM drill_items GROUP BY owner_id;
`

// testBackupRestoreDrill: the restore drill on the app's own schema. The image's migrator builds the schema in an
// empty database on the test server; rows go in through the harness fixtures (and a few objects of every kind beside
// them); backup.sh dumps it with the backup service's own image and command and restores it into a NEW database.
// Every table's rows, every sequence, trigger, constraint, function and view are equal, and on the restored database
// the trigger still fires, the CHECK and the foreign key still refuse, and a serial table hands out a fresh id.
func testBackupRestoreDrill(t *testing.T, tag string) {
	ctx := context.Background()
	db := testutil.NewEmptyDB(t)
	c := db.Config.Database
	require.NotEqual(t, "5443", c.Port, "never the dev server")
	flags, env := dbEnv(map[string]string{
		"APP_ENV": "testing", "DB_HOST": c.Host, "DB_PORT": c.Port, "POSTGRES_USER": c.User,
		"POSTGRES_PASSWORD": c.Password, "POSTGRES_DB": db.Name, "DB_SSLMODE": "disable",
	})
	mustDocker(t, env, append(append([]string{"run", "--rm", "--network", "host"}, flags...), "--entrypoint", "./migrator", tag, "up")...)
	_, err := db.DB.ExecContext(ctx, drillSchema)
	require.NoError(t, err)
	for i := 0; i < 5; i++ {
		u := testutil.CreateUser(t, db.DB, auth.RoleUser)
		for j := 0; j < 4; j++ {
			_, err := db.DB.ExecContext(ctx, "INSERT INTO drill_items (owner_id, name, price) VALUES (?, ?, ?)", u.ID, fmt.Sprintf("item %d-%d", i, j), fmt.Sprintf("%d.%02d", 10+j, i))
			require.NoError(t, err)
		}
	}
	_, err = db.DB.ExecContext(ctx, "UPDATE drill_items SET price = price + 1 WHERE id % 3 = 0")
	require.NoError(t, err)

	// The dump and the restore: the backup service's image and entrypoint, values as -e NAME only.
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "backup"), 0o755))
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "docker", "backup", "backup.sh"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "backup", "backup.sh"), b, 0o755))
	t.Cleanup(func() { cleanupDocker(t, "run", "--rm", "-v", dir+":/d", "alpine:3", "rm", "-rf", "/d/backups") })
	svc := serverCompose(t).Services["backup"]
	bflags, benv := dbEnv(map[string]string{"PGHOST": c.Host, "PGPORT": c.Port, "PGUSER": c.User, "PGPASSWORD": c.Password,
		"PGDATABASE": db.Name, "PGSSLMODE": "disable", "BACKUP_TZ": "UTC"})
	script := func(mode ...string) string {
		a := append([]string{"run", "--rm", "--network", "host", "-v", filepath.Join(dir, "backup") + ":/backup:ro",
			"-v", filepath.Join(dir, "backups") + ":/backups"}, bflags...)
		a = append(append(a, "--entrypoint", svc.Entrypoint[0], svc.Image), svc.Entrypoint[1:]...)
		out := mustDocker(t, benv, append(a, mode...)...)
		assert.NotContains(t, out, c.Password)
		return out
	}
	script("now")
	files := mustDocker(t, nil, "run", "--rm", "-v", dir+":/d:ro", "alpine:3", "ls", "/d/backups/local")
	local := dumps(lines(files))
	require.Len(t, local, 1)
	out := script("restore", "local/"+local[0], "new")
	m := regexp.MustCompile(`Restored into database (\S+)\.`).FindStringSubmatch(out)
	require.NotNil(t, m, out)
	restoredName := m[1]
	require.True(t, strings.HasPrefix(restoredName, db.Name+"_restore_"), restoredName)
	t.Cleanup(func() {
		_, err := db.DB.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+pgIdent(restoredName)+" WITH (FORCE)")
		assert.NoError(t, err, "drop the restored database (test server)")
	})
	rc := c
	rc.Name = restoredName
	rdb, err := database.NewPostgresDB(rc)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, rdb.Close()) })

	// Equal: every table's rows (count + md5 of the sorted rows), every sequence, trigger, constraint, function, view.
	var tables []string
	require.NoError(t, db.DB.NewRaw("SELECT tablename FROM pg_tables WHERE schemaname = 'public' ORDER BY 1").Scan(ctx, &tables))
	require.Contains(t, tables, "users")
	require.Contains(t, tables, "drill_items")
	for _, tb := range tables {
		q := "SELECT count(*)::text || ':' || COALESCE(md5(string_agg(x::text, E'\\n' ORDER BY x::text)), '-') FROM public." + pgIdent(tb) + " x"
		var src, dst string
		require.NoError(t, db.DB.NewRaw(q).Scan(ctx, &src))
		require.NoError(t, rdb.NewRaw(q).Scan(ctx, &dst), tb)
		assert.Equal(t, src, dst, "table %s", tb)
	}
	for _, q := range []string{
		"SELECT string_agg(sequencename || '=' || COALESCE(last_value::text, 'null'), ',' ORDER BY sequencename) FROM pg_sequences WHERE schemaname = 'public'",
		"SELECT string_agg(tgrelid::regclass::text || '.' || tgname, ',' ORDER BY tgrelid::regclass::text, tgname) FROM pg_trigger WHERE NOT tgisinternal",
		"SELECT string_agg(conname, ',' ORDER BY conname) FROM pg_constraint c JOIN pg_namespace n ON n.oid = c.connamespace WHERE n.nspname = 'public'",
		"SELECT string_agg(proname, ',' ORDER BY proname) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'public'",
		"SELECT string_agg(viewname, ',' ORDER BY viewname) FROM pg_views WHERE schemaname = 'public'",
		"SELECT string_agg(indexname, ',' ORDER BY indexname) FROM pg_indexes WHERE schemaname = 'public'",
	} {
		var src, dst string
		require.NoError(t, db.DB.NewRaw(q).Scan(ctx, &src))
		require.NoError(t, rdb.NewRaw(q).Scan(ctx, &dst))
		assert.Equal(t, src, dst, q)
		assert.NotEmpty(t, src, q)
	}

	// The restored database works: the trigger fires ...
	var version int
	require.NoError(t, rdb.NewRaw("UPDATE drill_items SET price = price + 1 WHERE id = 1 RETURNING version").Scan(ctx, &version))
	var srcVersion int
	require.NoError(t, db.DB.NewRaw("SELECT version FROM drill_items WHERE id = 1").Scan(ctx, &srcVersion))
	assert.Equal(t, srcVersion+1, version, "the trigger came back")
	// ... the CHECK and the foreign key still refuse ...
	_, err = rdb.ExecContext(ctx, "INSERT INTO drill_items (owner_id, name, price) VALUES ((SELECT min(id) FROM users), '', 1)")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "drill_items_name_check")
	_, err = rdb.ExecContext(ctx, "INSERT INTO drill_items (owner_id, name, price) VALUES (-1, 'x', 1)")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "foreign key")
	// ... and a serial table hands out a fresh id.
	var maxID int64
	require.NoError(t, db.DB.NewRaw("SELECT max(id) FROM users").Scan(ctx, &maxID))
	u := testutil.CreateUser(t, rdb, auth.RoleUser)
	assert.Greater(t, u.ID, maxID)
}

func pgIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
