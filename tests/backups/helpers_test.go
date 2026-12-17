package backups_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"new_project/internal/modules/backups"
	"new_project/tests/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// t0 is the base time of the checker tests: a daily 04:00 UTC run.
var t0 = time.Date(2026, 12, 16, 4, 0, 0, 0, time.UTC)

// dumpName is a dump file name of backup.sh's pattern; failedClass one of its classes. Neither may
// reach a message.
const (
	dumpName    = "db-20261216T040012Z.dump"
	failedClass = "PG_DUMP_FAILED"
)

// okLine is an OK line of kind at at.
func okLine(kind backups.Kind, at time.Time) string {
	return fmt.Sprintf("%s %s OK step=check class=- try=1/4 file=%s", at.UTC().Format("2006-01-02T15:04:05Z"), kind, dumpName)
}

// failedLine is a FAILED line (the final try) of kind at at.
func failedLine(kind backups.Kind, at time.Time) string {
	msg := "NO BACKUP TODAY"
	file := "-"
	if kind == backups.KindCopy {
		msg, file = "NO OFF-SERVER COPY TODAY", dumpName
	}
	return fmt.Sprintf("%s %s FAILED step=dump class=%s try=4/4 file=%s: %s", at.UTC().Format("2006-01-02T15:04:05Z"), kind, failedClass, file, msg)
}

// writeStatus replaces the status files of dir (name -> content; "" writes an empty file), like
// backup.sh: a new file renamed over the old one.
func writeStatus(t testing.TB, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		tmp := filepath.Join(dir, "."+name+".new")
		require.NoError(t, os.WriteFile(tmp, []byte(content), 0o644))
		require.NoError(t, os.Rename(tmp, filepath.Join(dir, name)))
	}
}

// goodStatus writes a status where the dump was good 10 minutes before at and its copy at at.
func goodStatus(t testing.TB, dir string, at time.Time) {
	t.Helper()
	writeStatus(t, dir, map[string]string{
		"dump":    okLine(backups.KindDump, at.Add(-10*time.Minute)) + "\n",
		"copy":    okLine(backups.KindCopy, at) + "\n",
		"history": okLine(backups.KindDump, at.Add(-10*time.Minute)) + "\n" + okLine(backups.KindCopy, at) + "\n",
	})
}
