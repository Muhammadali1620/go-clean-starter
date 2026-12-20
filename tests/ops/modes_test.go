package ops_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The <modes> of ./ops dev and ./ops run: one mode, a comma list, all, hybrid or pick. A value the app would
// refuse is refused here first (exit 2, naming the item), before anything is asked or started.

func TestOps_ModeValuesRefused(t *testing.T) {
	t.Parallel()
	cases := []struct{ value, msg string }{
		{"http,http", "names http twice"},
		{"bot,task-worker,bot", "names bot twice"},
		{"http,", "has an empty item"},
		{",bot", "has an empty item"},
		{"http,,bot", "has an empty item"},
		{"nope", "must be one of: http task-worker scheduler bot hybrid"},
		{"http,nope", "(got: nope)"},
		{"*", "(got: '*')"},
		{"http task-worker", "(got: 'http task-worker')"},
		{"HTTP", "(got: HTTP)"},
		{"hybrid,task-worker", "hybrid is http,bot: use http,bot"},
		{"all,http", "all stands alone"},
		{"http,all", "all stands alone"},
		{"create-super-admin", "must be one of"},
	}
	for _, cmd := range []string{"dev", "run"} {
		for _, c := range cases {
			f := newCodeFolder(t)
			r := f.run(nil, "", cmd, c.value)
			assert.Equal(t, 2, r.code, "%s %s: %s", cmd, c.value, r.out)
			assert.Contains(t, r.out, c.msg, "%s %s", cmd, c.value)
			assert.Empty(t, f.calls(), "%s %s: nothing runs", cmd, c.value)
		}
	}
}

// The API's port must be free only when http is among the chosen modes; it is checked before any box.
func TestOps_PortCheckOnlyWithHTTP(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"http", "hybrid", "bot,http", "all"} {
		for _, cmd := range []string{"dev", "run"} {
			f := newCodeFolder(t)
			f.extra = append(f.extra, "PORT="+listen(t))
			r := f.run(nil, "", cmd, value)
			assert.Equal(t, 1, r.code, "%s %s: %s", cmd, value, r.out)
			assert.Contains(t, r.out, "ops never stops it", "%s %s", cmd, value)
			assert.NotContains(t, r.out, "CAREFUL", "%s %s: refused before any box", cmd, value)
			assert.Empty(t, f.calls())
		}
	}
	f := newCodeFolder(t)
	f.extra = append(f.extra, "PORT="+listen(t))
	r := f.run(nil, "", "dev", "bot")
	assert.Equal(t, 0, r.code, r.out)
	assert.Equal(t, []string{stub("air", "--", "-mode=bot")}, f.calls(), "no http: the port is not checked")
	r = f.run(nil, "", "dev", "task-worker")
	assert.Equal(t, 3, r.code, "no http: the box comes (and needs a terminal): %s", r.out)
	assert.NotContains(t, r.out, "ops never stops it")
}

func TestOps_PickNeedsATerminal(t *testing.T) {
	t.Parallel()
	for _, cmd := range []string{"dev", "run"} {
		f := newCodeFolder(t)
		r := f.run(nil, "", cmd, "pick")
		assert.Equal(t, 2, r.code, r.out)
		assert.Contains(t, r.out, "needs a terminal")
		assert.Empty(t, f.calls())
	}
}
