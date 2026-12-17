package backups_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/modules/backups"
)

// TestBackupStatus_ParseLine: the strict form of the status lines (docker/backup/backup.sh,
// status()). Every line backup.sh writes parses; anything else is an error.
func TestBackupStatus_ParseLine(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 16, 4, 0, 12, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		line   string
		kind   backups.Kind
		result backups.Result
		bad    bool
	}{
		{name: "dump OK", line: "2026-12-16T04:00:12Z dump OK step=check class=- try=1/4 file=db-20261216T040012Z.dump",
			kind: backups.KindDump, result: backups.ResultOK},
		{name: "copy OK", line: "2026-12-16T04:00:12Z copy OK step=check class=- try=2/4 file=db-20261216T040012Z.dump",
			kind: backups.KindCopy, result: backups.ResultOK},
		{name: "dump FAILED final", line: "2026-12-16T04:00:12Z dump FAILED step=check class=UNREADABLE try=4/4 file=-: NO BACKUP TODAY",
			kind: backups.KindDump, result: backups.ResultFailed},
		{name: "dump FAILED retry", line: "2026-12-16T04:00:12Z dump FAILED step=dump class=LOCKED try=1/4 file=-: next try after the set wait",
			kind: backups.KindDump, result: backups.ResultFailed},
		{name: "dump FAILED config forever", line: "2026-12-16T04:00:12Z dump FAILED step=config class=CONFIG try=-/- file=-: NO BACKUP TODAY (fix env, then recreate the service)",
			kind: backups.KindDump, result: backups.ResultFailed},
		{name: "dump FAILED config now", line: "2026-12-16T04:00:12Z dump FAILED step=config class=CONFIG try=1/1 file=-: NO BACKUP TODAY",
			kind: backups.KindDump, result: backups.ResultFailed},
		{name: "copy FAILED final", line: "2026-12-16T04:00:12Z copy FAILED step=check class=CHECK_FAILED try=4/4 file=db-20261216T040012Z.dump: NO OFF-SERVER COPY TODAY",
			kind: backups.KindCopy, result: backups.ResultFailed},
		{name: "copy FAILED no remote", line: "2026-12-16T04:00:12Z copy FAILED step=config class=NO_REMOTE try=-/- file=-: NO OFF-SERVER COPY TODAY (fix env, then recreate the service)",
			kind: backups.KindCopy, result: backups.ResultFailed},
		{name: "empty", line: "", bad: true},
		{name: "garbage", line: "hello world", bad: true},
		{name: "binary", line: "\x00\x01\x02", bad: true},
		{name: "two lines", line: okLine(backups.KindDump, at) + "\n" + okLine(backups.KindDump, at), bad: true},
		{name: "unknown kind", line: "2026-12-16T04:00:12Z restore OK step=check class=- try=1/4 file=db-20261216T040012Z.dump", bad: true},
		{name: "another project's dump name", line: "2026-12-16T04:00:12Z dump OK step=check class=- try=1/4 file=gz-20261216T040012Z.dump", bad: true},
		{name: "unknown result", line: "2026-12-16T04:00:12Z dump DONE step=check class=- try=1/4 file=db-20261216T040012Z.dump", bad: true},
		{name: "lowercase ok", line: "2026-12-16T04:00:12Z dump ok step=check class=- try=1/4 file=db-20261216T040012Z.dump", bad: true},
		{name: "bad time", line: "2026-13-40T04:00:12Z dump OK step=check class=- try=1/4 file=db-20261216T040012Z.dump", bad: true},
		{name: "local time", line: "2026-12-16T04:00:12+05:00 dump OK step=check class=- try=1/4 file=db-20261216T040012Z.dump", bad: true},
		{name: "OK with message", line: "2026-12-16T04:00:12Z dump OK step=check class=- try=1/4 file=db-20261216T040012Z.dump: fine", bad: true},
		{name: "OK with a class", line: "2026-12-16T04:00:12Z dump OK step=check class=EMPTY try=1/4 file=db-20261216T040012Z.dump", bad: true},
		{name: "OK without a file", line: "2026-12-16T04:00:12Z dump OK step=check class=- try=1/4 file=-", bad: true},
		{name: "OK at another step", line: "2026-12-16T04:00:12Z dump OK step=dump class=- try=1/4 file=db-20261216T040012Z.dump", bad: true},
		{name: "FAILED without message", line: "2026-12-16T04:00:12Z dump FAILED step=dump class=LOCKED try=1/4 file=-", bad: true},
		{name: "trailing space", line: "2026-12-16T04:00:12Z dump OK step=check class=- try=1/4 file=db-20261216T040012Z.dump ", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := backups.ParseStatusLine(tc.line)
			if tc.bad {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.kind, got.Kind)
			assert.Equal(t, tc.result, got.Result)
			assert.Equal(t, at, got.Time)
		})
	}
}

// TestBackupStatus_ReadKind: the status of one kind, fail closed: a missing, unreadable or damaged
// file and a future time are problems; a retry's FAILED line keeps the last good time of the
// history; damaged history lines are skipped, never read as OK.
func TestBackupStatus_ReadKind(t *testing.T) {
	t.Parallel()
	now := t0.Add(3 * time.Hour)
	stale := 26 * time.Hour
	dump, copyK := backups.KindDump, backups.KindCopy
	yesterday := now.Add(-20 * time.Hour) // the last good run, not yet stale
	for _, tc := range []struct {
		name     string
		files    map[string]string
		dirs     []string // folders created in the status folder
		kind     backups.Kind
		problem  backups.Problem
		lastGood *time.Time
	}{
		{name: "OK", files: map[string]string{"dump": okLine(dump, t0) + "\n"}, kind: dump, lastGood: &t0},
		{name: "OK without newline", files: map[string]string{"dump": okLine(dump, t0)}, kind: dump, lastGood: &t0},
		{name: "OK stale", files: map[string]string{"dump": okLine(dump, now.Add(-stale)) + "\n"}, kind: dump,
			problem: backups.ProblemStale, lastGood: ptr(now.Add(-stale))},
		{name: "FAILED latest, OK in history", kind: dump, lastGood: &yesterday, files: map[string]string{
			"dump":    failedLine(dump, t0) + "\n",
			"history": okLine(dump, yesterday) + "\n" + okLine(copyK, t0) + "\n" + failedLine(dump, t0) + "\n",
		}},
		{name: "FAILED latest, newest OK in history wins", kind: dump, lastGood: &yesterday, files: map[string]string{
			"dump":    failedLine(dump, t0) + "\n",
			"history": okLine(dump, yesterday.Add(-time.Hour)) + "\n" + okLine(dump, yesterday) + "\n",
		}},
		{name: "FAILED latest, stale OK in history", kind: dump, problem: backups.ProblemStale, lastGood: ptr(now.Add(-27 * time.Hour)), files: map[string]string{
			"dump":    failedLine(dump, t0) + "\n",
			"history": okLine(dump, now.Add(-27*time.Hour)) + "\n" + failedLine(dump, t0) + "\n",
		}},
		{name: "FAILED, no OK anywhere", kind: dump, problem: backups.ProblemNever, files: map[string]string{
			"dump":    failedLine(dump, t0) + "\n",
			"history": failedLine(dump, t0) + "\n" + okLine(copyK, t0) + "\n",
		}},
		{name: "FAILED, no history", kind: dump, problem: backups.ProblemHistoryUnreadable,
			files: map[string]string{"dump": failedLine(dump, t0) + "\n"}},
		{name: "FAILED, history a folder", kind: dump, problem: backups.ProblemHistoryUnreadable, dirs: []string{"history"},
			files: map[string]string{"dump": failedLine(dump, t0) + "\n"}},
		{name: "FAILED, history too large", kind: dump, problem: backups.ProblemHistoryUnreadable, files: map[string]string{
			"dump":    failedLine(dump, t0) + "\n",
			"history": strings.Repeat(okLine(dump, t0)+"\n", 4000),
		}},
		{name: "missing", kind: dump, problem: backups.ProblemMissing,
			files: map[string]string{"copy": okLine(copyK, t0) + "\n", "history": okLine(dump, t0) + "\n"}, lastGood: &t0},
		{name: "missing everything", kind: copyK, problem: backups.ProblemMissing},
		{name: "unreadable (a folder)", kind: dump, problem: backups.ProblemUnreadable, dirs: []string{"dump"}},
		{name: "unreadable (too large)", kind: dump, problem: backups.ProblemUnreadable,
			files: map[string]string{"dump": okLine(dump, t0) + strings.Repeat(" ", 5<<10)}},
		{name: "empty", kind: dump, problem: backups.ProblemUnparsable, files: map[string]string{"dump": ""}},
		{name: "only a newline", kind: dump, problem: backups.ProblemUnparsable, files: map[string]string{"dump": "\n"}},
		{name: "garbage", kind: dump, problem: backups.ProblemUnparsable, files: map[string]string{"dump": "OK\n"}},
		{name: "two lines", kind: dump, problem: backups.ProblemUnparsable,
			files: map[string]string{"dump": okLine(dump, t0) + "\n" + okLine(dump, t0) + "\n"}},
		{name: "the other kind's line", kind: dump, problem: backups.ProblemUnparsable,
			files: map[string]string{"dump": okLine(copyK, t0) + "\n"}},
		{name: "future beyond the tolerance", kind: dump, problem: backups.ProblemFuture,
			files: map[string]string{"dump": okLine(dump, now.Add(backups.FutureTolerance+time.Second)) + "\n"}},
		{name: "future within the tolerance", kind: dump, lastGood: ptr(now.Add(backups.FutureTolerance)),
			files: map[string]string{"dump": okLine(dump, now.Add(backups.FutureTolerance)) + "\n"}},
		{name: "FAILED in the future", kind: dump, problem: backups.ProblemFuture, lastGood: &t0, files: map[string]string{
			"dump":    failedLine(dump, now.Add(24*time.Hour)) + "\n",
			"history": okLine(dump, t0) + "\n",
		}},
		{name: "future OK in history", kind: dump, problem: backups.ProblemFuture, lastGood: &yesterday, files: map[string]string{
			"dump":    failedLine(dump, t0) + "\n",
			"history": okLine(dump, yesterday) + "\n" + okLine(dump, now.Add(48*time.Hour)) + "\n",
		}},
		{name: "garbage history lines skipped", kind: dump, lastGood: &yesterday, files: map[string]string{
			"dump": failedLine(dump, t0) + "\n",
			"history": "garbage\n" + okLine(dump, yesterday) + "\n" + strings.Replace(okLine(dump, t0), " OK ", " 0K ", 1) + "\n" +
				okLine(dump, t0)[:30] + "\n\n",
		}},
		{name: "garbage history only", kind: dump, problem: backups.ProblemNever, files: map[string]string{
			"dump":    failedLine(dump, t0) + "\n",
			"history": "x\ny\n" + okLine(dump, t0)[:40] + "\n",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, d := range tc.dirs {
				require.NoError(t, os.Mkdir(filepath.Join(dir, d), 0o755))
			}
			writeStatus(t, dir, tc.files)
			got := backups.ReadKindStatus(os.DirFS(dir), tc.kind, now, stale)
			assert.Equal(t, tc.problem, got.Problem)
			if tc.lastGood == nil {
				assert.Nil(t, got.LastGood)
			} else if assert.NotNil(t, got.LastGood) {
				assert.Equal(t, *tc.lastGood, *got.LastGood)
			}
		})
	}
}

func ptr(t time.Time) *time.Time { return &t }
