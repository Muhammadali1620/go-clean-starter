package tools_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// freePorts returns n different ports nothing listens on right now.
func freePorts(t *testing.T, n int) []string {
	t.Helper()
	var out []string
	var ls []net.Listener
	for len(out) < n {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		ls = append(ls, l)
		out = append(out, strconv.Itoa(l.Addr().(*net.TCPAddr).Port))
	}
	for _, l := range ls {
		require.NoError(t, l.Close())
	}
	return out
}

// hasPort reports whether text names port as a whole number.
func hasPort(text, port string) bool {
	return regexp.MustCompile(`(^|[^0-9])` + port + `([^0-9]|$)`).MatchString(text)
}

// envValues reads KEY=value lines.
func envValues(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	out := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(strings.TrimSpace(k), "#") {
			out[k] = v
		}
	}
	return out
}

func readText(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(raw)
}

// The secrets make-env.sh generates (REDIS_PASSWORD only when the local Redis requires one).
var generatedSecrets = []string{"POSTGRES_PASSWORD", "JWT_SECRET", "DEV_PASSWORD", "REDIS_PASSWORD"}

var hex48 = regexp.MustCompile(`^[0-9a-f]{48}$`)

// assertNewProjectFiles checks a new project made with the given ports (db, test, redis, app); out is the
// script's whole output.
func assertNewProjectFiles(t *testing.T, root, target, out string, ports []string) {
	t.Helper()
	// The VS Code tasks and the air config come along; the personal settings do not.
	for _, f := range []string{".vscode/tasks.json", ".air.toml"} {
		_, err := os.Stat(filepath.Join(target, f))
		assert.NoError(t, err, "%s is copied", f)
	}
	scripts, err := filepath.Glob(filepath.Join(root, ".vscode", "scripts", "*.sh"))
	require.NoError(t, err)
	require.NotEmpty(t, scripts)
	for _, s := range scripts {
		info, err := os.Stat(filepath.Join(target, ".vscode", "scripts", filepath.Base(s)))
		if assert.NoError(t, err, "%s is copied", s) {
			assert.NotZero(t, info.Mode().Perm()&0o111, "%s stays executable", s)
		}
	}
	for _, f := range []string{".vscode/settings.json", ".vscode/scripts/docker-stop.sh", ".vscode/scripts/docker-restart.sh"} {
		_, err := os.Stat(filepath.Join(target, f))
		assert.True(t, os.IsNotExist(err), "%s must not be in the project", f)
	}

	// The project-named values.
	example := readText(t, filepath.Join(target, "env", ".env.example"))
	assert.Contains(t, example, "\nPOSTGRES_DB=demo_app_db\n")
	assert.Contains(t, example, "ghcr.io/<owner>/demo_app_app")
	assert.Contains(t, readText(t, filepath.Join(target, "env", "backup.env.example")), "RCLONE_CONFIG_OFFSITE_REMOTE=drive:demo_app-backups\n")
	assert.Contains(t, readText(t, filepath.Join(target, "internal", "core", "config", "config.go")), `DefaultPostgresDB       = "demo_app_db"`)
	server := readText(t, filepath.Join(target, "docker", "docker-compose.yml"))
	for _, name := range []string{"name: demo_app_server", "container_name: demo_app_api", "container_name: demo_app_worker", "container_name: demo_app_db"} {
		assert.Contains(t, server, name)
	}

	// The ports: in every file that names the template's port, the new one and never the old one. The app port
	// is local only: the server's PORT stays 8080.
	files := [][]string{
		{"docker/docker-compose.local.yml", "env/.env.example", "tests/internal/testutil/env_testutil.go", "tests/internal/testutil/lanes_test.go",
			"tests/internal/testutil/lanes_internal_test.go", "README.md", "CONTRIBUTING.md", "AGENTS.md", "DANGEROUS_COMMANDS.md",
			"scripts/new-project.sh", "tests/tools/template_ports_test.go"},
		{"docker/docker-compose.local.yml", "tests/internal/testutil/env_testutil.go", "tests/internal/testutil/lanes_internal_test.go",
			"scripts/test.sh", "README.md", "CONTRIBUTING.md", "AGENTS.md", "scripts/new-project.sh", "tests/tools/template_ports_test.go"},
		{"docker/docker-compose.local.yml", "env/.env.example", "README.md", "AGENTS.md", "scripts/new-project.sh",
			"tests/tools/template_ports_test.go"},
		{"README.md", "AGENTS.md"},
	}
	kitFiles := map[string]bool{"AGENTS.md": true, "DANGEROUS_COMMANDS.md": true}
	for i, list := range files {
		for _, f := range list {
			src := filepath.Join(root, f)
			if kitFiles[f] {
				src = filepath.Join(root, "ai-kit", f)
			}
			raw, err := os.ReadFile(src)
			if os.IsNotExist(err) && kitFiles[f] {
				continue // a template without the kit
			}
			require.NoError(t, err)
			if !hasPort(string(raw), templatePorts[i]) {
				t.Errorf("the template's %s no longer names port %s: update this list", f, templatePorts[i])
				continue
			}
			got := readText(t, filepath.Join(target, f))
			assert.True(t, hasPort(got, ports[i]), "%s names the new port %s", f, ports[i])
			assert.False(t, hasPort(got, templatePorts[i]), "%s still names the template's port %s", f, templatePorts[i])
		}
	}
	// The copies of the script and of templatePorts know the new project's own ports; the server's 8080 and the
	// script's own code stay.
	script := readText(t, filepath.Join(target, "scripts", "new-project.sh"))
	assert.Contains(t, script, fmt.Sprintf("\nT_DB_PORT=%s T_TEST_PORT=%s T_REDIS_PORT=%s T_APP_PORT=%s\n", ports[0], ports[1], ports[2], ports[3]))
	assert.Contains(t, script, "server's PORT stays 8080")
	assert.Contains(t, script, `"$(token DB_PORT)" $DB_FILES`)
	portsTest := readText(t, filepath.Join(target, "tests", "tools", "template_ports_test.go"))
	assert.Contains(t, portsTest, fmt.Sprintf("\nvar templatePorts = []string{%q, %q, %q, %q}\n", ports[0], ports[1], ports[2], ports[3]))
	assert.Contains(t, example, "\nPORT=8080\n", "the server needs 8080: env/.env.example keeps it")
	assert.Contains(t, server, `"8080"`)

	// env/.env: written for this computer, mode 600, random secrets, never printed.
	envPath := filepath.Join(target, "env", ".env")
	info, err := os.Stat(envPath)
	require.NoError(t, err, "env/.env is written")
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	env := envValues(t, envPath)
	for k, want := range map[string]string{"DB_HOST": "localhost", "DB_PORT": ports[0], "REDIS_HOST": "localhost", "REDIS_PORT": ports[2],
		"PORT": ports[3], "POSTGRES_DB": "demo_app_db", "APP_ENV": "development"} {
		assert.Equal(t, want, env[k], k)
	}
	assert.Contains(t, env["CORS_ALLOW_ORIGINS"], "http://localhost:"+ports[3])
	for _, k := range generatedSecrets {
		assert.Regexp(t, hex48, env[k], "%s is a random local value", k)
		assert.NotContains(t, out, env[k], "%s is never printed", k)
	}
	assert.NotContains(t, out, "dev_only", "no default secret either")
}

// The template's tasks: every task runs an ops command (or a docker helper of .vscode/scripts); English only;
// no git pull; dev all and dev pick are there.
func TestNewProject_TaskCommandsCallOps(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	raw := readText(t, filepath.Join(root, ".vscode", "tasks.json"))
	var lines []string
	for _, l := range strings.Split(raw, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "//") {
			lines = append(lines, l)
		}
	}
	var doc struct {
		Tasks []struct {
			Label   string `json:"label"`
			Command string `json:"command"`
		} `json:"tasks"`
	}
	require.NoError(t, json.Unmarshal([]byte(strings.Join(lines, "\n")), &doc), "tasks.json is JSON once its // lines are dropped")
	require.NotEmpty(t, doc.Tasks)
	dispatch := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^([a-z][a-z0-9-]*)\) cmd_`).FindAllStringSubmatch(readText(t, filepath.Join(root, "ops")), -1) {
		dispatch[m[1]] = true
	}
	commands := map[string]bool{}
	labels := map[string]bool{}
	for _, task := range doc.Tasks {
		assert.False(t, labels[task.Label], "task label %q twice", task.Label)
		labels[task.Label] = true
		commands[task.Command] = true
		if rest, ok := strings.CutPrefix(task.Command, "./ops "); ok {
			assert.True(t, dispatch[strings.Fields(rest)[0]], "task %q runs an unknown ops command: %s", task.Label, task.Command)
			continue
		}
		script, ok := strings.CutPrefix(task.Command, ".vscode/scripts/docker-")
		if assert.True(t, ok, "task %q must run ./ops (or a .vscode/scripts/docker-*.sh helper): %s", task.Label, task.Command) {
			info, err := os.Stat(filepath.Join(root, ".vscode", "scripts", "docker-"+script))
			if assert.NoError(t, err, task.Command) {
				assert.NotZero(t, info.Mode().Perm()&0o111, "%s is executable", task.Command)
			}
		}
	}
	for _, want := range []string{"./ops dev", "./ops dev all", "./ops dev pick", "./ops migrate", "./ops test"} {
		assert.True(t, commands[want], "a task runs %s", want)
	}
	texts := map[string]string{"tasks.json": raw}
	scripts, err := filepath.Glob(filepath.Join(root, ".vscode", "scripts", "*.sh"))
	require.NoError(t, err)
	for _, s := range scripts {
		texts[filepath.Base(s)] = readText(t, s)
		out, err := exec.Command("bash", "-n", s).CombinedOutput()
		assert.NoError(t, err, "%s parses: %s", s, out)
	}
	for name, text := range texts {
		for i, r := range text {
			if r > 127 {
				t.Errorf("%s: a non-ASCII character at byte %d (English only)", name, i)
				break
			}
		}
		assert.NotContains(t, text, "git pull", name)
		assert.NotContains(t, text, "zshrc", name)
	}
}

// runNewProject runs the script and returns its exit code and output.
func runNewProject(t *testing.T, target string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{"scripts/new-project.sh", target, "example.com/acme/demo_app"}, args...)...)
	cmd.Dir = repoRoot(t)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	var ee *exec.ExitError
	require.ErrorAs(t, err, &ee, "%s", out)
	return ee.ExitCode(), string(out)
}

// A port something listens on right now is refused, naming the flag; nothing is copied.
func TestNewProject_ListeningPortRefused(t *testing.T) {
	t.Parallel()
	for i, flag := range []string{"--db-port", "--test-port", "--redis-port", "--app-port"} {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		busy := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
		ports := freePorts(t, 4)
		ports[i] = busy
		target := filepath.Join(t.TempDir(), "demo")
		code, out := runNewProject(t, target, "--db-port", ports[0], "--test-port", ports[1], "--redis-port", ports[2], "--app-port", ports[3])
		require.NoError(t, l.Close())
		assert.Equal(t, 2, code, out)
		assert.Contains(t, out, "port "+busy+" ("+flag+") is in use", flag)
		_, err = os.Stat(target)
		assert.True(t, os.IsNotExist(err), "%s: nothing is created", flag)
	}
}

func TestNewProject_BadPortsRefused(t *testing.T) {
	t.Parallel()
	ports := freePorts(t, 4)
	for _, c := range []struct {
		args []string
		msg  string
	}{
		{[]string{"--db-port", "abc"}, "invalid port for --db-port: abc"},
		{[]string{"--app-port", "80"}, "invalid port for --app-port: 80"},
		{[]string{"--redis-port", "70000"}, "invalid port for --redis-port: 70000"},
		{[]string{"--test-port", "05445"}, "invalid port for --test-port: 05445"},
		{[]string{"--db-port", ports[0], "--test-port", ports[0], "--redis-port", ports[1], "--app-port", ports[2]}, "port " + ports[0] + " is given twice (--test-port)"},
		{[]string{"--db-port"}, "usage:"},
	} {
		target := filepath.Join(t.TempDir(), "demo")
		code, out := runNewProject(t, target, c.args...)
		assert.Equal(t, 2, code, "%v: %s", c.args, out)
		assert.Contains(t, out, c.msg, "%v", c.args)
		_, err := os.Stat(target)
		assert.True(t, os.IsNotExist(err), "%v: nothing is created", c.args)
	}
}

// makeEnvFolder is a project folder with the template's env/.env.example and the given local compose file.
func makeEnvFolder(t *testing.T, compose string) string {
	t.Helper()
	root := repoRoot(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "env"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "docker"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "env", ".env.example"), []byte(readText(t, filepath.Join(root, "env", ".env.example"))), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker", "docker-compose.local.yml"), []byte(compose), 0o644))
	return dir
}

func runMakeEnv(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("bash", append([]string{filepath.Join(repoRoot(t), "scripts", "make-env.sh")}, args...)...).CombinedOutput()
	require.NoError(t, err, "%s", out)
	return string(out)
}

func templateCompose(t *testing.T) string {
	t.Helper()
	return readText(t, filepath.Join(repoRoot(t), "docker", "docker-compose.local.yml"))
}

// Two runs give different secrets; the output names the variables, never a value.
func TestMakeEnv_SecretsRandomAndNeverPrinted(t *testing.T) {
	t.Parallel()
	a, b := makeEnvFolder(t, templateCompose(t)), makeEnvFolder(t, templateCompose(t))
	outA, outB := runMakeEnv(t, a, "--app-port", "8091"), runMakeEnv(t, b)
	envA, envB := envValues(t, filepath.Join(a, "env", ".env")), envValues(t, filepath.Join(b, "env", ".env"))
	for _, k := range generatedSecrets {
		assert.Regexp(t, hex48, envA[k], k)
		assert.NotEqual(t, envA[k], envB[k], "%s differs between two runs", k)
		for _, out := range []string{outA, outB} {
			assert.NotContains(t, out, envA[k], k)
			assert.NotContains(t, out, envB[k], k)
		}
	}
	assert.Equal(t, "8091", envA["PORT"])
	assert.Equal(t, "8080", envB["PORT"])
	assert.Contains(t, outA, "random POSTGRES_PASSWORD, JWT_SECRET, DEV_PASSWORD, REDIS_PASSWORD")
	for _, dir := range []string{a, b} {
		info, err := os.Stat(filepath.Join(dir, "env", ".env"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		leftovers, err := filepath.Glob(filepath.Join(dir, "env", ".env.make-env.*"))
		require.NoError(t, err)
		assert.Empty(t, leftovers, "no temporary file is left")
	}
}

// An existing env/.env is never touched.
func TestMakeEnv_ExistingEnvUntouched(t *testing.T) {
	t.Parallel()
	dir := makeEnvFolder(t, templateCompose(t))
	path := filepath.Join(dir, "env", ".env")
	content := []byte("POSTGRES_PASSWORD=mine\nJWT_SECRET=also-mine\n")
	require.NoError(t, os.WriteFile(path, content, 0o640))
	before := sha256.Sum256(content)
	out := runMakeEnv(t, dir)
	assert.Contains(t, out, "env/.env exists: left as it is")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, sha256.Sum256(after))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm(), "not even its mode changes")
}

// REDIS_PASSWORD is random only when the local Redis requires one: the template's compose passes it to
// --requirepass; without that line it stays empty.
func TestMakeEnv_RedisPasswordFollowsRequirepass(t *testing.T) {
	t.Parallel()
	compose := templateCompose(t)
	const requirepass = `--requirepass \"$${REDIS_PASSWORD:-}\"`
	require.Contains(t, compose, requirepass, "the local Redis requires the REDIS_PASSWORD of env/.env (make-env.sh reads this)")

	with := makeEnvFolder(t, compose)
	runMakeEnv(t, with)
	assert.Regexp(t, hex48, envValues(t, filepath.Join(with, "env", ".env"))["REDIS_PASSWORD"])

	without := makeEnvFolder(t, strings.Replace(compose, " "+requirepass, "", 1))
	out := runMakeEnv(t, without)
	env := envValues(t, filepath.Join(without, "env", ".env"))
	v, ok := env["REDIS_PASSWORD"]
	assert.True(t, ok)
	assert.Empty(t, v, "no requirepass: no password")
	assert.Regexp(t, hex48, env["JWT_SECRET"], "the other secrets still are")
	assert.NotContains(t, out, "REDIS_PASSWORD")
}
