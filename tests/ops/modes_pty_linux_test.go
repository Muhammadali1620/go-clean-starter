package ops_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pick on a real terminal: the numbered list of the serving modes (http, task-worker, scheduler, bot); the
// person types numbers separated by spaces, or all.
func TestOpsPTY_Pick(t *testing.T) {
	t.Parallel()
	air := func(v string) []string { return []string{stub("air", "--", "-mode="+v)} }
	cases := []struct {
		answer  string
		careful bool // a task-worker or scheduler is chosen: one yellow box
		code    int
		want    []string
		msg     string
	}{
		{"1 3", true, 0, air("http,scheduler"), ""},
		{"3 1", true, 0, air("scheduler,http"), ""},
		{"4", false, 0, air("bot"), ""},
		{" 1  4 ", false, 0, air("http,bot"), ""},
		{"all", true, 0, air("all"), ""},
		{"", false, 4, nil, "Cancelled"},
		{"   ", false, 4, nil, "Cancelled"},
		{"9", false, 2, nil, "no mode number 9 (1-4)"},
		{"0", false, 2, nil, "no mode number 0 (1-4)"},
		{"01", false, 2, nil, "no mode number 01"},
		{"x", false, 2, nil, "no mode number x"},
		{"1 1", false, 2, nil, "number 1 twice"},
		{"all 1", false, 2, nil, "all stands alone"},
		{"1 all", false, 2, nil, "all stands alone"},
		{"1,2", false, 2, nil, "type mode numbers separated by spaces"},
		{"12345", false, 2, nil, "no mode number 12345"},
	}
	for _, c := range cases {
		f := newCodeFolder(t)
		p := f.startPTY(t, nil, "dev", "pick")
		p.waitFor("Choose the modes (numbers separated by spaces, or all; Enter cancels):")
		p.waitFor("  4) bot")
		p.waitFor("Modes: ")
		p.send(c.answer)
		if c.careful {
			p.waitFor("Type yes to go on")
			p.send("yes")
		}
		require.Equal(t, c.code, p.wait(), "answer %q: %s", c.answer, p.out.String())
		if c.msg != "" {
			assert.Contains(t, p.out.String(), c.msg, "answer %q", c.answer)
		}
		assert.Equal(t, c.want, f.calls(), "answer %q", c.answer)
	}

	// ./ops run without a value asks the same way.
	f := newCodeFolder(t)
	p := f.startPTY(t, nil, "run")
	p.waitFor("Modes: ")
	p.send("1")
	require.Equal(t, 0, p.wait(), p.out.String())
	assert.Equal(t, []string{stub("go", "run", "./cmd/app", "-mode", "http")}, f.calls())
}

// A task-worker and a scheduler in one choice ask ONCE: one box naming both.
func TestOpsPTY_OneConfirmForWorkerAndScheduler(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"task-worker,scheduler", "http,scheduler,task-worker", "all"} {
		f := newCodeFolder(t)
		p := f.startPTY(t, nil, "dev", value)
		p.waitFor("Type yes to go on")
		p.send("yes")
		require.Equal(t, 0, p.wait(), p.out.String())
		out := p.out.String()
		assert.Equal(t, 1, strings.Count(out, "| CAREFUL"), "%s: one box: %s", value, out)
		assert.Equal(t, 1, strings.Count(out, "Type yes to go on"), "%s: one question", value)
		assert.Contains(t, out, "task-worker: runs the waiting background tasks.", value)
		assert.Contains(t, out, "scheduler: enqueues the periodic tasks.", value)
		assert.Contains(t, out, "a real task-worker and scheduler", value)
		if value == "all" {
			assert.Contains(t, out, "only if they can run here", value)
		}
		assert.Equal(t, []string{stub("air", "--", "-mode="+value)}, f.calls())
	}
}
