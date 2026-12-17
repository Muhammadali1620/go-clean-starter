package alert

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The error alerts: the error handler calls ServerError for every response of status 500 or more
// (a panic is one too: the recover middleware turns it into a 500). Minimal on purpose:
//
//   - one message per (method, route PATTERN, status) per ErrorWindow, in an in-memory map (never
//     the raw URL); at most MaxErrorKeys keys (past it a new key is dropped and counted; expired
//     entries are pruned when a key is added);
//   - at most MaxErrorsPerMinute messages per minute in all (Telegram's limit for a group);
//   - each message is sent in a goroutine started right after the error, so the request never
//     waits; at most MaxErrorsInFlight at once (when full the alert is dropped and counted). This
//     is the one bounded exception to "no fire-and-forget goroutines" (CONTRIBUTING.md, the
//     goroutine guard's allowlist);
//   - the mutex is taken only on a 5xx; "dropped N" is logged at most once per hour;
//   - per process: two instances may each send one, and a restart forgets the window (accepted).
//
// Off (nothing at all) when Telegram is off: the error handler's own log line is the record.

// The error alerts' bounds.
const (
	ErrorWindow        = 10 * time.Minute
	MaxErrorKeys       = 1000
	MaxErrorsPerMinute = 20
	MaxErrorsInFlight  = 4
	dropLogEvery       = time.Hour
	maxErrorTextRunes  = 200
)

type errorKey struct {
	method string
	route  string
	status int
}

type errorAlerts struct {
	mu          sync.Mutex
	sent        map[errorKey]time.Time
	minuteStart time.Time
	minuteCount int
	perMinute   int
	unreported  int
	lastDropLog time.Time
	sem         chan struct{}
	dropped     atomic.Int64
	started     atomic.Int64
}

func newErrorAlerts() errorAlerts {
	return errorAlerts{sent: map[errorKey]time.Time{}, sem: make(chan struct{}, MaxErrorsInFlight), perMinute: MaxErrorsPerMinute}
}

// ErrorAlertsDropped returns how many error alerts were dropped (in-flight, per-minute or key cap).
func (a *Alerter) ErrorAlertsDropped() int64 { return a.errs.dropped.Load() }

// ErrorAlertsStarted returns how many error alert sends were started.
func (a *Alerter) ErrorAlertsStarted() int64 { return a.errs.started.Load() }

// ServerError starts the alert of one 5xx in the background when it is due (see the top of this
// file). It returns at once and never blocks the request.
func (a *Alerter) ServerError(method, route string, status int, code string, err error) {
	if !a.TelegramEnabled() {
		return
	}
	method = knownMethod(method)
	key := errorKey{method: method, route: route, status: status}
	e := &a.errs
	e.mu.Lock()
	now := a.now()
	if last, ok := e.sent[key]; ok && now.Sub(last) < ErrorWindow {
		e.mu.Unlock()
		return
	}
	if e.minuteStart.IsZero() || now.Sub(e.minuteStart) >= time.Minute {
		e.minuteStart, e.minuteCount = now, 0
	}
	if e.minuteCount >= e.perMinute {
		e.drop(now)
		return
	}
	if _, known := e.sent[key]; !known && len(e.sent) >= MaxErrorKeys {
		for k, at := range e.sent {
			if now.Sub(at) >= ErrorWindow {
				delete(e.sent, k)
			}
		}
		if len(e.sent) >= MaxErrorKeys {
			e.drop(now)
			return
		}
	}
	select {
	case e.sem <- struct{}{}:
	default:
		e.drop(now)
		return
	}
	e.sent[key] = now
	e.minuteCount++
	a.inFlight.Add(1)
	e.mu.Unlock()
	e.started.Add(1)
	// The text (err.Error() and the masking) is built in the goroutine, under its recover: a panicking Error()
	// never escapes the error handler and never keeps the slot.
	go a.sendServerError(method, route, status, code, err)
}

// knownMethod is method when it is a standard HTTP method, else OTHER: the method is the client's, and it
// goes into the window key and the message.
func knownMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
		http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return method
	}
	return "OTHER"
}

// drop counts a dropped alert and reports the count at most once per hour; it unlocks e.mu.
func (e *errorAlerts) drop(now time.Time) {
	e.dropped.Add(1)
	e.unreported++
	report := 0
	if e.lastDropLog.IsZero() || now.Sub(e.lastDropLog) >= dropLogEvery {
		report, e.unreported, e.lastDropLog = e.unreported, 0, now
	}
	e.mu.Unlock()
	if report > 0 {
		log.Printf("alert: dropped %d error alert(s) (in flight, per-minute or key cap); at most one such line per hour", report)
	}
}

// sendServerError is the background send of one error alert: it builds the text and sends it, and frees its
// in-flight slot whatever happens (a panic in the error's Error() or in the masking included).
func (a *Alerter) sendServerError(method, route string, status int, code string, err error) {
	defer a.inFlight.Done()
	defer func() { <-a.errs.sem }()
	defer func() {
		if r := recover(); r != nil {
			a.reportFailure("the error alert panicked")
		}
	}()
	if a.textHook != nil {
		a.textHook()
	}
	a.Send(context.Background(), KindServerError, serverErrorText(method, route, status, code, err))
}

// serverErrorText is the message of one 5xx: no URL, no body, no user; the error text masked.
func serverErrorText(method, route string, status int, code string, err error) string {
	cause := "-"
	if err != nil {
		cause = MaskErrorText(err.Error())
	}
	if route == "" {
		route = "(no route)"
	}
	return fmt.Sprintf("Server error %d on %s %s (code %s): %s", status, method, route, code, cause)
}

// The masks of MaskErrorText, in their order.
var (
	maskQuoted  = regexp.MustCompile("'[^']*'|\"[^\"]*\"|`[^`]*`")
	maskPath    = regexp.MustCompile(`(^|[\s:=(])(?:[a-z][a-z0-9+.-]*://|/)\S*`)
	maskEmail   = regexp.MustCompile(`[\p{L}\p{N}._%+-]+@[\p{L}\p{N}-]+(\.[\p{L}\p{N}-]+)+`)
	maskIPv4    = regexp.MustCompile(`\b[0-9]{1,3}(\.[0-9]{1,3}){3}\b`)
	maskPhone   = regexp.MustCompile(`\+?[0-9][0-9\s().-]{5,}[0-9]`)
	maskParens  = regexp.MustCompile(`\([^()]*\)`)
	maskAfterEq = regexp.MustCompile(`=[^\s&,;()]+`)
	maskDigits  = regexp.MustCompile(`[0-9]{4,}`)
	digitsOnly  = regexp.MustCompile(`[0-9]`)
)

const (
	// parenHole stands for a masked parenthesised group while the groups around it are masked.
	parenHole = "\x00"
	// maxMaskInputRunes bounds the text the masks run on (the error text is unbounded).
	maxMaskInputRunes = 2000
	// phoneMinDigits: a run of digits and separators with at least this many digits is a phone number.
	phoneMinDigits = 7
)

// MaskErrorText hides what an error text may carry about a person or a secret: quoted strings, URLs and
// paths (a request path, a query), e-mail addresses (any script), IPv4 addresses, phone numbers (digits
// with spaces, dashes, dots or parentheses, 7 digits or more, with or without "+"), parenthesised groups
// (a PostgreSQL detail "Key (phone)=(...)", nested ones whole), values after "=" (key=value, up to a
// separator) and runs of 4 or more digits; then it cuts the text to 200 runes. A word after a masked
// value (a second name after "name=") is not known to be personal and stays: the masks are a net, the
// first rule is that a 5xx never carries a request's data.
func MaskErrorText(s string) string {
	s = limitRunes(s, maxMaskInputRunes)
	s = maskQuoted.ReplaceAllString(s, "…")
	s = maskPath.ReplaceAllString(s, "${1}…")
	s = maskEmail.ReplaceAllString(s, "…")
	s = maskIPv4.ReplaceAllString(s, "…")
	s = maskPhone.ReplaceAllStringFunc(s, func(m string) string {
		if len(digitsOnly.FindAllString(m, -1)) >= phoneMinDigits {
			return "…"
		}
		return m
	})
	for prev := ""; prev != s; {
		prev = s
		s = maskParens.ReplaceAllString(s, parenHole)
	}
	s = strings.ReplaceAll(s, parenHole, "(…)")
	s = maskAfterEq.ReplaceAllString(s, "=…")
	s = maskDigits.ReplaceAllString(s, "…")
	return limitRunes(s, maxErrorTextRunes)
}
