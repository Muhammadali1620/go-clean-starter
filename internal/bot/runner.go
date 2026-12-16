package bot

import (
	"context"
	"crypto/subtle"
	"errors"
	"log"
	"net/http"

	"github.com/go-telegram/bot"
	"github.com/labstack/echo/v4"
)

// WebhookPath is the webhook route, relative to /api/v1.
const WebhookPath = "/tg/webhook"

// headerSecretToken is the header Telegram sends the webhook secret in.
const headerSecretToken = "X-Telegram-Bot-Api-Secret-Token"

// RunPolling removes any webhook and receives updates by long polling until ctx ends; onStart
// (may be nil) is called once polling begins. A call cut short by the end of ctx is a clean stop.
func (s *Service) RunPolling(ctx context.Context, onStart func()) error {
	if s.WebhookMode() {
		return errors.New("BOT_UPDATE_MODE is webhook: run the http or hybrid mode, which serve the webhook")
	}
	if _, err := s.Client.DeleteWebhook(ctx, &bot.DeleteWebhookParams{DropPendingUpdates: false}); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	log.Println("telegram bot: long polling started")
	if onStart != nil {
		onStart()
	}
	s.Client.Start(ctx)
	return nil
}

// RunWebhook registers the webhook with Telegram and processes the updates the webhook route
// receives until ctx ends.
func (s *Service) RunWebhook(ctx context.Context) error {
	ok, err := s.Client.SetWebhook(ctx, &bot.SetWebhookParams{
		URL:         s.cfg.WebhookURL,
		SecretToken: s.cfg.WebhookSecretToken,
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	if !ok {
		return errors.New("telegram refused the webhook registration")
	}
	log.Println("telegram bot: webhook registered")
	s.Client.StartWebhook(ctx)
	return nil
}

// WebhookHandler checks the secret token (constant time; a wrong one is 401) and hands the
// update to the bot. Configuration validation guarantees a secret in webhook mode.
func (s *Service) WebhookHandler() echo.HandlerFunc {
	handler := s.Client.WebhookHandler()
	return func(c echo.Context) error {
		got := c.Request().Header.Get(headerSecretToken)
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.WebhookSecretToken)) != 1 {
			return c.NoContent(http.StatusUnauthorized)
		}
		handler.ServeHTTP(c.Response().Writer, c.Request())
		return nil
	}
}
