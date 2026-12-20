package server_test

import (
	"bytes"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/middleware"
	"new_project/tests/internal/testutil"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var generatedID = regexp.MustCompile(`^[A-Z2-7]{26}$`)

// The request id: a valid incoming X-Request-ID (8..64 of letters, digits, _ and -) is kept; any other
// value is replaced by a new random id; the id is on every response (CORS exposes it) and in the
// request log line, which never carries the query string. Not parallel: it owns the log output.
func TestRequestID_KeptReplacedAndLogged(t *testing.T) {
	sink := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(sink)
	t.Cleanup(func() { log.SetOutput(prev) })
	app := testutil.NewApp(t)
	srv := testutil.NewHTTPServer(t, app, testutil.WithProductionMiddleware())

	get := func(id string) *testutil.Response {
		headers := map[string]string{}
		if id != "" {
			headers[middleware.HeaderRequestID] = id
		}
		return srv.DoWithHeaders(t, http.MethodGet, "/health?token=query-secret-1", "", headers, nil)
	}
	for _, kept := range []string{"abcdefgh", "A_b-1234", strings.Repeat("z", 64)} {
		assert.Equal(t, kept, get(kept).Header.Get(middleware.HeaderRequestID), "kept: %q", kept)
	}
	for _, bad := range []string{"", "abcdefg", strings.Repeat("z", 65), "has space1", "semi;colon", "tab\there1", "ünicode1"} {
		got := get(bad).Header.Get(middleware.HeaderRequestID)
		assert.Regexp(t, generatedID, got, "replaced: %q", bad)
		assert.NotEqual(t, bad, got)
	}
	a, b := get("").Header.Get(middleware.HeaderRequestID), get("").Header.Get(middleware.HeaderRequestID)
	assert.NotEqual(t, a, b, "a new id per request")

	out := sink.String()
	assert.Contains(t, out, "request GET /health 200 ")
	assert.Contains(t, out, "request_id=A_b-1234")
	assert.NotContains(t, out, "query-secret-1", "the request log never carries the query string")
	assert.NotContains(t, out, "semi;colon")

	resp := srv.DoWithHeaders(t, http.MethodGet, "/health", "", map[string]string{"Origin": testutil.TestCORSOrigins[0]}, nil)
	require.Equal(t, testutil.TestCORSOrigins[0], resp.Header.Get("Access-Control-Allow-Origin"))
	assert.Contains(t, resp.Header.Get("Access-Control-Expose-Headers"), middleware.HeaderRequestID, "a browser client can read the id")
}
