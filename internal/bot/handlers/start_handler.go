// Package handlers holds the Telegram bot handlers. Each is a struct with an @inject constructor;
// internal/app/bot_routes.go registers them on the bot.
package handlers

import (
	"context"
	"html"
	"log"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// StartHandler answers /start.
type StartHandler struct{}

// NewStartHandler returns the /start handler.
//
// @inject
func NewStartHandler() *StartHandler {
	return &StartHandler{}
}

// Handle greets the sender. A message without a sender (a channel post) is ignored.
func (h *StartHandler) Handle(ctx context.Context, b *bot.Bot, update *models.Update) {
	if update.Message == nil || update.Message.From == nil {
		return
	}
	text := "Hello, <b>" + html.EscapeString(update.Message.From.FirstName) + "</b>!\nWelcome to the bot."
	if _, err := b.SendMessage(ctx, &bot.SendMessageParams{
		ChatID:    update.Message.Chat.ID,
		Text:      text,
		ParseMode: models.ParseModeHTML,
	}); err != nil {
		log.Printf("telegram bot: /start answer failed: %v", err)
	}
}
