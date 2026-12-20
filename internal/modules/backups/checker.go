package backups

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"time"

	"new_project/internal/core/clock"
	"new_project/internal/core/config"
)

// The status checker (CONTRIBUTING.md "Backups"). It runs in the api process (the http mode,
// alone or in a list), on a ticker owned by the app's lifecycle: one check at start, then every CheckInterval,
// until the app stops. It never runs inside a request and never blocks the start. Each check
// reads the read-only status mount and, per kind (the dump, the off-server copy):
//
//   - a kind with no good backup (stale after StaleHours, missing, unreadable, ...) sends one
//     message, again at most once per RepeatHours while the problem lasts;
//   - a kind that is good again after a message sends one "OK again" message.
//
// The repeat state is in memory: a restart forgets it (at most one extra message, accepted). A
// message is the problem's log line too: one line per message, never more.

// CheckInterval is how often the checker reads the status.
const CheckInterval = 30 * time.Minute

// Notify delivers one message (an alert or an "OK again"). It never fails the check: the alert
// module's Send logs it and bounds its own work; the log-only outlet writes a log line.
type Notify func(ctx context.Context, text string)

// Mode is what the checker does, decided from BACKUP_ALERTS, the environment and whether a Telegram
// outlet (the alert module, configured) is there.
type Mode string

// The checker's modes.
const (
	ModeOff      Mode = "off"
	ModeLogOnly  Mode = "log-only"
	ModeTelegram Mode = "telegram"
)

// errNoAlertsSetting and the others are the start refusals of a production-like environment: a
// configuration mistake caught at deploy. Telegram being reachable is never part of it.
var (
	errNoAlertsSetting  = errors.New("BACKUP_ALERTS must be set in a production-like environment (the backups module is present): telegram, log-only or off")
	errNoAlertModule    = errors.New("BACKUP_ALERTS=telegram needs the alert module (internal/modules/alert), which is not present: use log-only or off")
	errTelegramNotReady = errors.New("BACKUP_ALERTS=telegram needs ALERT_TELEGRAM_BOT_TOKEN and ALERT_TELEGRAM_CHAT_IDS")
)

// StartCheck refuses a start whose backup alert settings are a mistake, in a production-like
// environment only: BACKUP_ALERTS unset, or telegram without the alert module (telegramOutlet
// false) or without its token and chat ids. A dev-like environment always starts (see Decide).
func StartCheck(cfg *config.Config, telegramOutlet bool) error {
	if config.IsDevLikeEnv(cfg.AppEnv) {
		return nil
	}
	switch cfg.Backup.Alerts {
	case config.BackupAlertsUnset:
		return errNoAlertsSetting
	case config.BackupAlertsTelegram:
		if !telegramOutlet {
			return errNoAlertModule
		}
		if !cfg.Alert.TelegramEnabled() {
			return errTelegramNotReady
		}
	}
	return nil
}

// Decide returns the checker's mode and its one start line. It is called after StartCheck passed:
// in a dev-like environment an unset BACKUP_ALERTS, or telegram without its outlet, is log-only.
func Decide(cfg *config.Config, telegramOutlet bool) (Mode, string) {
	switch cfg.Backup.Alerts {
	case config.BackupAlertsOff:
		return ModeOff, "backup checker: off (BACKUP_ALERTS=off): not started"
	case config.BackupAlertsTelegram:
		if telegramOutlet && cfg.Alert.TelegramEnabled() {
			return ModeTelegram, "backup checker: started (Telegram and log lines)"
		}
		return ModeLogOnly, "backup checker: started with log lines only (BACKUP_ALERTS=telegram without the alert module or its ALERT_TELEGRAM_* settings, allowed in a development environment)"
	case config.BackupAlertsLogOnly:
		return ModeLogOnly, "backup checker: started (log lines only)"
	}
	return ModeLogOnly, "backup checker: started with log lines only (BACKUP_ALERTS unset, allowed in a development environment)"
}

// LogOnly is the log-only outlet: one line per message.
func LogOnly(_ context.Context, text string) { log.Printf("ERROR backup alert: %s", text) }

// Options are test seams; production passes the zero value.
type Options struct {
	// NowForTests replaces the clock.
	NowForTests func() time.Time
	// TickForTests replaces the CheckInterval ticker.
	TickForTests <-chan time.Time
}

// kindState is the in-memory repeat state of one kind.
type kindState struct {
	open     bool // a problem message was sent and no "OK again" since
	lastSent time.Time
}

// Checker is the status checker. Check and Run are not safe for concurrent use: the app runs one
// Run.
type Checker struct {
	cfg         config.BackupConfig
	devLike     bool
	notify      Notify
	now         func() time.Time
	tick        <-chan time.Time
	state       map[Kind]*kindState
	noFolderLog bool
}

// NewChecker builds the checker of the given settings and outlet.
func NewChecker(cfg config.BackupConfig, appEnv config.AppEnv, notify Notify, opts Options) *Checker {
	c := &Checker{cfg: cfg, devLike: config.IsDevLikeEnv(appEnv), notify: notify, now: clock.NowUTC,
		tick: opts.TickForTests, state: map[Kind]*kindState{}}
	if opts.NowForTests != nil {
		c.now = opts.NowForTests
	}
	for _, k := range Kinds {
		c.state[k] = &kindState{}
	}
	return c
}

// Run checks once at once, then at every tick, until ctx ends; it stops its ticker before it
// returns.
func (c *Checker) Run(ctx context.Context) error {
	tick := c.tick
	if tick == nil {
		t := time.NewTicker(CheckInterval)
		defer t.Stop()
		tick = t.C
	}
	c.Check(ctx, c.now())
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick:
			c.Check(ctx, c.now())
		}
	}
}

// Check reads the status at now and sends the messages due.
func (c *Checker) Check(ctx context.Context, now time.Time) {
	now = now.UTC()
	statuses, ok := c.read(now)
	if !ok {
		return
	}
	for _, kind := range Kinds {
		// The app is stopping: no new message (a send may take its whole deadline; Run must end with the app).
		if ctx.Err() != nil {
			return
		}
		st, s := statuses[kind], c.state[kind]
		if st.Problem != ProblemNone {
			if s.open && now.Sub(s.lastSent) < time.Duration(c.cfg.RepeatHours)*time.Hour {
				continue
			}
			c.notify(ctx, ProblemText(kind, st, c.cfg.StaleHours))
			s.open, s.lastSent = true, now
			continue
		}
		if s.open {
			c.notify(ctx, OKAgainText(kind, st.LastGood))
			s.open = false
		}
	}
}

// read reads every kind; ok is false when there is nothing to do (a dev-like environment without
// the status folder: silent, one line per process).
func (c *Checker) read(now time.Time) (map[Kind]KindStatus, bool) {
	out := make(map[Kind]KindStatus, len(Kinds))
	info, err := os.Stat(c.cfg.StatusDir)
	if err != nil || !info.IsDir() {
		problem := ProblemUnreadable
		if errors.Is(err, fs.ErrNotExist) || err == nil {
			problem = ProblemFolderMissing
			if c.devLike {
				if !c.noFolderLog {
					c.noFolderLog = true
					log.Printf("backup checker: no status folder (BACKUP_STATUS_DIR) in a development environment: nothing to check")
				}
				return nil, false
			}
		}
		for _, k := range Kinds {
			out[k] = KindStatus{Problem: problem}
		}
		return out, true
	}
	fsys := os.DirFS(c.cfg.StatusDir)
	stale := time.Duration(c.cfg.StaleHours) * time.Hour
	for _, k := range Kinds {
		out[k] = ReadKindStatus(fsys, k, now, stale)
	}
	return out, true
}

// reasons name a problem in a message: never a file, a path, a class, a step or a status message.
var reasons = map[Problem]string{
	ProblemStale:             "the newest good one is older than %d hours",
	ProblemNever:             "the status shows no good one at all",
	ProblemMissing:           "its status file is missing",
	ProblemUnreadable:        "its status file cannot be read",
	ProblemUnparsable:        "its status file is damaged",
	ProblemHistoryUnreadable: "the status history cannot be read",
	ProblemFuture:            "a status time is in the future, check the server clock",
	ProblemFolderMissing:     "the status folder is not mounted",
}

// lastGoodText is the last good time in UTC, or "never" (the status shows none) or "unknown" (the
// status could not be read far enough to tell).
func lastGoodText(st KindStatus) string {
	switch {
	case st.LastGood != nil:
		return st.LastGood.UTC().Format("2006-01-02 15:04") + " UTC"
	case st.Problem == ProblemNever:
		return "never"
	}
	return "unknown"
}

// ProblemText is the message of a kind with no good backup.
func ProblemText(kind Kind, st KindStatus, staleHours int) string {
	reason := reasons[st.Problem]
	if st.Problem == ProblemStale {
		reason = fmt.Sprintf(reason, staleHours)
	}
	what := "database backup"
	if kind == KindCopy {
		what = "off-server copy of the database backup"
	}
	return fmt.Sprintf("No good %s (last good: %s). Reason: %s. On the server run ./ops server-backups and fix it today.",
		what, lastGoodText(st), reason)
}

// OKAgainText is the one message of a kind that is good again.
func OKAgainText(kind Kind, lastGood *time.Time) string {
	what := "the database backup"
	if kind == KindCopy {
		what = "the off-server copy"
	}
	return fmt.Sprintf("Backups are OK again: %s (last good: %s).", what, lastGoodText(KindStatus{LastGood: lastGood}))
}
