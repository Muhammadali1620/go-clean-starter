package app

import (
	"context"
	"errors"
	"log"

	"github.com/go-telegram/bot"

	"new_project/internal/core/config"
)

// The bot module's part of the app: the handler registration, the bot mode, the hybrid mode and
// the webhook processor of the http mode. Remove this file with the bot module.
func init() {
	registerMode(ModeBot, runner{run: runBot, check: requireBot})
	registerMode(ModeHybrid, runner{run: runHybrid})
	readyHooks = append(readyHooks, registerBotHandlers)
	httpBackground = append(httpBackground, runBotWebhook)
}

func requireBot(cfg *config.Config) error {
	if !cfg.Bot.Enabled() {
		return errors.New("the bot mode needs BOT_TOKEN")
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
func runBot(ctx context.Context, a *App) error {
	return a.Container.BotService.RunPolling(ctx, func() { a.ready("") })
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

// runHybrid serves the API and, in polling mode, polls the bot in the same process.
func runHybrid(ctx context.Context, a *App) error {
	s := a.Container.BotService
	if s == nil || s.WebhookMode() {
		if s == nil {
			log.Println("hybrid mode without BOT_TOKEN: HTTP only")
		}
		return runHTTP(ctx, a)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	botErr := make(chan error, 1)
	go func() {
		err := s.RunPolling(ctx, nil)
		if err != nil {
			cancel() // a dead bot stops the process instead of leaving it half alive
		}
		botErr <- err
	}()
	httpErr := runHTTP(ctx, a)
	cancel()
	return errors.Join(httpErr, <-botErr)
}
