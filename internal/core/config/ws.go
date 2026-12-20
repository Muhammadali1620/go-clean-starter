package config

import (
	"fmt"
	"path"
	"strings"
)

// WSConfig holds the settings of the optional WebSocket module (internal/modules/ws). The module is
// OFF unless WS_ENABLED=true: its routes are not mounted, its hub runs nothing and no revocation
// notifier is registered. An unused section costs nothing when the module is removed.
type WSConfig struct {
	// Enabled (WS_ENABLED=true) mounts GET /api/v1/ws and POST /api/v1/ws/ticket and runs the hub.
	Enabled bool
	// OriginPatterns (WS_ORIGIN_PATTERNS) are the browser origins allowed besides the same origin
	// (the library compares the Origin host with the request's Host). A client that sends no Origin
	// (a mobile app) is always allowed. Only exact hosts and "*."-prefixed hosts, each with an
	// optional scheme and port (ValidWSOriginPattern).
	OriginPatterns []string
	// MaxMessageBytes (WS_MAX_MESSAGE_BYTES) bounds one message in either direction; the reader stops
	// at the limit (close 1009) and never allocates more.
	MaxMessageBytes int
	// PingIntervalSeconds (WS_PING_INTERVAL_SECONDS) is how often the server pings each connection.
	PingIntervalSeconds int
	// ReadTimeoutSeconds (WS_READ_TIMEOUT_SECONDS): a peer that answers no ping for this long after
	// the last pong is dropped (each ping waits ReadTimeout minus PingInterval for its pong, which must
	// be longer than WSHandlerTimeoutSeconds).
	ReadTimeoutSeconds int
	// WriteTimeoutSeconds (WS_WRITE_TIMEOUT_SECONDS) bounds one write; a peer that does not take a
	// message within it is dropped.
	WriteTimeoutSeconds int
	// SendQueue (WS_SEND_QUEUE) is the per-connection queue of outgoing messages; a full queue closes
	// the connection with 1008 (a slow client), it never blocks a sender and never grows.
	SendQueue int
	// MaxConnectionsPerUser (WS_MAX_CONNECTIONS_PER_USER), counted per process: one more connection
	// closes the user's oldest with 4003. N processes allow N times this.
	MaxConnectionsPerUser int
	// SessionRecheckSeconds (WS_SESSION_RECHECK_SECONDS): how often each process checks, in one
	// batched query, that the sessions of its connections are still live (revoked, expired or an
	// inactive user: close 4001). It catches what a lost revocation message missed.
	SessionRecheckSeconds int
}

// The WebSocket module's defaults and bounds.
const (
	DefaultWSMaxMessageBytes       = 64 << 10
	DefaultWSPingIntervalSeconds   = 25
	DefaultWSReadTimeoutSeconds    = 60
	DefaultWSWriteTimeoutSeconds   = 10
	DefaultWSSendQueue             = 64
	DefaultWSMaxConnectionsPerUser = 5
	DefaultWSSessionRecheckSeconds = 60

	MinWSMaxMessageBytes       = 1 << 10
	MaxWSMaxMessageBytes       = 1 << 20
	MaxWSPingIntervalSeconds   = 300
	MaxWSReadTimeoutSeconds    = 600
	MaxWSWriteTimeoutSeconds   = 60
	MaxWSSendQueue             = 4096
	MaxWSMaxConnectionsPerUser = 100
	MinWSSessionRecheckSeconds = 10
	MaxWSSessionRecheckSeconds = 3600

	// WSHandlerTimeoutSeconds bounds one message handler of the ws module. While a handler runs the
	// connection reads nothing, pongs included: the pong wait (read timeout minus ping interval) must be
	// longer.
	WSHandlerTimeoutSeconds = 10
)

func loadWSConfig(invalidFlags *[]string) WSConfig {
	return WSConfig{
		Enabled:               getEnvAsFlag("WS_ENABLED", invalidFlags),
		OriginPatterns:        SplitList(GetEnv("WS_ORIGIN_PATTERNS", "")),
		MaxMessageBytes:       getEnvAsStrictInt("WS_MAX_MESSAGE_BYTES", DefaultWSMaxMessageBytes),
		PingIntervalSeconds:   getEnvAsStrictInt("WS_PING_INTERVAL_SECONDS", DefaultWSPingIntervalSeconds),
		ReadTimeoutSeconds:    getEnvAsStrictInt("WS_READ_TIMEOUT_SECONDS", DefaultWSReadTimeoutSeconds),
		WriteTimeoutSeconds:   getEnvAsStrictInt("WS_WRITE_TIMEOUT_SECONDS", DefaultWSWriteTimeoutSeconds),
		SendQueue:             getEnvAsStrictInt("WS_SEND_QUEUE", DefaultWSSendQueue),
		MaxConnectionsPerUser: getEnvAsStrictInt("WS_MAX_CONNECTIONS_PER_USER", DefaultWSMaxConnectionsPerUser),
		SessionRecheckSeconds: getEnvAsStrictInt("WS_SESSION_RECHECK_SECONDS", DefaultWSSessionRecheckSeconds),
	}
}

// ValidateWS checks the WebSocket settings, everywhere (also while the module is off: a wrong value
// is refused before the day someone turns it on). Messages name variables, never values.
func (c *Config) ValidateWS() error {
	w := c.WS
	var problems []string
	for _, setting := range []struct {
		name     string
		value    int
		min, max int
	}{
		{"WS_MAX_MESSAGE_BYTES", w.MaxMessageBytes, MinWSMaxMessageBytes, MaxWSMaxMessageBytes},
		{"WS_PING_INTERVAL_SECONDS", w.PingIntervalSeconds, 1, MaxWSPingIntervalSeconds},
		{"WS_READ_TIMEOUT_SECONDS", w.ReadTimeoutSeconds, 2, MaxWSReadTimeoutSeconds},
		{"WS_WRITE_TIMEOUT_SECONDS", w.WriteTimeoutSeconds, 1, MaxWSWriteTimeoutSeconds},
		{"WS_SEND_QUEUE", w.SendQueue, 1, MaxWSSendQueue},
		{"WS_MAX_CONNECTIONS_PER_USER", w.MaxConnectionsPerUser, 1, MaxWSMaxConnectionsPerUser},
		{"WS_SESSION_RECHECK_SECONDS", w.SessionRecheckSeconds, MinWSSessionRecheckSeconds, MaxWSSessionRecheckSeconds},
	} {
		if setting.value < setting.min || setting.value > setting.max {
			problems = append(problems, fmt.Sprintf("%s must be an integer from %d to %d", setting.name, setting.min, setting.max))
		}
	}
	if w.PingIntervalSeconds >= 1 && w.ReadTimeoutSeconds >= 2 && w.ReadTimeoutSeconds-w.PingIntervalSeconds <= WSHandlerTimeoutSeconds {
		problems = append(problems, fmt.Sprintf("WS_READ_TIMEOUT_SECONDS must exceed WS_PING_INTERVAL_SECONDS by more than %d (a message handler may run that long without reading a pong)", WSHandlerTimeoutSeconds))
	}
	for _, p := range w.OriginPatterns {
		if !ValidWSOriginPattern(p) {
			problems = append(problems, "WS_ORIGIN_PATTERNS must list exact hosts or *.-prefixed hosts (an optional http:// or https:// and :port or :*)")
			break
		}
	}
	return joinProblems(problems)
}

// ValidWSOriginPattern reports whether p is an origin pattern the WebSocket module accepts: an
// optional "http://" or "https://", then an exact host (example.com, localhost) or "*." followed by
// a host of at least two labels (*.example.com), then an optional ":port" or ":*". A "*" anywhere
// else is refused: the library matches with path.Match, whose "*" crosses dots, so "*example.com"
// would also match evilexample.com. A bare "*", "?", "[" and "\" are refused too.
func ValidWSOriginPattern(p string) bool {
	rest := strings.ToLower(p) // the library compares lower-cased
	if rest == "" {
		return false
	}
	for _, scheme := range []string{"https://", "http://"} {
		if strings.HasPrefix(rest, scheme) {
			rest = strings.TrimPrefix(rest, scheme)
			break
		}
	}
	host, port, hasPort := strings.Cut(rest, ":")
	if hasPort && !validWSOriginPort(port) {
		return false
	}
	wildcard := strings.HasPrefix(host, "*.")
	if wildcard {
		host = strings.TrimPrefix(host, "*.")
	}
	labels := strings.Split(host, ".")
	if wildcard && len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if !validHostLabel(label) {
			return false
		}
	}
	// The library hands the pattern to path.Match: it must be a well-formed pattern.
	_, err := path.Match(rest, "")
	return err == nil
}

func validWSOriginPort(port string) bool {
	if port == "*" {
		return true
	}
	return validPort(port)
}

// validHostLabel: 1 to 63 of a-z, 0-9 and "-", neither first nor last a "-".
func validHostLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := 0; i < len(label); i++ {
		b := label[i]
		if (b < 'a' || b > 'z') && (b < '0' || b > '9') && b != '-' {
			return false
		}
	}
	return true
}
