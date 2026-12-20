package ws

import (
	"bufio"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/labstack/echo/v4"

	"new_project/internal/core/clock"
	"new_project/internal/core/config"
	"new_project/internal/dto"
	"new_project/internal/models"
	"new_project/internal/modules/auth"
)

// The client messages of the upgrade's refusals.
const (
	msgNoCredentials    = "a WebSocket needs an access token (Sec-WebSocket-Protocol) or a ticket (?ticket=)"
	msgTwoCredentials   = "send either an access token or a ticket, not both"
	msgProtocolRequired = "the " + AppProtocol + " subprotocol is required with a " + BearerProtocolPrefix + " entry"
	msgOneBearer        = "send one " + BearerProtocolPrefix + " entry"
	msgOneTicket        = "send one ticket"
	msgShuttingDown     = "the server is shutting down, please reconnect"
)

// Handler serves the WebSocket module's routes.
type Handler struct {
	hub      *Hub
	guard    *auth.Guard
	tickets  *TicketStore
	registry *Registry
	cfg      config.WSConfig
	now      func() time.Time
}

// NewHandler returns the WebSocket handler.
//
// @inject
func NewHandler(hub *Hub, guard *auth.Guard, tickets *TicketStore, registry *Registry, cfg *config.Config) *Handler {
	return &Handler{hub: hub, guard: guard, tickets: tickets, registry: registry, cfg: cfg.WS, now: clock.NowUTC}
}

// credentials are what an upgrade request offers: exactly one of an access token (from its
// Sec-WebSocket-Protocol list) and a ticket (?ticket=).
type credentials struct {
	token  string
	ticket string
}

// parseCredentials reads the upgrade's credentials. An access token is accepted ONLY from the
// subprotocol list (a "bearer.<token>" entry beside AppProtocol), never from the URL: no other query
// parameter is read. Nothing offered is 401; an ambiguous offer is 400.
func parseCredentials(r *http.Request) (credentials, error) {
	var hasApp bool
	var tokens []string
	for _, header := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, p := range strings.Split(header, ",") {
			p = strings.TrimSpace(p)
			switch {
			case strings.EqualFold(p, AppProtocol):
				hasApp = true
			case len(p) > len(BearerProtocolPrefix) && strings.EqualFold(p[:len(BearerProtocolPrefix)], BearerProtocolPrefix):
				tokens = append(tokens, p[len(BearerProtocolPrefix):])
			}
		}
	}
	tickets := r.URL.Query()["ticket"]
	switch {
	case len(tokens) > 1:
		return credentials{}, badRequest(msgOneBearer)
	case len(tokens) == 1 && !hasApp:
		return credentials{}, badRequest(msgProtocolRequired)
	case len(tickets) > 1:
		return credentials{}, badRequest(msgOneTicket)
	case len(tokens) == 1 && len(tickets) == 1:
		return credentials{}, badRequest(msgTwoCredentials)
	case len(tokens) == 1:
		return credentials{token: tokens[0]}, nil
	case len(tickets) == 1 && tickets[0] != "":
		return credentials{ticket: tickets[0]}, nil
	}
	return credentials{}, models.NewAppError(models.ErrorTypeUnauthorized, models.ErrCodeUnauthorized, msgNoCredentials)
}

func badRequest(msg string) error {
	return models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput, msg)
}

// Upgrade opens a WebSocket.
//
//	@Summary		Open a WebSocket
//	@Description	Upgrades to a WebSocket (101) carrying JSON envelopes {type, id, payload}. Authenticate with ONE of: an access token as a subprotocol entry "bearer.<token>" offered together with "app.v1" (the server selects only "app.v1"), or a one-time ticket from POST /api/v1/ws/ticket as ?ticket= (single use, 30 s). An access token is never accepted from the URL. The token is checked exactly as for every other route; the connection closes with 4001 when it expires or its session is revoked (reconnect with a fresh token or ticket). Close codes: 1001 server shutdown, 1003 binary message, 1007 malformed envelope, 1008 slow client, 1009 message over the size limit, 1011 server error, 4001 token expired or session revoked, 4003 replaced by a newer connection of the same user. Browser origins other than the API's own must be listed in WS_ORIGIN_PATTERNS; a client without an Origin header (a mobile app) is allowed. Pushes are best-effort: no delivery guarantee.
//	@Tags			WebSocket
//	@Produce		json
//	@Param			ticket					query		string	false	"A one-time ticket (instead of a bearer subprotocol entry)"
//	@Param			Sec-WebSocket-Protocol	header		string	false	"app.v1, bearer.<access token> (instead of a ticket)"
//	@Success		101						{string}	string	"Switching Protocols"
//	@Failure		400						{object}	dto.ErrorResponse	"INVALID_INPUT: both credentials, two tickets or two bearer entries, or a bearer entry without app.v1"
//	@Failure		401						{object}	dto.ErrorResponse	"UNAUTHORIZED: no credentials; an invalid, expired or revoked token; an unknown, used or expired ticket"
//	@Failure		403						{string}	string				"a browser origin that is not allowed (plain text, from the WebSocket library)"
//	@Failure		429						{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: rate limit reached (see Retry-After)"
//	@Failure		500						{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503						{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: the database or the cache is unavailable, or the server is shutting down; retry later"
//	@Router			/api/v1/ws [get]
func (h *Handler) Upgrade(c echo.Context) error {
	if h.hub.Closing() {
		return models.NewAppError(models.ErrorTypeServiceUnavailable, models.ErrCodeServiceUnavailable, msgShuttingDown)
	}
	creds, err := parseCredentials(c.Request())
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	mark := h.hub.kickMark()
	var userID, sessionID int64
	var expiresAt time.Time
	if creds.token != "" {
		p, err := h.guard.Authenticate(ctx, creds.token)
		if err != nil {
			return err
		}
		userID, sessionID, expiresAt = p.User.ID, p.SessionID, p.ExpiresAt
	} else {
		claims, err := h.tickets.Consume(ctx, creds.ticket)
		if err != nil {
			return err
		}
		// The session may have been revoked since the ticket was issued.
		if _, err := h.guard.CheckSession(ctx, claims.UserID, claims.SessionID); err != nil {
			return err
		}
		userID, sessionID, expiresAt = claims.UserID, claims.SessionID, claims.ExpiresAt
	}
	if !expiresAt.After(h.now()) {
		return unauthorizedTicket()
	}

	capture := &connCapture{ResponseWriter: c.Response()}
	wsConn, err := websocket.Accept(capture, c.Request(), &websocket.AcceptOptions{
		Subprotocols:    []string{AppProtocol},
		OriginPatterns:  h.cfg.OriginPatterns,
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		// Accept already answered (403 for a foreign origin, 426 or 400 for a request that is not a
		// valid upgrade): the response is written.
		return nil
	}
	conn := h.hub.newConn(wsConn, capture.raw, userID, sessionID, expiresAt)
	if err := h.hub.attach(conn, mark); err != nil {
		conn.boundClose()
		if closeErr := wsConn.Close(websocket.StatusCode(CloseGoingAway), "server shutting down"); closeErr != nil {
			conn.closeNow()
		}
		return nil
	}
	defer h.hub.detach(conn)
	conn.serve(h.registry)
	return nil
}

// connCapture hands the response to the library and keeps the connection the library hijacks: the
// module bounds a close handshake and drops a connection on it (the library exposes no handle of its
// own). It sets no deadline at the hijack: Go clears the HTTP server's there.
type connCapture struct {
	http.ResponseWriter
	raw net.Conn
}

// Hijack takes the connection over (through echo's response) and keeps it.
func (w *connCapture) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.raw = conn
	}
	return conn, brw, err
}

// Flush passes a flush to the response under the capture.
func (w *connCapture) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap gives http.ResponseController the response under the capture.
func (w *connCapture) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Ticket issues a one-time WebSocket ticket.
//
//	@Summary		A one-time WebSocket ticket
//	@Description	Returns a ticket for GET /api/v1/ws?ticket= (for clients that cannot set a subprotocol header). It works once, within 30 s, and stands for the session of this access token until that token expires. Answers carry Cache-Control: no-store.
//	@Tags			WebSocket
//	@Produce		json
//	@Success		200	{object}	dto.BaseResponse[TicketResponse]
//	@Failure		401	{object}	dto.ErrorResponse	"UNAUTHORIZED: missing, invalid or expired access token"
//	@Failure		429	{object}	dto.ErrorResponse	"TOO_MANY_REQUESTS: rate limit reached (see Retry-After)"
//	@Failure		500	{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503	{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: retry later"
//	@Router			/api/v1/ws/ticket [post]
//	@Security		BearerAuth
func (h *Handler) Ticket(c echo.Context) error {
	user, okUser := auth.CurrentUser(c)
	sessionID, okSession := auth.CurrentSessionID(c)
	expiresAt, okExpiry := auth.CurrentAccessExpiry(c)
	if !okUser || !okSession || !okExpiry {
		return models.NewAppError(models.ErrorTypeUnauthorized, models.ErrCodeUnauthorized, "invalid or expired token")
	}
	ticket, err := h.tickets.Issue(c.Request().Context(), TicketClaims{UserID: user.ID, SessionID: sessionID, ExpiresAt: expiresAt})
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, dto.NewResponse(TicketResponse{Ticket: ticket, ExpiresIn: int(TicketTTL / time.Second)}, true))
}
