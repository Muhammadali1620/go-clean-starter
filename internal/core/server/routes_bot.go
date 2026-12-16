package server

import (
	"github.com/labstack/echo/v4"

	"new_project/internal/bot"
	"new_project/internal/core/container"
)

// The bot module's routes: the webhook (webhook mode only), exempt from the global rate limiter
// (Telegram retries from a few addresses; the exact path, and only in webhook mode). Remove this file with the bot module.
func init() {
	exemptPaths = append(exemptPaths, func(c *container.Container) []string {
		if c.BotService != nil && c.BotService.WebhookMode() {
			return []string{APIPrefix + bot.WebhookPath}
		}
		return nil
	})
	registerRoutes(func(_ *echo.Echo, api *echo.Group, c *container.Container) {
		if c.BotService != nil && c.BotService.WebhookMode() {
			api.POST(bot.WebhookPath, c.BotService.WebhookHandler())
		}
	})
}
