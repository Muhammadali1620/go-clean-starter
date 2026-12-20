package app

import (
	"context"
	"errors"
	"time"

	"github.com/go-telegram/bot"

	"new_project/internal/core/config"
)

// botStopTimeout bounds the end of long polling once the context ends.
const botStopTimeout = 10 * time.Second

// The bot module's part of the app: the handler registration, the bot mode, the hybrid alias (exactly
// http,bot) and the webhook processor of the http mode. Remove this file with the bot module.
func init() {
	registerMode(ModeBot, runner{run: runBot, check: requireBot, stopRank: 2, stopBound: botStopTimeout})
	registerAlias(ModeHybrid, ModeHTTP, ModeBot)
	readyHooks = append(readyHooks, registerBotHandlers)
	httpBackground = append(httpBackground, runBotWebhook)
}

// requireBot refuses the bot mode without a token, and in webhook mode (the http mode serves the
// webhook; the bot mode polls).
func requireBot(cfg *config.Config) error {
	if !cfg.Bot.Enabled() {
		return errors.New("the bot mode needs BOT_TOKEN")
	}
	if cfg.Bot.UpdateMode == config.BotModeWebhook {
		return errors.New("the bot mode polls, and BOT_UPDATE_MODE is webhook: run -mode=http, which serves the webhook")
	}
	return nil
}

// registerBotHandlers binds the bot handlers to their commands.
func registerBotHandlers(a *App) error {
	s := a.Container.BotService
	if s == nil {
		return nil
	}
	h := a.Container.BotHandlers
	s.Client.RegisterHandler(bot.HandlerTypeMessageText, "/start", bot.MatchTypeCommandStartOnly, h.StartHandler.Handle)
	return nil
}

// runBot receives updates by long polling until ctx ends.
func runBot(ctx context.Context, a *App, ready func(addr string)) error {
	return a.Container.BotService.RunPolling(ctx, func() { ready("") })
}

// runBotWebhook processes webhook updates beside the HTTP server (webhook mode only).
func runBotWebhook(ctx context.Context, a *App) error {
	s := a.Container.BotService
	if s == nil || !s.WebhookMode() {
		<-ctx.Done()
		return nil
	}
	return s.RunWebhook(ctx)
}
