// Package bot is the optional Telegram bot module. It is built only when BOT_TOKEN is set, and
// never calls Telegram while it is built: the bot mode (also in a list or hybrid) and the http mode in
// webhook mode start it.
package bot

import (
	"context"
	"log"
	"strings"
	"sync/atomic"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"new_project/internal/core/config"
)

// Service is the bot client with the whole bot configuration (config.BotConfig): the runner and the
// webhook route read it through the Service.
type Service struct {
	Client *bot.Bot
	cfg    config.BotConfig
}

// NewService builds the bot client without any network call. An empty BOT_TOKEN means no bot
// (nil, nil).
//
// @inject
func NewService(cfg *config.Config) (*Service, error) {
	if !cfg.Bot.Enabled() {
		return nil, nil
	}
	opts := []bot.Option{
		bot.WithSkipGetMe(),
		// Handlers run inside the bot's own workers, so Start / StartWebhook return only after the
		// running handlers finished (the app closes the database after that).
		bot.WithNotAsyncHandlers(),
		bot.WithDefaultHandler(defaultHandler),
		bot.WithMiddlewares(recoveryMiddleware, loggingMiddleware, callbackAnswerMiddleware),
		// Only the error's type: a bot error can quote an update's payload (a user's text, a phone).
		bot.WithErrorsHandler(func(err error) {
			log.Printf("telegram bot error: %T", err)
		}),
	}
	if cfg.Bot.APIURL != "" {
		opts = append(opts, bot.WithServerURL(cfg.Bot.APIURL))
	}
	client, err := bot.New(cfg.Bot.Token, opts...)
	if err != nil {
		return nil, err
	}
	return &Service{Client: client, cfg: cfg.Bot}, nil
}

// WebhookMode reports whether updates come through the webhook route.
func (s *Service) WebhookMode() bool {
	return s.cfg.UpdateMode == config.BotModeWebhook
}

func defaultHandler(ctx context.Context, b *bot.Bot, update *models.Update) {
	if update.Message == nil {
		return
	}
	if _, err := b.SendMessage(ctx, &bot.SendMessageParams{
		ChatID: update.Message.Chat.ID,
		Text:   "Unknown command. Use /start to begin.",
	}); err != nil {
		log.Printf("telegram bot: send failed: %T", err)
	}
}

// recoveryMiddleware is outermost, so a panic anywhere in a handler (logging included) is caught.
func recoveryMiddleware(next bot.HandlerFunc) bot.HandlerFunc {
	return func(ctx context.Context, b *bot.Bot, update *models.Update) {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("telegram bot: handler panic recovered: %v", r)
			}
		}()
		next(ctx, b, update)
	}
}

// loggingMiddleware logs the kind and id of each update, never its text (personal data).
func loggingMiddleware(next bot.HandlerFunc) bot.HandlerFunc {
	return func(ctx context.Context, b *bot.Bot, update *models.Update) {
		switch {
		case update.Message != nil:
			log.Printf("telegram update %d: message", update.ID)
		case update.CallbackQuery != nil:
			log.Printf("telegram update %d: callback", update.ID)
		default:
			log.Printf("telegram update %d", update.ID)
		}
		next(ctx, b, update)
	}
}

// answeredKey marks, in a callback query's context, that its handler answered it already.
type answeredKey struct{}

// callbackAnswerMiddleware answers every callback query after its handler (an unanswered button keeps
// spinning on the user's phone), unless the handler answered it itself through AnswerCallback. The answer
// runs in a defer, so a panicking handler's button is answered too (recoveryMiddleware, outside, then
// catches the panic). A failed answer is logged by type, never dropped.
func callbackAnswerMiddleware(next bot.HandlerFunc) bot.HandlerFunc {
	return func(ctx context.Context, b *bot.Bot, update *models.Update) {
		if update.CallbackQuery == nil {
			next(ctx, b, update)
			return
		}
		answered := &atomic.Bool{}
		defer func() {
			if answered.Load() {
				return
			}
			if _, err := b.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{CallbackQueryID: update.CallbackQuery.ID}); err != nil {
				log.Printf("telegram update %d: answering the callback query failed: %T", update.ID, err)
			}
		}()
		next(context.WithValue(ctx, answeredKey{}, answered), b, update)
	}
}

// AnswerCallback answers a callback query with the handler's own text (a toast, an alert); the middleware
// then answers nothing more for it.
func AnswerCallback(ctx context.Context, b *bot.Bot, params *bot.AnswerCallbackQueryParams) error {
	if answered, ok := ctx.Value(answeredKey{}).(*atomic.Bool); ok {
		answered.Store(true)
	}
	_, err := b.AnswerCallbackQuery(ctx, params)
	return err
}

// IsCommand reports whether text is the command cmd (with or without a bot mention).
func IsCommand(text, cmd string) bool {
	first := strings.Fields(text)
	if len(first) == 0 {
		return false
	}
	return strings.SplitN(first[0], "@", 2)[0] == cmd
}
