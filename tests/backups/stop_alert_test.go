package backups_test

// The backup checker with the alert module's Telegram outlet, stopped with the app while a send hangs. This file
// goes with the alert module (MODULARITY.md).

import (
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"

	"new_project/internal/core/config"
	"new_project/tests/internal/testutil"
)

// TestBackupChecker_StopsMidCheck: the app stops while the checker's first message hangs at a Telegram that never
// answers (both kinds are due). The send ends at its own deadline, the checker sends nothing more, the app stops
// within its shutdown bound, and no goroutine of it is left.
func TestBackupChecker_StopsMidCheck(t *testing.T) {
	l := captureLog(t)
	var requests atomic.Int64
	released := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		// Read the body: only then does the server watch the connection and see the client hang up.
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return
		}
		select { // never answers: the client's deadline ends it (or the test's end)
		case <-r.Context().Done():
		case <-released:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(released) }) // runs first
	tdb := testutil.NewTestDB(t)
	cfg := *tdb.Config
	cfg.Backup = backupCfg(t.TempDir()) // empty: both kinds MISSING
	cfg.Backup.Alerts = config.BackupAlertsTelegram
	cfg.Alert = config.AlertConfig{TelegramBotToken: "123456789:AAFakeTokenForTheStopTest_abcdefgh",
		TelegramChatIDs: []string{"-1001"}, TelegramAPIURL: srv.URL}
	baseline := runtime.NumGoroutine()
	stop := runHTTPApp(t, &cfg)
	waitFor(t, "the start line", func() bool { return l.count("backup checker: started (Telegram and log lines)") == 1 })
	waitFor(t, "the first message at Telegram", func() bool { return requests.Load() == 1 })
	stop() // fails if the app does not stop within its bound
	assert.Equal(t, int64(1), requests.Load(), "no message after the app stopped")
	assert.Equal(t, 1, l.count("ERROR alert[backup]: No good"), "one message sent (the dump's), not the copy's")
	waitFor(t, "the goroutines back to the baseline", func() bool { return runtime.NumGoroutine() <= baseline })
}
