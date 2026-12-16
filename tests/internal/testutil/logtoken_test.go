package testutil_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"new_project/tests/internal/testutil"
)

// TestLogHasToken: a short code is found as a token (after '=', in quotes, at either end, on its
// own line) and never inside a UUID, a hex id or a longer number.
func TestLogHasToken(t *testing.T) {
	t.Parallel()
	const code = "482913"
	for _, s := range []string{
		"482913",
		"sms code=482913 sent",
		`{"code":"482913"}`,
		"line one\n482913\nline three",
		"ends with 482913",
		"a4829137 then code 482913.",
	} {
		assert.True(t, testutil.LogHasToken(s, code), "%q", s)
	}
	for _, s := range []string{
		"",
		"instance_id=e7ae9707-1c2d-4a5b-9e8f-31aea482913b",
		"instance_id=e7ae9707-1c2d-4a5b-9e8f-31ae4829130f",
		"seq=14829130",
		"id=a482913",
		"482913f",
		"48291",
	} {
		assert.False(t, testutil.LogHasToken(s, code), "%q", s)
	}
	assert.False(t, testutil.LogHasToken("anything", ""), "an empty token never matches")
}
