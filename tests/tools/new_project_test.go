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
// guards; no placeholder name is left; no secret file is copied (env/.env is written, never copied); the
// VS Code tasks and .air.toml come along, .vscode/settings.json does not; the names follow <short>; the
// four ports are in every file that names them; the kit is in place (when this template has one) and its
// ignore block is gone.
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
	ports := freePorts(t, 4)
	dbPort, testPort, redisPort, appPort := ports[0], ports[1], ports[2], ports[3]
	out := run(root, "bash", "scripts/new-project.sh", target, "example.com/acme/demo_app", "--db-port", dbPort, "--test-port", testPort,
		"--redis-port", redisPort, "--app-port", appPort)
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
		for _, denied := range []string{"env/.env.local", "firebase-adminsdk.json", ".vscode/settings.json", ".vscode/tasks.json.bak-2026-12-20"} {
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
	assert.Contains(t, string(compose), "127.0.0.1:"+dbPort+":5432")
	assert.Contains(t, string(compose), "127.0.0.1:"+testPort+":5432")
	assert.Contains(t, string(compose), "127.0.0.1:"+redisPort+":6379")
	_, err = os.Stat(filepath.Join(target, ".git"))
	assert.NoError(t, err, "git init ran")

	gitignore, err := os.ReadFile(filepath.Join(target, ".gitignore"))
	require.NoError(t, err)
	assert.NotContains(t, string(gitignore), "ai-kit", "the kit's ignore block is removed")
	if _, err := os.Stat(filepath.Join(root, "ai-kit")); err == nil {
		for _, kit := range newProjectKitFiles {
			_, err := os.Stat(filepath.Join(target, kit))
			assert.NoError(t, err, "kit file %s", kit)
		}
		// The guides and the agent setup facts speak about any project: copied as they are, byte for byte.
		for _, guide := range []string{"planning/KIT_GUIDE.md", "planning/KIT_GUIDE.ru.md", "planning/AGENT_SETUP.md"} {
			want, err := os.ReadFile(filepath.Join(root, "ai-kit", guide))
			require.NoError(t, err)
			got, err := os.ReadFile(filepath.Join(target, guide))
			require.NoError(t, err)
			assert.Equal(t, string(want), string(got), "%s is copied as it is", guide)
		}
		tasks, err := os.ReadDir(filepath.Join(target, "planning", "tasks"))
		require.NoError(t, err)
		var taskNames []string
		for _, e := range tasks {
			taskNames = append(taskNames, e.Name())
		}
		assert.Equal(t, []string{"TEMPLATE.md"}, taskNames, "only the task template, never the template's own task history")
		for _, private := range []string{"private-words.txt", "sync.sh"} {
			_, err = os.Stat(filepath.Join(target, private))
			assert.True(t, os.IsNotExist(err), "%s stays in the kit", private)
		}
		assert.Empty(t, kitFilesLeftOut(t, filepath.Join(root, "ai-kit"), target), "kit files the new project did not get")

		// AGENTS.md: the rules, with the new ports, under the size cap; CLAUDE.md: thin and importing it.
		for _, rules := range []string{filepath.Join(root, "ai-kit", "AGENTS.md"), filepath.Join(target, "AGENTS.md")} {
			info, err := os.Stat(rules)
			require.NoError(t, err)
			assert.LessOrEqual(t, info.Size(), int64(20000), "%s is at most 20,000 bytes", rules)
		}
		agents, err := os.ReadFile(filepath.Join(target, "AGENTS.md"))
		require.NoError(t, err)
		for _, port := range ports {
			assert.Contains(t, string(agents), port, "AGENTS.md names the new port")
		}
		for _, port := range templatePorts {
			assert.False(t, hasPort(string(agents), port), "AGENTS.md still names the template's port %s", port)
		}
		role, err := os.ReadFile(filepath.Join(target, "planning", "ROLE.md"))
		require.NoError(t, err)
		assert.Contains(t, string(role), "- **Environment.** Local containers `demo_app_db_local` (dev PostgreSQL, 127.0.0.1:"+dbPort+
			"), `demo_app_db_test` (test PostgreSQL, 127.0.0.1:"+testPort+"), `demo_app_redis_local` (Redis, 127.0.0.1:"+redisPort+
			"); the API on :"+appPort+" under air", "the ROLE.md facts name the local environment")
		claude, err := os.ReadFile(filepath.Join(target, "CLAUDE.md"))
		require.NoError(t, err)
		assert.LessOrEqual(t, len(claude), 1000, "CLAUDE.md is thin")
		assert.Contains(t, strings.Split(string(claude), "\n"), "@AGENTS.md", "CLAUDE.md imports AGENTS.md")

		// The project commits its kit (the template's ignore block is gone), never the private list.
		public := strings.Split(run(target, "git", "ls-files", "-co", "--exclude-standard"), "\n")
		for _, kit := range newProjectKitFiles {
			assert.Contains(t, public, kit, "the project can commit %s", kit)
		}
		assert.NotContains(t, public, "private-words.txt")

		// Nothing private: no word of the kit's private list in any file of the project.
		if raw, err := os.ReadFile(filepath.Join(root, "ai-kit", "private-words.txt")); err == nil {
			var words []string
			for _, line := range strings.Split(string(raw), "\n") {
				if w := strings.ToLower(strings.TrimSpace(line)); w != "" && !strings.HasPrefix(w, "#") {
					words = append(words, w)
				}
			}
			var hits []string
			require.NoError(t, filepath.WalkDir(target, func(p string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() {
					if d.Name() == ".git" {
						return filepath.SkipDir
					}
					return nil
				}
				rel, _ := filepath.Rel(target, p)
				if filepath.ToSlash(rel) == "tests/private_words_guard_test.go" {
					return nil // it spells the public markers; the template's guard skips it too
				}
				body, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				lower := strings.ToLower(string(body))
				for _, w := range words {
					if strings.Contains(lower, w) {
						hits = append(hits, rel)
					}
				}
				return nil
			}))
			assert.Empty(t, hits, "files of the new project with a private word")
		}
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
	assertNewProjectFiles(t, root, target, out, ports)
	run(target, "./ops", "status")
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

// newProjectKitFiles are the kit files a new project gets (when the template has its kit): the rules, the
// planning files, both guides and the agent setup facts, and every agent's form of the architect and kit-help
// commands and of the dangerous-command rules.
var newProjectKitFiles = []string{"AGENTS.md", "CLAUDE.md", "DANGEROUS_COMMANDS.md", "planning/README.md", "planning/ROLE.md",
	"planning/STATE.md", "planning/ANTIGRAVITY.md", "planning/CODEX.md", "planning/KIT_GUIDE.md", "planning/KIT_GUIDE.ru.md",
	"planning/AGENT_SETUP.md", "planning/tasks/TEMPLATE.md", ".claude/commands/architect.md", ".claude/commands/kit-help.md", ".claude/settings.json",
	".agent/workflows/architect.md", ".agent/workflows/kit-help.md", ".agents/skills/architect/SKILL.md",
	".agents/skills/architect/agents/openai.yaml", ".agents/skills/kit-help/SKILL.md", ".agents/skills/kit-help/agents/openai.yaml",
	".codex/rules/dangerous.rules"}

// kitFilesLeftOut returns the kit's files (under kit) that have no counterpart in the project: every
// file but the kit's git folder, its private word list, its generator and the template's task history
// (planning/tasks/ except TEMPLATE.md).
func kitFilesLeftOut(t *testing.T, kit, target string) []string {
	t.Helper()
	var missing []string
	require.NoError(t, filepath.WalkDir(kit, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(kit, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case rel == "private-words.txt", rel == "sync.sh", d.Name() == "settings.local.json":
			return nil
		case strings.HasPrefix(rel, "planning/tasks/") && rel != "planning/tasks/TEMPLATE.md":
			return nil
		}
		if _, err := os.Stat(filepath.Join(target, filepath.FromSlash(rel))); err != nil {
			missing = append(missing, rel)
		}
		return nil
	}))
	return missing
}
