// Package alert is the alert module: one small way to tell the people who run the server that
// something is wrong, without ever getting in the way of the work that found it.
//
//   - Send(ctx, kind, text) always writes one ERROR log line, and with ALERT_TELEGRAM_BOT_TOKEN and
//     ALERT_TELEGRAM_CHAT_IDS also sends the text to every chat: one HTTPS sendMessage per chat,
//     all within ONE deadline of SendTimeout per Send, on a context of its own, never retried. A
//     failure, an unreachable Telegram, a bad token or a panic never stops or crashes anything and
//     is never returned; "Telegram send failed" is logged at most once per hour.
//   - ServerError (errors.go) is the error handler's one call for a 5xx: bounded, deduplicated and
//     sent in the background, so the request never waits.
//
// Texts carry no personal data: a route pattern, a status, an error code, masked error text, a
// backup kind and age. The bot token is never logged (it is part of the Bot API URL, so an HTTP
// error is logged by its class only).
//
// The app installs one Alerter per process (internal/app/alert_runner.go). Removing the module
// deletes this folder, its hook files and its block in the error handler (MODULARITY.md).
package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"new_project/internal/core/clock"
	"new_project/internal/core/config"
)

// Kind is what an alert is about.
type Kind string

// The alert kinds.
const (
	KindServerError Kind = "server-error"
	KindBackup      Kind = "backup"
)

const (
	// SendTimeout is the one deadline of a Send: every chat of the alert shares it.
	SendTimeout = 5 * time.Second
	// failureLogEvery bounds the "Telegram send failed" lines.
	failureLogEvery = time.Hour
	// maxTextRunes keeps a message below Telegram's 4096-character limit.
	maxTextRunes = 3500
	// maxResponseBytes bounds what is read of a Bot API answer (only its status matters).
	maxResponseBytes = 64 << 10
)

// Options are test seams; production passes the zero value.
type Options struct {
	// NowForTests replaces the clock (the error alerts' windows, the log limits).
	NowForTests func() time.Time
	// OutletHookForTests runs inside the Telegram outlet before each chat's request (it may block
	// or panic, as a broken outlet would).
	OutletHookForTests func(chatID string)
	// ErrorsPerMinuteForTests replaces MaxErrorsPerMinute (0 = the default): with the default, the
	// per-minute cap keeps the key map far below MaxErrorKeys, so only a test can reach that cap.
	ErrorsPerMinuteForTests int
	// ErrorTextHookForTests runs in an error alert's goroutine before its text is built (it may panic, as a
	// broken error's Error() would).
	ErrorTextHookForTests func()
}

// Alerter sends alerts. Its zero value is not usable: build it with New.
type Alerter struct {
	token   string
	chatIDs []string
	apiURL  string
	client  *http.Client
	now     func() time.Time
	hook    func(chatID string)
	// textHook: Options.ErrorTextHookForTests.
	textHook func()

	logMu          sync.Mutex
	lastFailureLog time.Time
	failures       atomic.Int64 // send failures, for tests and the report line

	errs     errorAlerts
	inFlight sync.WaitGroup
}

// New builds an Alerter from the configuration (Telegram off unless a token and a chat id are set).
func New(cfg config.AlertConfig, opts Options) *Alerter {
	a := &Alerter{
		apiURL: strings.TrimRight(cfg.TelegramAPIURL, "/"),
		// No keep-alive: alerts are rare, and an idle connection would keep goroutines after a send.
		client: &http.Client{Timeout: SendTimeout, Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DisableKeepAlives:   true,
			TLSHandshakeTimeout: SendTimeout,
		}},
		now:      clock.NowUTC,
		hook:     opts.OutletHookForTests,
		textHook: opts.ErrorTextHookForTests,
		errs:     newErrorAlerts(),
	}
	if cfg.TelegramEnabled() {
		a.token = cfg.TelegramBotToken
		a.chatIDs = append([]string(nil), cfg.TelegramChatIDs...)
	}
	if a.apiURL == "" {
		a.apiURL = config.DefaultAlertTelegramAPIURL
	}
	if opts.NowForTests != nil {
		a.now = opts.NowForTests
	}
	if opts.ErrorsPerMinuteForTests > 0 {
		a.errs.perMinute = opts.ErrorsPerMinuteForTests
	}
	return a
}

// TelegramEnabled reports whether alerts also go to Telegram.
func (a *Alerter) TelegramEnabled() bool { return len(a.chatIDs) > 0 }

// Failures returns the number of Telegram sends that failed (any chat) since New.
func (a *Alerter) Failures() int64 { return a.failures.Load() }

// Send writes the ERROR log line and, when Telegram is on, sends the text to every chat within one
// SendTimeout (on a context detached from ctx's cancellation: the caller's end does not cut it).
// It never returns an error and never panics.
func (a *Alerter) Send(ctx context.Context, kind Kind, text string) {
	defer func() {
		if r := recover(); r != nil {
			a.reportFailure("an outlet panicked")
		}
	}()
	text = limitRunes(text, maxTextRunes)
	log.Printf("ERROR alert[%s]: %s", kind, text)
	if !a.TelegramEnabled() {
		return
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), SendTimeout)
	defer cancel()
	for _, chat := range a.chatIDs {
		if sctx.Err() != nil {
			a.reportFailure("timeout")
			return
		}
		if class := a.sendTelegram(sctx, chat, text); class != "" {
			a.reportFailure(class)
		}
	}
}

// sendTelegram makes one sendMessage call; it returns "" or the failure's class (never the error
// itself: it holds the URL, and the URL holds the token).
func (a *Alerter) sendTelegram(ctx context.Context, chatID, text string) string {
	if a.hook != nil {
		a.hook(chatID)
	}
	body, err := json.Marshal(map[string]any{"chat_id": chatID, "text": text, "disable_web_page_preview": true})
	if err != nil {
		return "encoding"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.apiURL+"/bot"+a.token+"/sendMessage", bytes.NewReader(body))
	if err != nil {
		return "bad request"
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return "timeout"
		}
		return "unreachable"
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			a.reportFailure("response close")
		}
	}()
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes)); err != nil {
		return "response read"
	}
	if resp.StatusCode != http.StatusOK {
		return "status " + strconv.Itoa(resp.StatusCode)
	}
	return ""
}

// reportFailure counts a failed send and logs it at most once per failureLogEvery.
func (a *Alerter) reportFailure(class string) {
	a.failures.Add(1)
	now := a.now()
	a.logMu.Lock()
	defer a.logMu.Unlock()
	if !a.lastFailureLog.IsZero() && now.Sub(a.lastFailureLog) < failureLogEvery {
		return
	}
	a.lastFailureLog = now
	log.Printf("alert: Telegram send failed (%s); alerts are still logged (at most one such line per hour)", class)
}

// Close waits for the error alerts still being sent (each ends within SendTimeout).
func (a *Alerter) Close() { a.inFlight.Wait() }

// limitRunes cuts s to at most n runes.
func limitRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// installed is the process's Alerter (nil: log lines only).
var installed atomic.Pointer[Alerter]

// Install makes a the process's Alerter (Send and ServerError use it) and returns the uninstall,
// which waits for its sends in flight. Only the installed Alerter is uninstalled: an older
// uninstall after a newer Install leaves the newer one in place.
func Install(a *Alerter) (uninstall func()) {
	installed.Store(a)
	return func() {
		installed.CompareAndSwap(a, nil)
		a.Close()
	}
}

// Send alerts through the installed Alerter; with none, it writes the ERROR log line only.
func Send(ctx context.Context, kind Kind, text string) {
	if a := installed.Load(); a != nil {
		a.Send(ctx, kind, text)
		return
	}
	log.Printf("ERROR alert[%s]: %s", kind, limitRunes(text, maxTextRunes))
}

// ServerError hands a 5xx to the installed Alerter (nothing without one: the error handler has
// logged the error already).
func ServerError(method, route string, status int, code, requestID string, err error) {
	if a := installed.Load(); a != nil {
		a.ServerError(method, route, status, code, requestID, err)
	}
}
