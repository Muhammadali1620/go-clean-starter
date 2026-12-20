package config_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
)

var wsVars = []string{"WS_ENABLED", "WS_ORIGIN_PATTERNS", "WS_MAX_MESSAGE_BYTES", "WS_PING_INTERVAL_SECONDS",
	"WS_READ_TIMEOUT_SECONDS", "WS_WRITE_TIMEOUT_SECONDS", "WS_SEND_QUEUE", "WS_MAX_CONNECTIONS_PER_USER",
	"WS_SESSION_RECHECK_SECONDS"}

// The WebSocket module is OFF by default, with the documented limits.
func TestWSConfig_Defaults(t *testing.T) {
	for _, k := range wsVars {
		t.Setenv(k, "")
	}
	cfg := config.FromEnv()
	assert.Equal(t, config.WSConfig{
		MaxMessageBytes: 64 << 10, PingIntervalSeconds: 25, ReadTimeoutSeconds: 60, WriteTimeoutSeconds: 10,
		SendQueue: 64, MaxConnectionsPerUser: 5, SessionRecheckSeconds: 60,
	}, cfg.WS)
	require.NoError(t, cfg.ValidateWS())

	t.Setenv("WS_ENABLED", "true")
	t.Setenv("WS_ORIGIN_PATTERNS", " app.example.com, *.example.com ,,")
	cfg = config.FromEnv()
	assert.True(t, cfg.WS.Enabled)
	assert.Equal(t, []string{"app.example.com", "*.example.com"}, cfg.WS.OriginPatterns)
	require.NoError(t, cfg.ValidateWS())
}

// Every limit is bounded, everywhere; the message names the variable, never the value.
func TestWSConfig_Bounds(t *testing.T) {
	for _, c := range []struct{ name, value string }{
		{"WS_MAX_MESSAGE_BYTES", "1023"}, {"WS_MAX_MESSAGE_BYTES", "1048577"}, {"WS_MAX_MESSAGE_BYTES", "64k"},
		{"WS_PING_INTERVAL_SECONDS", "0"}, {"WS_PING_INTERVAL_SECONDS", "301"},
		{"WS_READ_TIMEOUT_SECONDS", "25"}, {"WS_READ_TIMEOUT_SECONDS", "35"}, {"WS_READ_TIMEOUT_SECONDS", "601"},
		{"WS_WRITE_TIMEOUT_SECONDS", "0"}, {"WS_WRITE_TIMEOUT_SECONDS", "61"},
		{"WS_SEND_QUEUE", "0"}, {"WS_SEND_QUEUE", "4097"},
		{"WS_MAX_CONNECTIONS_PER_USER", "0"}, {"WS_MAX_CONNECTIONS_PER_USER", "101"},
		{"WS_SESSION_RECHECK_SECONDS", "9"}, {"WS_SESSION_RECHECK_SECONDS", "3601"},
		{"WS_ENABLED", "yes"},
	} {
		t.Run(c.name+"="+c.value, func(t *testing.T) {
			for _, k := range wsVars {
				t.Setenv(k, "")
			}
			t.Setenv(c.name, c.value)
			err := config.FromEnv().Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.name)
			assert.NotContains(t, err.Error(), "="+c.value)
		})
	}
}

// Origin patterns: only exact hosts and "*."-prefixed hosts (with an optional scheme and port); a "*"
// next to a host letter or digit is refused (path.Match's "*" crosses dots: "*example.com" also
// matches evilexample.com), and so is a bare "*".
func TestWSConfig_OriginPatterns(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"example.com", "*.example.com", "APP.Example.com", "localhost", "localhost:5173",
		"localhost:*", "https://app.example.com", "http://*.example.com:8080", "10.0.0.1"} {
		assert.True(t, config.ValidWSOriginPattern(ok), ok)
	}
	for _, bad := range []string{"*example.com", "*", "*.com", "app*.example.com", "example.*", "*.*.example.com",
		"ex?mple.com", "[a-z].example.com", "example.com/path", "ftp://example.com", "https://", ":8080",
		"example.com:", "example.com:99999", "-bad.example.com", "a..b", ""} {
		assert.False(t, config.ValidWSOriginPattern(bad), bad)
	}
	cfg := &config.Config{WS: config.WSConfig{
		MaxMessageBytes: config.DefaultWSMaxMessageBytes, PingIntervalSeconds: config.DefaultWSPingIntervalSeconds,
		ReadTimeoutSeconds: config.DefaultWSReadTimeoutSeconds, WriteTimeoutSeconds: config.DefaultWSWriteTimeoutSeconds,
		SendQueue: config.DefaultWSSendQueue, MaxConnectionsPerUser: config.DefaultWSMaxConnectionsPerUser,
		SessionRecheckSeconds: config.DefaultWSSessionRecheckSeconds,
		OriginPatterns:        []string{"*.example.com"},
	}}
	require.NoError(t, cfg.ValidateWS())
	cfg.WS.OriginPatterns = append(cfg.WS.OriginPatterns, "*example.com")
	err := cfg.ValidateWS()
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "WS_ORIGIN_PATTERNS"))
	assert.NotContains(t, err.Error(), "*example.com")
}
