package deploy_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The backups module: the pure parts of docker/backup/backup.sh (retention plans, the daily due check, redact) run
// here under dash, a strict POSIX shell; the docker tests (tag dockerimage) run the same file under busybox in the
// real images. This file goes with the module (MODULARITY.md).

// envBackupScript overrides the script the host tests run (a break check runs a changed copy outside the
// repository); default docker/backup/backup.sh. The docker tests always copy the real file.
const envBackupScript = "BACKUP_SCRIPT_FOR_BREAK"

func backupScript(t *testing.T) string {
	t.Helper()
	src := os.Getenv(envBackupScript)
	if src == "" {
		src = filepath.Join(repoRoot(t), "docker", "backup", "backup.sh")
	}
	p, err := filepath.Abs(src)
	require.NoError(t, err)
	return p
}

// dash runs backup.sh with dash; env replaces the environment (nothing of ours leaks in).
func dash(t *testing.T, env []string, stdin string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("dash", append([]string{backupScript(t)}, args...)...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "LANG=C"}, env...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		require.ErrorAs(t, err, &ee, "%s", out)
		code = ee.ExitCode()
	}
	return string(out), code
}

func lines(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func dumpName(d time.Time) string { return "db-" + d.UTC().Format("20060102T150405Z") + ".dump" }

// TestBackupScript_Parses: the script is valid for dash and bash in POSIX mode.
func TestBackupScript_Parses(t *testing.T) {
	t.Parallel()
	for _, sh := range [][]string{{"dash", "-n"}, {"bash", "--posix", "-n"}} {
		out, err := exec.Command(sh[0], append(sh[1:], backupScript(t))...).CombinedOutput()
		require.NoError(t, err, "%v: %s", sh, out)
	}
}

// TestBackupScript_LocalRetention: by COUNT of good dumps: the newest N stay, the older ones go; names
// that are not ours are never touched; fewer than N removes nothing.
func TestBackupScript_LocalRetention(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 1, 23, 0, 0, 0, time.UTC)
	var names []string
	for i := 0; i < 8; i++ {
		names = append(names, dumpName(start.AddDate(0, 0, i)))
	}
	foreign := []string{"db-20200101T000000Z.dump.partial", ".db-20200101T000000Z.dump.partial", "notes.txt", "db-2020.dump",
		"db-20200101T000000Z.dump.bak", "gz-20200101T000000Z.dump"}
	in := strings.Join(append(append([]string{}, foreign...), names...), "\n") + "\n"
	out, code := dash(t, nil, in, "plan-local", "7")
	require.Equal(t, 0, code)
	assert.Equal(t, []string{names[0]}, lines(out), "only the 8th oldest goes")

	out, _ = dash(t, nil, strings.Join(names[:7], "\n")+"\n", "plan-local", "7")
	assert.Empty(t, lines(out), "7 or fewer: nothing goes")
	out, _ = dash(t, nil, in, "plan-local", "1")
	assert.Equal(t, names[:7], sortedLines(out))
	out, _ = dash(t, nil, strings.Join(foreign, "\n")+"\n", "plan-local", "1")
	assert.Empty(t, lines(out), "never a name that is not ours")
	// Duplicates count once.
	out, _ = dash(t, nil, strings.Join(append(names, names...), "\n")+"\n", "plan-local", "7")
	assert.Equal(t, []string{names[0]}, lines(out))
}

func sortedLines(s string) []string {
	l := lines(s)
	sort.Strings(l)
	return l
}

// TestBackupScript_RemoteRetention: the newest 30 daily dumps, plus the first dump of each of the newest
// 12 months that have one.
func TestBackupScript_RemoteRetention(t *testing.T) {
	t.Parallel()
	start := time.Date(2025, 9, 1, 23, 0, 0, 0, time.UTC)
	var names []string
	for i := 0; i < 450; i++ { // Sep 2025 .. Nov 2026, one a day
		names = append(names, dumpName(start.AddDate(0, 0, i)))
	}
	out, code := dash(t, nil, strings.Join(names, "\n")+"\n", "plan-remote", "30", "12")
	require.Equal(t, 0, code)
	del := map[string]bool{}
	for _, l := range lines(out) {
		del[l] = true
	}
	var kept []string
	for _, n := range names {
		if !del[n] {
			kept = append(kept, n)
		}
	}
	want := map[string]bool{}
	for _, n := range names[len(names)-30:] {
		want[n] = true
	}
	// The newest 12 months with a dump: Dec 2025 .. Nov 2026, first of each.
	for m := 0; m < 12; m++ {
		want[dumpName(time.Date(2025, 12+time.Month(m), 1, 23, 0, 0, 0, time.UTC))] = true
	}
	var wantList []string
	for n := range want {
		wantList = append(wantList, n)
	}
	sort.Strings(wantList)
	assert.Equal(t, wantList, kept)
	assert.Len(t, kept, 41, "30 daily + 11 older month starts (Nov 1 is among the dailies)")

	// A month whose first day failed keeps its first GOOD dump.
	gap := []string{"db-20260102T230000Z.dump", "db-20260103T230000Z.dump", "db-20260201T230000Z.dump"}
	out, _ = dash(t, nil, strings.Join(gap, "\n")+"\n", "plan-remote", "1", "12")
	assert.Equal(t, []string{"db-20260103T230000Z.dump"}, lines(out))
	// Zero months: only the dailies stay. Foreign names are never in the plan.
	out, _ = dash(t, nil, "x.dump\n"+strings.Join(gap, "\n")+"\n", "plan-remote", "2", "0")
	assert.Equal(t, []string{"db-20260102T230000Z.dump"}, lines(out))
}

// TestBackupScript_Due: the dump is due once a day from BACKUP_TIME on (in BACKUP_TZ; the loop passes
// the zone's clock), and a started day never runs twice.
func TestBackupScript_Due(t *testing.T) {
	t.Parallel()
	cases := []struct {
		now, at, last, today string
		due                  bool
	}{
		{"0400", "04:00", "2026-12-14", "2026-12-15", true},
		{"0359", "04:00", "2026-12-14", "2026-12-15", false},
		{"2359", "04:00", "2026-12-14", "2026-12-15", true}, // a late start catches up
		{"0400", "04:00", "2026-12-15", "2026-12-15", false},
		{"0000", "00:00", "", "2026-12-15", true},
		{"0830", "08:30", "x", "2026-12-15", true}, // 08 and 09 are decimal, not octal
		{"0929", "09:30", "x", "2026-12-15", false},
	}
	for _, c := range cases {
		_, code := dash(t, nil, "", "due", c.now, c.at, c.last, c.today)
		assert.Equal(t, c.due, code == 0, "%+v", c)
	}
	// The loop reads the clock in BACKUP_TZ with date (the zone's own clock): a zone of UTC+5 all year gives 04:00
	// for 23:00Z the day before; UTC gives the UTC clock.
	at := time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC)
	cmd := exec.Command("date", "-d", "@"+strconv.FormatInt(at.Unix(), 10), "+%H%M")
	cmd.Env = []string{"TZ=Asia/Tashkent"}
	out, err := cmd.Output()
	require.NoError(t, err)
	assert.Equal(t, "0400", strings.TrimSpace(string(out)))
	cmd = exec.Command("date", "-d", "@"+strconv.FormatInt(at.Unix(), 10), "+%H%M")
	cmd.Env = []string{"TZ=UTC"}
	out, err = cmd.Output()
	require.NoError(t, err)
	assert.Equal(t, "2300", strings.TrimSpace(string(out)))
}

// TestBackupScript_Redact: every value of our variables is hidden from pg_dump's and rclone's messages,
// whatever characters it has; short values (under 3 characters) and other variables are left.
func TestBackupScript_Redact(t *testing.T) {
	t.Parallel()
	secrets := map[string]string{
		"PGPASSWORD":                     `pa$x "q' sp\ace`,
		"RCLONE_CONFIG_OFFSITE_PASSWORD": "obsc-" + strings.Repeat("Ab", 8),
		"RCLONE_CONFIG_DRIVE_TOKEN":      `{"refresh_token":"1//0abc"}`,
		"BACKUP_TZ":                      "Asia/Tashkent",
		"POSTGRES_PASSWORD":              "a.b*c[d]^e",
		"RCLONE_CONFIG_OFFSITE_REMOTE":   "drive:path/with spaces",
		"REDIS_PASSWORD":                 "re&dis\\1",
		"PGPORT":                         "5432",
	}
	var env []string
	var in strings.Builder
	for k, v := range secrets {
		env = append(env, k+"="+v)
		in.WriteString("error near " + v + " here\n")
	}
	env = append(env, "BACKUP_RETRIES=3", "HOME=/root-home-value")
	in.WriteString("try 3 of 4 at /root-home-value\n")
	out, code := dash(t, env, in.String(), "redact")
	require.Equal(t, 0, code)
	for k, v := range secrets {
		assert.NotContains(t, out, v, k)
	}
	assert.Equal(t, len(secrets), strings.Count(out, "error near [hidden] here"))
	assert.Contains(t, out, "try 3 of 4 at /root-home-value", "a 1-character value and other variables stay")

	// One value inside another (a password that starts with the database name): the longer one is hidden whole.
	for i := 0; i < 5; i++ { // map order differs between runs of awk: try a few times
		out, code = dash(t, []string{"PGDATABASE=shopdb", "PGPASSWORD=shopdb_pw123", "POSTGRES_USER=shop"}, "auth shopdb_pw123 on shopdb as shop\n", "redact")
		require.Equal(t, 0, code)
		assert.Equal(t, "auth [hidden] on [hidden] as [hidden]\n", out)
	}
}

// TestBackupScript_NoValueOnACommandLine: the script passes values to pg_dump, psql and rclone only
// through their environment: no $PG*, $POSTGRES_*, $RCLONE_* or $BACKUP_REMOTE* value is an argument, and the
// remote is the fixed name offsite:.
func TestBackupScript_NoValueOnACommandLine(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(backupScript(t))
	require.NoError(t, err)
	for i, l := range strings.Split(string(b), "\n") {
		code := strings.TrimSpace(l)
		if strings.HasPrefix(code, "#") {
			continue
		}
		for _, tool := range []string{"pg_dump ", "pg_restore ", "psql ", "rclone ", "rclone_q "} {
			if j := strings.Index(code, tool); j >= 0 {
				assert.NotRegexp(t, `\$\{?(PG[A-Z]+|POSTGRES_[A-Z_]+|RCLONE_[A-Z_]+|BACKUP_REMOTE[A-Z_]*)`, code[j:], "line %d: %s", i+1, code)
			}
		}
	}
	assert.Contains(t, string(b), "REMOTE=offsite:")
}
