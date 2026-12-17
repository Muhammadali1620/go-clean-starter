package tools_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scripts/new-project.sh into a temporary folder: the copy builds, vets and passes its static
// guards; no placeholder name is left; no secret file is copied; the kit is in place (when this
// template has one) and its ignore block is gone.
func TestNewProject_CopyBuildsAndIsClean(t *testing.T) {
	root := repoRoot(t)
	target := filepath.Join(t.TempDir(), "demo")
	run := func(dir string, name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s %s:\n%s", name, strings.Join(args, " "), out)
		return string(out)
	}
	out := run(root, "bash", "scripts/new-project.sh", target, "example.com/acme/demo_app", "--db-port", "5463", "--test-port", "5465")
	t.Log(out)

	// No placeholder name and no secret.
	var leftovers []string
	require.NoError(t, filepath.WalkDir(target, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(target, p)
		if d.IsDir() {
			if rel == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		for _, denied := range []string{"env/.env", "env/.env.local", "firebase-adminsdk.json"} {
			assert.NotEqual(t, denied, filepath.ToSlash(rel), "a secret file was copied")
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if bytes.Contains(raw, []byte("new_project")) {
			leftovers = append(leftovers, rel)
		}
		return nil
	}))
	assert.Empty(t, leftovers, "files that still name new_project")
	for _, gone := range []string{"ai-kit", ".volumes", "tmp", "uploads"} {
		_, err := os.Stat(filepath.Join(target, gone))
		assert.True(t, os.IsNotExist(err), "%s must not be copied", gone)
	}
	goMod, err := os.ReadFile(filepath.Join(target, "go.mod"))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(goMod), "module example.com/acme/demo_app\n"))
	compose, err := os.ReadFile(filepath.Join(target, "docker", "docker-compose.local.yml"))
	require.NoError(t, err)
	assert.Contains(t, string(compose), "name: demo_app")
	assert.Contains(t, string(compose), "demo_app_db_test")
	assert.Contains(t, string(compose), "127.0.0.1:5463:5432")
	assert.Contains(t, string(compose), "127.0.0.1:5465:5432")
	_, err = os.Stat(filepath.Join(target, ".git"))
	assert.NoError(t, err, "git init ran")

	gitignore, err := os.ReadFile(filepath.Join(target, ".gitignore"))
	require.NoError(t, err)
	assert.NotContains(t, string(gitignore), "ai-kit", "the kit's ignore block is removed")
	if _, err := os.Stat(filepath.Join(root, "ai-kit")); err == nil {
		for _, kit := range []string{"CLAUDE.md", "planning/README.md", "planning/ROLE.md", "planning/STATE.md",
			"planning/tasks/TEMPLATE.md", ".claude/commands/architect.md"} {
			_, err := os.Stat(filepath.Join(target, kit))
			assert.NoError(t, err, "kit file %s", kit)
		}
		tasks, _ := filepath.Glob(filepath.Join(target, "planning", "tasks", "*.md"))
		assert.Len(t, tasks, 1, "only the task template, never the template's own task history")
		_, err = os.Stat(filepath.Join(target, "private-words.txt"))
		assert.True(t, os.IsNotExist(err), "the private word list stays private")
	}

	// The copy builds, vets (tests included) and passes its static guards.
	run(target, "go", "build", "./...")
	run(target, "go", "vet", "./...")
	run(target, "go", "test", "-count=1", "-timeout", "10m", "./tests/")

	// The server kit comes along: ./ops and the backup script stay executable, ./ops runs and reads the new
	// project's own names, the server compose file is the renamed one.
	for _, exe := range []string{"ops", "docker/backup/backup.sh"} {
		info, err := os.Stat(filepath.Join(target, exe))
		require.NoError(t, err, exe)
		assert.NotZero(t, info.Mode().Perm()&0o111, "%s is executable", exe)
	}
	help := run(target, "./ops", "help")
	assert.Contains(t, help, "server-update")
	logs := run(target, "bash", "-c", "./ops logs nope 2>&1 || true")
	assert.Contains(t, logs, "demo_app_db_local demo_app_db_test demo_app_redis_local", "ops reads the renamed compose project")
	server, err := os.ReadFile(filepath.Join(target, "docker", "docker-compose.yml"))
	require.NoError(t, err)
	assert.Contains(t, string(server), "name: demo_app_server")
	_, err = os.Stat(filepath.Join(target, "env", "backup.env.example"))
	assert.NoError(t, err, "the backup env example is copied")
}
