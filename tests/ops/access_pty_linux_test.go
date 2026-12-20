//go:build linux

package ops_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// passwordStub replaces go (or docker): it records its argv and whether its stdin is a terminal, dumps
// its environment, and for the create-super-admin call reads one line from stdin like the app's
// password prompt does.
const passwordStub = `#!/usr/bin/env bash
line=$(basename "$0")
for a in "$@"; do line="$line [$a]"; done
printf '%s\n' "$line" >>"$STUB_LOG"
case " $* " in
*create-super-admin*)
	if [ -t 0 ]; then echo "stdin=terminal" >>"$STUB_LOG"; else echo "stdin=not-a-terminal" >>"$STUB_LOG"; fi
	env >"$STUB_LOG.env"
	printf 'Password (not shown): ' >&2
	IFS= read -r answer
	printf '%s\n' "$answer" >"$STUB_LOG.answer"
	;;
esac
exit 0
`

// TestOpsPTY_SuperAdminPasswordOnlyThroughTheTerminal: after the confirmation, ops hands the terminal
// itself to the app (go run locally, docker compose run without -T on the server): the app
// reads the password from that terminal. The password is never in ops's command line, the program's
// argv, its environment or ops's printed "->" line. This file goes with the access module.
func TestOpsPTY_SuperAdminPasswordOnlyThroughTheTerminal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		folder folderKind
		tool   string
		want   string
	}{
		{"create-super-admin", codeFolder, "go", stub("go", "run", "./cmd/app", "-mode", "create-super-admin")},
		{"server-create-super-admin", serverFolder, "docker",
			stub("docker", "compose", "--env-file", "env/.env", "-f", srvCompose, "run", "--rm", "--entrypoint", "./app", "migrator", "-mode=create-super-admin")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := cmdCase{folder: c.folder}.fixture(t)
			writeFile(t, filepath.Join(f.stubs, c.tool), passwordStub, 0o755)
			const marker = "SaOpsMarker7pw"

			p := f.startPTY(t, nil, c.name)
			p.waitFor("Type yes to go on")
			p.send("yes")
			p.waitFor("Password (not shown): ")
			p.send(marker)
			require.Equal(t, 0, p.wait(), p.out.String())

			calls := f.calls()
			assert.Equal(t, []string{c.want, "stdin=terminal"}, calls, "the program runs on the terminal, with exactly these arguments")
			answer, err := os.ReadFile(f.log + ".answer")
			require.NoError(t, err)
			assert.Equal(t, marker+"\n", string(answer), "the password reached the program through its terminal")
			env, err := os.ReadFile(f.log + ".env")
			require.NoError(t, err)
			assert.NotContains(t, string(env), marker, "never in the environment")
			for _, call := range calls {
				assert.NotContains(t, call, marker, "never in the argv")
			}
			for _, l := range strings.Split(p.out.String(), "\n") {
				if strings.Contains(l, "-> ") {
					assert.NotContains(t, l, marker, "never in ops's printed command")
				}
			}
		})
	}
}
