package bot_test

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	tgbot "github.com/go-telegram/bot"
	tgmodels "github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/bot"
	"new_project/internal/core/config"
)

// fakeTelegram records the Bot API calls (method and body) and answers every one with ok.
type fakeTelegram struct {
	mu    sync.Mutex
	calls []string
	ids   []string
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	id := ""
	if err := r.ParseMultipartForm(1 << 20); err == nil { // the client sends every call as a multipart form
		id = r.FormValue("callback_query_id")
	}
	f.mu.Lock()
	f.calls = append(f.calls, method)
	f.ids = append(f.ids, id)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
}

func (f *fakeTelegram) answered() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for i, c := range f.calls {
		if c == "answerCallbackQuery" {
			out = append(out, f.ids[i])
		}
	}
	return out
}

func newBot(t *testing.T) (*bot.Service, *fakeTelegram) {
	t.Helper()
	fake := &fakeTelegram{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	s, err := bot.NewService(&config.Config{Bot: config.BotConfig{Token: "1:test", APIURL: srv.URL, UpdateMode: config.BotModePolling}})
	require.NoError(t, err)
	require.NotNil(t, s)
	return s, fake
}

func callback(id, data string) *tgmodels.Update {
	return &tgmodels.Update{ID: 7, CallbackQuery: &tgmodels.CallbackQuery{ID: id, Data: data}}
}

// Every callback query is answered once: by the middleware when no handler answered it (no handler at
// all, a handler that forgot, a handler that panicked), never twice when the handler answered it itself
// through bot.AnswerCallback. A message update calls no answer.
func TestBot_EveryCallbackQueryIsAnsweredOnce(t *testing.T) {
	t.Parallel()
	s, fake := newBot(t)
	s.Client.RegisterHandler(tgbot.HandlerTypeCallbackQueryData, "forgot", tgbot.MatchTypePrefix,
		func(context.Context, *tgbot.Bot, *tgmodels.Update) {})
	s.Client.RegisterHandler(tgbot.HandlerTypeCallbackQueryData, "own", tgbot.MatchTypePrefix,
		func(ctx context.Context, b *tgbot.Bot, u *tgmodels.Update) {
			if err := bot.AnswerCallback(ctx, b, &tgbot.AnswerCallbackQueryParams{CallbackQueryID: u.CallbackQuery.ID, Text: "done"}); err != nil {
				panic(err)
			}
		})
	s.Client.RegisterHandler(tgbot.HandlerTypeCallbackQueryData, "boom", tgbot.MatchTypePrefix,
		func(context.Context, *tgbot.Bot, *tgmodels.Update) { panic("handler bug") })

	ctx := context.Background()
	s.Client.ProcessUpdate(ctx, callback("cq-none", "unknown"))
	s.Client.ProcessUpdate(ctx, callback("cq-forgot", "forgot"))
	s.Client.ProcessUpdate(ctx, callback("cq-own", "own"))
	s.Client.ProcessUpdate(ctx, callback("cq-boom", "boom"))
	s.Client.ProcessUpdate(ctx, &tgmodels.Update{ID: 8})

	assert.Equal(t, []string{"cq-none", "cq-forgot", "cq-own", "cq-boom"}, fake.answered())
}

// The bot's error log line names the error's type only, never its text (a bot error can quote a
// payload). Not parallel: it owns the log output.
func TestBot_ErrorsHandlerNeverQuotesAPayload(t *testing.T) {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: message text +998901234567 secret-payload"}`))
	}))
	t.Cleanup(srv.Close)
	s, err := bot.NewService(&config.Config{Bot: config.BotConfig{Token: "1:test", APIURL: srv.URL, UpdateMode: config.BotModePolling}})
	require.NoError(t, err)
	s.Client.ProcessUpdate(context.Background(), callback("cq-1", "x"))
	out := buf.String()
	assert.Contains(t, out, "answering the callback query failed: ")
	assert.NotContains(t, out, "secret-payload")
	assert.NotContains(t, out, "998901234567")
}
