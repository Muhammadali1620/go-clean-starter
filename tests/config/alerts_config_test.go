package config_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
)

// The alert outlets (ALERT_TELEGRAM_*) and the backup checker's settings (BACKUP_*): defaults, strict shapes,
// messages that name variables and never values. Whether BACKUP_ALERTS may be unset is decided where the
// backups module starts (tests/backups).

const goodToken = "123456789:AAbcdefghijklmnopqrstuvwxyz012345"

// TestAlertConfig_DefaultsAndValidation: Telegram is off by default; a token or chat ids alone stay off; every
// malformed value is named by its variable.
func TestAlertConfig_DefaultsAndValidation(t *testing.T) {
	for _, k := range []string{"ALERT_TELEGRAM_BOT_TOKEN", "ALERT_TELEGRAM_CHAT_IDS", "ALERT_TELEGRAM_API_URL"} {
		t.Setenv(k, "")
	}
	cfg := config.FromEnv()
	assert.Equal(t, config.DefaultAlertTelegramBotToken, cfg.Alert.TelegramBotToken)
	assert.Empty(t, cfg.Alert.TelegramChatIDs)
	assert.Equal(t, config.DefaultAlertTelegramAPIURL, cfg.Alert.TelegramAPIURL)
	assert.False(t, cfg.Alert.TelegramEnabled())
	require.NoError(t, cfg.ValidateAlerts())

	t.Setenv("ALERT_TELEGRAM_BOT_TOKEN", " "+goodToken+" ")
	t.Setenv("ALERT_TELEGRAM_CHAT_IDS", " -1001234, 42 ,,")
	cfg = config.FromEnv()
	assert.Equal(t, goodToken, cfg.Alert.TelegramBotToken)
	assert.Equal(t, []string{"-1001234", "42"}, cfg.Alert.TelegramChatIDs)
	assert.True(t, cfg.Alert.TelegramEnabled())
	require.NoError(t, cfg.ValidateAlerts())
	assert.False(t, config.AlertConfig{TelegramBotToken: goodToken}.TelegramEnabled(), "a token without chats is off")
	assert.False(t, config.AlertConfig{TelegramChatIDs: []string{"1"}}.TelegramEnabled(), "chats without a token are off")

	tooMany := make([]string, config.MaxAlertTelegramChats+1)
	for i := range tooMany {
		tooMany[i] = "-100" + strings.Repeat("1", i+1)
	}
	for _, c := range []struct {
		name, value, msg string
	}{
		{"ALERT_TELEGRAM_BOT_TOKEN", "not-a-token-secretvalue", "ALERT_TELEGRAM_BOT_TOKEN must look like a Telegram bot token"},
		{"ALERT_TELEGRAM_BOT_TOKEN", "123:short", "ALERT_TELEGRAM_BOT_TOKEN must look like a Telegram bot token"},
		{"ALERT_TELEGRAM_CHAT_IDS", "@channelname", "ALERT_TELEGRAM_CHAT_IDS must be comma-separated integers"},
		{"ALERT_TELEGRAM_CHAT_IDS", "12;34", "ALERT_TELEGRAM_CHAT_IDS must be comma-separated integers"},
		{"ALERT_TELEGRAM_CHAT_IDS", "-1001,-1001", "ALERT_TELEGRAM_CHAT_IDS lists a chat id twice"},
		{"ALERT_TELEGRAM_CHAT_IDS", strings.Join(tooMany, ","), "ALERT_TELEGRAM_CHAT_IDS must list at most 10 chat ids"},
		{"ALERT_TELEGRAM_API_URL", "api.telegram.org", "ALERT_TELEGRAM_API_URL must be an http or https URL"},
		{"ALERT_TELEGRAM_API_URL", "ftp://x", "ALERT_TELEGRAM_API_URL must be an http or https URL"},
	} {
		t.Setenv("APP_ENV", "development")
		t.Setenv("ALERT_TELEGRAM_BOT_TOKEN", goodToken)
		t.Setenv("ALERT_TELEGRAM_CHAT_IDS", "1")
		t.Setenv("ALERT_TELEGRAM_API_URL", "")
		t.Setenv(c.name, c.value)
		err := config.FromEnv().Validate()
		require.Error(t, err, "%s=%s", c.name, c.value)
		assert.Contains(t, err.Error(), c.msg)
		assert.NotContains(t, err.Error(), c.value, "never the value")
	}
}

// TestBackupConfig_DefaultsAndValidation: the checker's defaults (26 h stale, 6 h repeat, the compose mount),
// BACKUP_ALERTS read case-insensitively, and every malformed value named, in every environment.
func TestBackupConfig_DefaultsAndValidation(t *testing.T) {
	for _, k := range []string{"BACKUP_ALERTS", "BACKUP_STATUS_DIR", "BACKUP_ALERT_STALE_HOURS", "BACKUP_ALERT_REPEAT_HOURS"} {
		t.Setenv(k, "")
	}
	cfg := config.FromEnv()
	assert.Equal(t, config.BackupConfig{Alerts: config.BackupAlertsUnset, StatusDir: config.DefaultBackupStatusDir,
		StaleHours: 26, RepeatHours: 6}, cfg.Backup)
	require.NoError(t, cfg.ValidateBackups())
	for in, want := range map[string]config.BackupAlertsMode{
		"telegram": config.BackupAlertsTelegram, " Log-Only ": config.BackupAlertsLogOnly, "OFF": config.BackupAlertsOff,
	} {
		t.Setenv("BACKUP_ALERTS", in)
		cfg = config.FromEnv()
		assert.Equal(t, want, cfg.Backup.Alerts, in)
		require.NoError(t, cfg.ValidateBackups(), in)
	}
	for _, c := range []struct {
		name, value, msg string
	}{
		{"BACKUP_ALERTS", "email", "BACKUP_ALERTS must be telegram, log-only or off"},
		{"BACKUP_ALERTS", "logonly", "BACKUP_ALERTS must be telegram, log-only or off"},
		{"BACKUP_STATUS_DIR", "backups-status", "BACKUP_STATUS_DIR must be an absolute path"},
		{"BACKUP_ALERT_STALE_HOURS", "0", "BACKUP_ALERT_STALE_HOURS must be an integer from 1 to 168"},
		{"BACKUP_ALERT_STALE_HOURS", "169", "BACKUP_ALERT_STALE_HOURS must be an integer from 1 to 168"},
		{"BACKUP_ALERT_STALE_HOURS", "26h", "BACKUP_ALERT_STALE_HOURS must be an integer from 1 to 168"},
		{"BACKUP_ALERT_REPEAT_HOURS", "-6", "BACKUP_ALERT_REPEAT_HOURS must be an integer from 1 to 168"},
		{"BACKUP_ALERT_REPEAT_HOURS", "six", "BACKUP_ALERT_REPEAT_HOURS must be an integer from 1 to 168"},
	} {
		for _, k := range []string{"BACKUP_ALERTS", "BACKUP_STATUS_DIR", "BACKUP_ALERT_STALE_HOURS", "BACKUP_ALERT_REPEAT_HOURS"} {
			t.Setenv(k, "")
		}
		for _, env := range []string{"development", "production"} {
			t.Setenv("APP_ENV", env)
			t.Setenv(c.name, c.value)
			err := config.FromEnv().ValidateBackups()
			require.Error(t, err, "%s=%s in %s", c.name, c.value, env)
			assert.Contains(t, err.Error(), c.msg)
		}
	}
	// The bounds themselves pass.
	t.Setenv("BACKUP_ALERTS", "")
	t.Setenv("BACKUP_STATUS_DIR", "/srv/status")
	t.Setenv("BACKUP_ALERT_STALE_HOURS", "1")
	t.Setenv("BACKUP_ALERT_REPEAT_HOURS", "168")
	require.NoError(t, config.FromEnv().ValidateBackups())
}

// TestAlertConfig_HTTPSInProduction: the bot token travels in the Bot API URL's path, so a production-like
// environment refuses a plain http URL (a local Bot API server in development may use http).
func TestAlertConfig_HTTPSInProduction(t *testing.T) {
	t.Setenv("ALERT_TELEGRAM_BOT_TOKEN", goodToken)
	t.Setenv("ALERT_TELEGRAM_CHAT_IDS", "1")
	t.Setenv("ALERT_TELEGRAM_API_URL", "http://bot-api.internal:8081")
	t.Setenv("APP_ENV", "development")
	require.NoError(t, config.FromEnv().ValidateAlerts())
	for _, env := range []string{"production", "staging", ""} {
		t.Setenv("APP_ENV", env)
		err := config.FromEnv().ValidateAlerts()
		require.Error(t, err, env)
		assert.Contains(t, err.Error(), "ALERT_TELEGRAM_API_URL must be an https URL in a production-like environment")
		assert.NotContains(t, err.Error(), "bot-api.internal")
	}
	t.Setenv("ALERT_TELEGRAM_API_URL", "https://bot-api.internal")
	require.NoError(t, config.FromEnv().ValidateAlerts())
}
