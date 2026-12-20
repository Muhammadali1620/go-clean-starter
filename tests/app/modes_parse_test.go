package app_test

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/app"
	"new_project/internal/core/config"
	"new_project/tests/internal/testutil"
)

// The -mode value: one mode, a comma list of serving modes, all, or hybrid (exactly http,bot). Several
// modes run in one process on a developer's computer only.

// oneShotModes are the registered one-shot commands of this tree (none once the access module is gone).
func oneShotModes() []app.Mode {
	var out []app.Mode
	for _, m := range app.Modes() {
		if m.OneShot() {
			out = append(out, m)
		}
	}
	return out
}

// unreachableConfig is a dev-like config whose database port nothing listens on: a refusal must come
// before anything is opened.
func unreachableConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := testutil.LoadTestConfig()
	require.NoError(t, err)
	cfg.Database.Port = "1"
	return cfg
}

func TestParseModes_OneListAllAndHybrid(t *testing.T) {
	t.Parallel()
	sel, err := app.ParseModes("http")
	require.NoError(t, err)
	assert.Equal(t, []app.Mode{app.ModeHTTP}, sel.Modes)
	assert.False(t, sel.List)
	assert.False(t, sel.All)

	// Any order; started task-worker first and http last (the reverse of the stop order).
	sel, err = app.ParseModes("scheduler,http,task-worker")
	require.NoError(t, err)
	assert.Equal(t, []app.Mode{app.ModeTaskWorker, app.ModeScheduler, app.ModeHTTP}, sel.Modes)
	assert.True(t, sel.List)
	assert.False(t, sel.All)
	assert.Equal(t, "scheduler,http,task-worker", sel.Value)

	sel, err = app.ParseModes("all")
	require.NoError(t, err)
	assert.ElementsMatch(t, app.ServingModes(), sel.Modes)
	assert.True(t, sel.List)
	assert.True(t, sel.All)

	sel, err = app.ParseModes("hybrid")
	require.NoError(t, err)
	assert.Equal(t, []app.Mode{app.ModeBot, app.ModeHTTP}, sel.Modes, "hybrid is exactly http,bot")
	assert.False(t, sel.List, "hybrid is not a list: servers may run it")
	assert.False(t, sel.All)

	for _, m := range oneShotModes() {
		sel, err = app.ParseModes(string(m))
		require.NoError(t, err)
		assert.Equal(t, []app.Mode{m}, sel.Modes)
		assert.False(t, sel.List)
	}
}

func TestParseModes_RefusalsNameTheItem(t *testing.T) {
	t.Parallel()
	cases := []struct{ value, want string }{
		{"http,http", "names http twice"},
		{"task-worker,http,task-worker", "names task-worker twice"},
		{"", "has an empty item"},
		{"http,", "has an empty item"},
		{",http", "has an empty item"},
		{"http,,bot", "has an empty item"},
		{"nope", `unknown run mode "nope"`},
		{"http,nope", `unknown run mode "nope"`},
		{"HTTP", `unknown run mode "HTTP"`},
		{" http", `unknown run mode " http"`},
		{"all,http", "all stands alone"},
		{"http,all", "all stands alone"},
		{"hybrid,task-worker", "hybrid is http,bot: use http,bot"},
		{"http,hybrid", "hybrid is http,bot"},
	}
	for _, m := range oneShotModes() {
		cases = append(cases, struct{ value, want string }{"http," + string(m), string(m) + " is a one-shot command: run it alone"})
	}
	for _, c := range cases {
		_, err := app.ParseModes(c.value)
		if assert.Error(t, err, "%q is refused", c.value) {
			assert.Contains(t, err.Error(), c.want, "%q", c.value)
		}
	}
}

// all is every serving mode of this tree: never a one-shot command, never an alias.
func TestParseModes_AllIsEveryServingMode(t *testing.T) {
	t.Parallel()
	sel, err := app.ParseModes("all")
	require.NoError(t, err)
	assert.ElementsMatch(t, app.ServingModes(), sel.Modes)
	for _, m := range app.Modes() {
		one, err := app.ParseModes(string(m))
		require.NoError(t, err)
		alias := !slices.Equal(one.Modes, []app.Mode{m})
		switch {
		case m.OneShot():
			assert.NotContains(t, sel.Modes, m, "a one-shot command is never in all")
		case alias:
			assert.NotContains(t, sel.Modes, m, "an alias is never in all (its modes are)")
		default:
			assert.Contains(t, sel.Modes, m, "every serving mode is in all")
		}
	}
	for _, m := range sel.Modes {
		assert.False(t, m.OneShot(), "%s", m)
	}
}

// Several modes are local only: a production-like APP_ENV (unset, production, a typo) refuses a list and
// all, naming APP_ENV, before anything is opened; hybrid (one alias) is not a list.
func TestNew_ListRefusedInProductionLike(t *testing.T) {
	t.Parallel()
	for _, env := range []config.AppEnv{"", config.EnvProduction, "prodution"} {
		for _, value := range []string{"all", "http,task-worker", "bot,http"} {
			cfg := unreachableConfig(t)
			cfg.AppEnv = env
			a, err := app.New(context.Background(), cfg, mustParse(t, value), app.Options{})
			require.Error(t, err, "%q in APP_ENV=%q", value, env)
			assert.Nil(t, a)
			assert.Contains(t, err.Error(), "APP_ENV is production-like", "%q in APP_ENV=%q", value, env)
			assert.Contains(t, err.Error(), "local development only")
		}
		cfg := unreachableConfig(t)
		cfg.AppEnv = env
		_, err := app.New(context.Background(), cfg, mustParse(t, string(app.ModeHybrid)), app.Options{})
		require.Error(t, err, "the production checks or the database refuse it here")
		assert.NotContains(t, err.Error(), "local development only", "hybrid is one mode for the rule")
	}
}

// Every listed mode's check runs before anything is opened (the database port is closed).
func TestNew_EveryListedCheckRunsBeforeOpening(t *testing.T) {
	t.Parallel()
	cases := []struct {
		value  string
		adjust func(cfg *config.Config)
		want   string
	}{
		{"http,task-worker", nil, "REDIS_HOST"},
		{"http,scheduler", nil, "REDIS_HOST"},
		{"http,bot", nil, "BOT_TOKEN"},
		{"http,bot", webhookBot, "BOT_UPDATE_MODE is webhook"},
		{"http,task-worker", func(cfg *config.Config) { cfg.JWT.AccessExpiryMinutes = 1 }, "JWT_ACCESS_EXPIRY_MINUTES"},
	}
	for _, c := range cases {
		cfg := unreachableConfig(t)
		if c.adjust != nil {
			c.adjust(cfg)
		}
		_, err := app.New(context.Background(), cfg, mustParse(t, c.value), app.Options{})
		require.Error(t, err, c.value)
		assert.Contains(t, err.Error(), c.want, c.value)
		assert.NotContains(t, err.Error(), "database:", "%s: refused before connecting", c.value)
	}
}

// webhookBot is a valid bot configuration in webhook mode.
func webhookBot(cfg *config.Config) {
	cfg.Bot = config.BotConfig{Token: "123:test", UpdateMode: config.BotModeWebhook,
		WebhookURL: "https://bot.example.com/api/v1/tg/webhook", WebhookSecretToken: "0123456789abcdef"}
}

// hybrid is exactly http,bot: the bot's check refuses it without a token and in webhook mode.
func TestModes_HybridIsHTTPAndBot(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []app.Mode{app.ModeBot, app.ModeHTTP}, mustParse(t, "hybrid").Modes)
	_, err := app.New(context.Background(), unreachableConfig(t), mustParse(t, "hybrid"), app.Options{})
	require.ErrorContains(t, err, "the bot mode needs BOT_TOKEN")
	cfg := unreachableConfig(t)
	webhookBot(cfg)
	_, err = app.New(context.Background(), cfg, mustParse(t, "hybrid"), app.Options{})
	require.ErrorContains(t, err, "run -mode=http, which serves the webhook")
}

// all starts what can run here: a mode whose own check refuses is skipped, with its reason.
func TestNew_AllSkipsAModeWhoseCheckRefuses(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	cfg := *tdb.Config // no Redis, no bot token
	a, err := app.New(context.Background(), &cfg, mustParse(t, "all"), app.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, a.Close()) })
	assert.Equal(t, []app.Mode{app.ModeHTTP}, a.Modes)
	reasons := map[app.Mode]string{}
	for _, s := range a.Skipped {
		reasons[s.Mode] = s.Reason
	}
	assert.Contains(t, reasons[app.ModeBot], "BOT_TOKEN")
	assert.Contains(t, reasons[app.ModeTaskWorker], "REDIS_HOST")
	assert.Contains(t, reasons[app.ModeScheduler], "REDIS_HOST")
	assert.Len(t, reasons, 3)

	// A bot in webhook mode is served by http: the bot mode is skipped, http runs.
	cfg2 := *tdb.Config
	webhookBot(&cfg2)
	b, err := app.New(context.Background(), &cfg2, mustParse(t, "all"), app.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	assert.Equal(t, []app.Mode{app.ModeHTTP}, b.Modes)
	found := false
	for _, s := range b.Skipped {
		if s.Mode == app.ModeBot {
			found = true
			assert.Contains(t, s.Reason, "webhook")
		}
	}
	assert.True(t, found, "the bot is skipped in webhook mode")
}

// A mode the value names (alone, in a list, through hybrid) is never skipped: it is refused.
func TestNew_NamedModeIsNeverSkipped(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ value, want string }{
		{"bot", "BOT_TOKEN"},
		{"http,bot", "BOT_TOKEN"},
		{"hybrid", "BOT_TOKEN"},
		{"task-worker", "REDIS_HOST"},
		{"http,task-worker", "REDIS_HOST"},
		{"scheduler,http", "REDIS_HOST"},
	} {
		a, err := app.New(context.Background(), unreachableConfig(t), mustParse(t, c.value), app.Options{})
		require.Error(t, err, c.value)
		assert.Nil(t, a)
		assert.Contains(t, err.Error(), c.want, c.value)
	}
}

// all never skips past an invalid configuration: Validate still refuses it.
func TestNew_AllStillRefusesAnInvalidConfig(t *testing.T) {
	t.Parallel()
	cfg := unreachableConfig(t)
	cfg.JWT.AccessExpiryMinutes = 1
	_, err := app.New(context.Background(), cfg, mustParse(t, "all"), app.Options{})
	require.ErrorContains(t, err, "JWT_ACCESS_EXPIRY_MINUTES")
	assert.NotContains(t, err.Error(), "database:")
}
