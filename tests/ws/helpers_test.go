package ws_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/dto"
	"new_project/internal/modules/auth"
	"new_project/internal/modules/ws"
	"new_project/tests/internal/testutil"
)

// wait is the generous bound of every wait for a fact (a message, a close, a count).
const wait = 30 * time.Second

// enableWS turns the module on for a test app. The session re-check is set to an hour so a test of
// a revocation proves the hook alone (tests call Hub.Recheck directly).
func enableWS(adjust ...func(*config.WSConfig)) testutil.AppOption {
	return testutil.WithConfig(func(cfg *config.Config) {
		cfg.WS.Enabled = true
		cfg.WS.SessionRecheckSeconds = 3600
		for _, a := range adjust {
			a(&cfg.WS)
		}
	})
}

// wsCase is one app with the ws module on: its HTTP server and its hub running (as the HTTP mode runs
// it, ws_runner.go: the revocation notifier registered, Run beside the server).
type wsCase struct {
	app  *testutil.App
	srv  *testutil.HTTPServer
	hub  *ws.Hub
	stop func() error // ends Run (the hub shuts down) and returns its error; called by Cleanup too
}

func newWSCase(t *testing.T, opts ...testutil.AppOption) *wsCase {
	t.Helper()
	return startWS(t, testutil.NewApp(t, append([]testutil.AppOption{enableWS()}, opts...)...), nil)
}

// startWS serves app's router (srv, or a new test server when nil) and runs its hub. The server is
// created first, so Cleanup stops the hub (every connection closes with 1001) before the server.
func startWS(t *testing.T, app *testutil.App, srv *testutil.HTTPServer) *wsCase {
	t.Helper()
	if srv == nil {
		srv = testutil.NewHTTPServer(t, app)
	}
	wc := runHub(t, app)
	wc.srv = srv
	return wc
}

// runHub runs app's hub as ws_runner.go does: the revocation notifier registered, Run in the
// background until stop (or Cleanup).
func runHub(t *testing.T, app *testutil.App) *wsCase {
	t.Helper()
	hub := app.Container.Ws.Hub
	app.Container.Auth.RevocationHooks.Add(hub)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- hub.Run(ctx) }()
	var once sync.Once
	var runErr error
	stop := func() error {
		once.Do(func() {
			cancel()
			select {
			case runErr = <-done:
			case <-time.After(wait):
				runErr = errors.New("the hub did not stop")
			}
		})
		return runErr
	}
	t.Cleanup(func() { assert.NoError(t, stop()) })
	return &wsCase{app: app, hub: hub, stop: stop}
}

func (wc *wsCase) wsURL(query string) string {
	u := "ws" + strings.TrimPrefix(wc.srv.URL, "http") + "/api/v1/ws"
	if query != "" {
		u += "?" + query
	}
	return u
}

// dialRaw opens a connection as given; on a refusal resp carries the status (and up to 1 KiB of body).
func (wc *wsCase) dialRaw(t *testing.T, query string, protocols []string, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, wc.wsURL(query), &websocket.DialOptions{Subprotocols: protocols, HTTPHeader: header})
	if c != nil {
		c.SetReadLimit(1 << 20)
	}
	return c, resp, err
}

// tokenProtocols is the subprotocol list of a client that authenticates with its access token.
func tokenProtocols(token string) []string {
	return []string{ws.AppProtocol, ws.BearerProtocolPrefix + token}
}

// dialToken opens a connection with an access token, starts its reader and waits until the server
// serves it (attached to the hub: a push reaches it).
func (wc *wsCase) dialToken(t *testing.T, token string) *client {
	t.Helper()
	c, resp, err := wc.dialRaw(t, "", tokenProtocols(token), nil)
	require.NoError(t, err, "upgrade refused: %s", refusal(resp))
	return probed(t, startClient(t, c))
}

// dialTicket is dialToken with a ticket.
func (wc *wsCase) dialTicket(t *testing.T, ticket string) *client {
	t.Helper()
	c, resp, err := wc.dialRaw(t, "ticket="+ticket, []string{ws.AppProtocol}, nil)
	require.NoError(t, err, "upgrade refused: %s", refusal(resp))
	return probed(t, startClient(t, c))
}

// probed waits for the answer to a message of a type no test registers: the client gets its 101 before
// the server attaches the connection, and the answer proves the attach (the reader runs after it).
func probed(t *testing.T, cl *client) *client {
	t.Helper()
	cl.send(t, `{"type":"probe.attached","id":"probe"}`)
	env := cl.next(t)
	require.Equal(t, "probe", env.ID)
	require.Equal(t, ws.ErrCodeUnknownType, errorOf(t, env).Code)
	return cl
}

// refusedStatus dials and returns the refusal's status and error code (the dial must fail).
func (wc *wsCase) refusedStatus(t *testing.T, query string, protocols []string, header http.Header) (int, string) {
	t.Helper()
	c, resp, err := wc.dialRaw(t, query, protocols, header)
	if err == nil {
		closeQuietly(c)
		t.Fatalf("the upgrade was accepted")
	}
	require.NotNil(t, resp, "no HTTP answer: %v", err)
	return resp.StatusCode, errorCode(resp)
}

func refusal(resp *http.Response) string {
	if resp == nil {
		return "no answer"
	}
	return resp.Status + " " + errorCode(resp)
}

func errorCode(resp *http.Response) string {
	if resp == nil || resp.Body == nil {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil {
		return ""
	}
	var e dto.ErrorResponse
	if json.Unmarshal(body, &e) != nil {
		return strings.TrimSpace(string(body))
	}
	return e.Code
}

// closeQuietly drops a test connection (a second close reports net.ErrClosed: nothing to check).
func closeQuietly(c *websocket.Conn) {
	_ = c.CloseNow()
}

// ticket asks the ticket route for a ticket with token.
func (wc *wsCase) ticket(t *testing.T, token string) string {
	t.Helper()
	resp := wc.srv.Do(t, http.MethodPost, "/api/v1/ws/ticket", token, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
	var body dto.BaseResponse[ws.TicketResponse]
	resp.JSON(t, &body)
	require.True(t, body.Success)
	return body.Data.Ticket
}

// client is a test connection with its reader: every message goes to msgs; the reader's end (the
// close or the error) to err, then done closes. Reading keeps pings answered.
type client struct {
	conn *websocket.Conn
	msgs chan []byte
	done chan struct{}
	err  error
}

func startClient(t *testing.T, c *websocket.Conn) *client {
	t.Helper()
	cl := &client{conn: c, msgs: make(chan []byte, 256), done: make(chan struct{})}
	go func() {
		defer close(cl.done)
		for {
			_, data, err := c.Read(context.Background())
			if err != nil {
				cl.err = err
				return
			}
			cl.msgs <- data
		}
	}()
	t.Cleanup(func() {
		closeQuietly(c)
		<-cl.done
	})
	return cl
}

// send writes one text message.
func (cl *client) send(t *testing.T, text string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	require.NoError(t, cl.conn.Write(ctx, websocket.MessageText, []byte(text)))
}

// next returns the next message (the connection must stay open).
func (cl *client) next(t *testing.T) ws.Envelope {
	t.Helper()
	select {
	case data := <-cl.msgs:
		var env ws.Envelope
		require.NoError(t, json.Unmarshal(data, &env), string(data))
		return env
	case <-cl.done:
		t.Fatalf("the connection ended while a message was expected: %v", cl.err)
	case <-time.After(wait):
		t.Fatal("no message")
	}
	return ws.Envelope{}
}

// expectClose waits for the connection's end and asserts the server's close code.
func (cl *client) expectClose(t *testing.T, code ws.CloseCode) {
	t.Helper()
	select {
	case <-cl.done:
	case <-time.After(wait):
		t.Fatalf("the connection did not close (want %d)", code)
	}
	assert.Equal(t, websocket.StatusCode(code), websocket.CloseStatus(cl.err), "close: %v", cl.err)
}

// open reports whether the reader still runs.
func (cl *client) open() bool {
	select {
	case <-cl.done:
		return false
	default:
		return true
	}
}

// waitFor polls a fact with the generous bound.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// note is the envelope tests push.
func note(text string) ws.Envelope {
	return ws.Envelope{Type: "note", Payload: json.RawMessage(`"` + text + `"`)}
}

// payloadText is a note's text.
func payloadText(t *testing.T, env ws.Envelope) string {
	t.Helper()
	var s string
	require.NoError(t, json.Unmarshal(env.Payload, &s))
	return s
}

// errorOf is an error envelope's payload.
func errorOf(t *testing.T, env ws.Envelope) ws.ErrorPayload {
	t.Helper()
	require.Equal(t, ws.TypeError, env.Type)
	var p ws.ErrorPayload
	require.NoError(t, json.Unmarshal(env.Payload, &p))
	return p
}

// userWithToken creates a USER and an access token of a new session.
func (wc *wsCase) userWithToken(t *testing.T) (*auth.User, string) {
	t.Helper()
	user := testutil.CreateUser(t, wc.app.DB, auth.RoleUser)
	return user, wc.app.Token(t, user)
}

// sendTo pushes a note to userID through the hub.
func (wc *wsCase) sendTo(t *testing.T, userID int64, text string) {
	t.Helper()
	require.NoError(t, wc.hub.SendToUser(context.Background(), userID, note(text)))
}
