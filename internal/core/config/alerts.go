package config

import (
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

// AlertConfig holds the outlets of the alert module (internal/modules/alert): every alert is an
// ERROR log line, and with a bot token and at least one chat id also a Telegram message. The bot
// token is its own variable, independent of the bot module's BOT_TOKEN (the same value is allowed).
type AlertConfig struct {
	// TelegramBotToken (ALERT_TELEGRAM_BOT_TOKEN) is a secret: it is never logged (it is part of
	// the Bot API URL, so an HTTP error is logged by its class only).
	TelegramBotToken string
	// TelegramChatIDs (ALERT_TELEGRAM_CHAT_IDS) are the chats every alert goes to: a group (a
	// negative id; the bot is a member) or a private chat (the person pressed Start in the bot).
	TelegramChatIDs []string
	// TelegramAPIURL (ALERT_TELEGRAM_API_URL) replaces the Telegram Bot API server (a local Bot API
	// server, or a fake in tests); empty means Telegram's.
	TelegramAPIURL string
}

// TelegramEnabled reports whether the Telegram outlet is configured (a token and a chat id).
func (a AlertConfig) TelegramEnabled() bool {
	return a.TelegramBotToken != "" && len(a.TelegramChatIDs) > 0
}

// The alert outlet's defaults and bounds.
const (
	// DefaultAlertTelegramBotToken is empty: no Telegram outlet (log lines only).
	DefaultAlertTelegramBotToken = ""
	// DefaultAlertTelegramAPIURL is Telegram's own Bot API server.
	DefaultAlertTelegramAPIURL = "https://api.telegram.org"
	// MaxAlertTelegramChats bounds the chats of one alert (each is one request inside the alert's
	// one 5 s deadline).
	MaxAlertTelegramChats = 10
)

func loadAlertConfig() AlertConfig {
	return AlertConfig{
		TelegramBotToken: strings.TrimSpace(GetEnv("ALERT_TELEGRAM_BOT_TOKEN", DefaultAlertTelegramBotToken)),
		TelegramChatIDs:  SplitList(GetEnv("ALERT_TELEGRAM_CHAT_IDS", "")),
		TelegramAPIURL:   getEnvNonEmpty("ALERT_TELEGRAM_API_URL", DefaultAlertTelegramAPIURL),
	}
}

// BackupAlertsMode is BACKUP_ALERTS: what the backups module's status checker does with a backup
// that has gone bad.
type BackupAlertsMode string

// The backup alert modes. Unset is refused at start in a production-like environment (with the
// backups module present); a dev-like environment reads it as log-only.
const (
	BackupAlertsUnset    BackupAlertsMode = ""
	BackupAlertsTelegram BackupAlertsMode = "telegram"
	BackupAlertsLogOnly  BackupAlertsMode = "log-only"
	BackupAlertsOff      BackupAlertsMode = "off"
)

// BackupConfig holds the in-app settings of the backups module: the status checker of the api
// process (internal/modules/backups). The dump and the off-server copy are set up in the server
// compose file and env/backup.env, never here.
type BackupConfig struct {
	// Alerts (BACKUP_ALERTS) is telegram, log-only or off.
	Alerts BackupAlertsMode
	// StatusDir (BACKUP_STATUS_DIR) is the read-only mount of the backup's status folder.
	StatusDir string
	// StaleHours (BACKUP_ALERT_STALE_HOURS): a kind whose newest good run is this old has no good
	// backup.
	StaleHours int
	// RepeatHours (BACKUP_ALERT_REPEAT_HOURS): at most one alert per kind per this many hours
	// while the problem lasts.
	RepeatHours int
}

// The backup checker's defaults and bounds.
const (
	// DefaultBackupStatusDir is where docker/docker-compose.yml mounts the status folder in the api
	// container.
	DefaultBackupStatusDir        = "/backups-status"
	DefaultBackupAlertStaleHours  = 26
	DefaultBackupAlertRepeatHours = 6
	MaxBackupAlertHours           = 168
)

func loadBackupConfig() BackupConfig {
	return BackupConfig{
		Alerts:      BackupAlertsMode(strings.ToLower(strings.TrimSpace(GetEnv("BACKUP_ALERTS", "")))),
		StatusDir:   getEnvNonEmpty("BACKUP_STATUS_DIR", DefaultBackupStatusDir),
		StaleHours:  getEnvAsStrictInt("BACKUP_ALERT_STALE_HOURS", DefaultBackupAlertStaleHours),
		RepeatHours: getEnvAsStrictInt("BACKUP_ALERT_REPEAT_HOURS", DefaultBackupAlertRepeatHours),
	}
}

// alertTokenPattern is the shape of a Telegram bot token (<bot id>:<secret>).
var alertTokenPattern = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{20,128}$`)

// alertChatIDPattern is a Telegram chat id: an integer, negative for groups and channels.
var alertChatIDPattern = regexp.MustCompile(`^-?[0-9]{1,20}$`)

// ValidateAlerts checks the alert outlets, everywhere, by shape (and https in a production-like
// environment: the token travels in the URL): an empty token or an empty chat list turns Telegram off
// (one start line), which is allowed. Messages name variables, never values.
func (c *Config) ValidateAlerts() error {
	a := c.Alert
	var problems []string
	if a.TelegramBotToken != "" && !alertTokenPattern.MatchString(a.TelegramBotToken) {
		problems = append(problems, "ALERT_TELEGRAM_BOT_TOKEN must look like a Telegram bot token (<digits>:<secret>)")
	}
	if len(a.TelegramChatIDs) > MaxAlertTelegramChats {
		problems = append(problems, fmt.Sprintf("ALERT_TELEGRAM_CHAT_IDS must list at most %d chat ids", MaxAlertTelegramChats))
	}
	seen := map[string]bool{}
	for _, id := range a.TelegramChatIDs {
		if !alertChatIDPattern.MatchString(id) {
			problems = append(problems, "ALERT_TELEGRAM_CHAT_IDS must be comma-separated integers (a group's id is negative)")
			break
		}
		if seen[id] {
			problems = append(problems, "ALERT_TELEGRAM_CHAT_IDS lists a chat id twice")
			break
		}
		seen[id] = true
	}
	if u, err := url.Parse(a.TelegramAPIURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		problems = append(problems, "ALERT_TELEGRAM_API_URL must be an http or https URL")
	} else if u.Scheme != "https" && IsProductionLike(c.AppEnv) {
		// The bot token is in the URL's path: never in clear text on a server.
		problems = append(problems, "ALERT_TELEGRAM_API_URL must be an https URL in a production-like environment")
	}
	return joinProblems(problems)
}

// ValidateBackups checks the backup checker's settings, everywhere. Whether BACKUP_ALERTS may be
// unset, or telegram without its outlet, is decided where the backups module starts (only when it
// is present): see internal/app/backups_runner.go.
func (c *Config) ValidateBackups() error {
	b := c.Backup
	var problems []string
	switch b.Alerts {
	case BackupAlertsUnset, BackupAlertsTelegram, BackupAlertsLogOnly, BackupAlertsOff:
	default:
		problems = append(problems, "BACKUP_ALERTS must be telegram, log-only or off")
	}
	if !filepath.IsAbs(b.StatusDir) {
		problems = append(problems, "BACKUP_STATUS_DIR must be an absolute path")
	}
	for _, s := range []struct {
		name  string
		value int
	}{{"BACKUP_ALERT_STALE_HOURS", b.StaleHours}, {"BACKUP_ALERT_REPEAT_HOURS", b.RepeatHours}} {
		if s.value < 1 || s.value > MaxBackupAlertHours {
			problems = append(problems, fmt.Sprintf("%s must be an integer from 1 to %d", s.name, MaxBackupAlertHours))
		}
	}
	return joinProblems(problems)
}
