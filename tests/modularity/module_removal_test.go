// Package modularity builds the template once per optional module removed, exactly as
// MODULARITY.md says: delete the listed paths and the module's marked blocks, regenerate the
// container, build and vet; then the copy is gofmt-clean, its guards pass, ./ops still parses and
// runs, and the server compose file still validates. A module that leaves anything behind (a
// dangling import, a generated reference, a block of its own in a file the list forgot) fails here.
package modularity_test

import (
	"bufio"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/joho/godotenv"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

// removals reads the ```removals block of MODULARITY.md: "name: path path ... block:path ...". A
// "block:" entry names a file whose "<comment> >>> module: <name>" ... "<comment> <<< module: <name>"
// blocks are deleted (name: every part of the removal's name, split at +).
func removals(t *testing.T, root string) map[string][]string {
	t.Helper()
	f, err := os.Open(filepath.Join(root, "MODULARITY.md"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := map[string][]string{}
	in := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "```removals":
			in = true
		case in && line == "```":
			in = false
		case in && line != "":
			name, paths, ok := strings.Cut(line, ":")
			if !ok {
				t.Fatalf("bad removals line %q", line)
			}
			out[strings.TrimSpace(name)] = strings.Fields(paths)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// copyTree copies the repository's tracked and untracked-but-not-ignored files into dst.
func copyTree(t *testing.T, root, dst string) {
	t.Helper()
	out, err := exec.Command("git", "-C", root, "ls-files", "-co", "--exclude-standard", "-z").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	for _, rel := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		if rel == "" {
			continue
		}
		src := filepath.Join(root, rel)
		info, err := os.Lstat(src)
		if err != nil || !info.Mode().IsRegular() {
			continue // deleted in the working tree, or a link
		}
		raw, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, raw, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
}

func run(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	return runWith(t, nil, dir, name, args...)
}

// runWith is run with extra environment entries for this one child. They may hold a password: a failure
// names the command, never the environment.
func runWith(t *testing.T, env []string, dir string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GOFLAGS=-mod=mod"), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s in %s: %v\n%s", name, strings.Join(args, " "), dir, err, out)
	}
	return string(out)
}

// databaseEnv returns the settings the tests of the tree at root log in to the test PostgreSQL with, as KEY=value
// entries, with the harness's precedence: the process environment, env/.env.local, env/.env. A copy of the tree
// has no env files (git ignores them), so its own tests would use the default password. Unset ones are left out.
func databaseEnv(t *testing.T, root string) []string {
	t.Helper()
	values := map[string]string{}
	for _, file := range []string{".env", ".env.local"} { // the later one wins
		read, err := godotenv.Read(filepath.Join(root, "env", file))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatalf("env/%s could not be parsed", file) // never its content
		}
		maps.Copy(values, read)
	}
	var out []string
	for _, key := range []string{"POSTGRES_USER", "POSTGRES_PASSWORD", "POSTGRES_DB"} {
		if v, ok := os.LookupEnv(key); ok {
			values[key] = v
		}
		if v, ok := values[key]; ok {
			out = append(out, key+"="+v)
		}
	}
	return out
}

// The removals' copies get the database settings of this tree, and nothing else of its env files.
func TestDatabaseEnv_FollowsTheHarnessPrecedence(t *testing.T) {
	for _, key := range []string{"POSTGRES_USER", "POSTGRES_PASSWORD", "POSTGRES_DB"} {
		t.Setenv(key, "") // restored at the end; unset below
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	check := func(what string, want ...string) {
		t.Helper()
		if got := databaseEnv(t, root); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "env", name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check("no env files")
	if err := os.Mkdir(filepath.Join(root, "env"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(".env", "POSTGRES_USER=u\nPOSTGRES_PASSWORD='file$1'\nJWT_SECRET=never\n")
	check("env/.env", "POSTGRES_USER=u", "POSTGRES_PASSWORD=file$1")
	write(".env.local", "POSTGRES_PASSWORD=local\n")
	check("env/.env.local wins", "POSTGRES_USER=u", "POSTGRES_PASSWORD=local")
	t.Setenv("POSTGRES_PASSWORD", "process")
	check("the process environment wins", "POSTGRES_USER=u", "POSTGRES_PASSWORD=process")
}

// markerOf returns the module a marker line opens or closes ("" for any other line).
func markerOf(line string) (name string, open bool) {
	l := strings.TrimSpace(line)
	for _, prefix := range []string{"# ", "// ", "-- "} {
		rest, ok := strings.CutPrefix(l, prefix)
		if !ok {
			continue
		}
		if n, ok := strings.CutPrefix(rest, ">>> module: "); ok {
			return strings.TrimSpace(n), true
		}
		if n, ok := strings.CutPrefix(rest, "<<< module: "); ok {
			return strings.TrimSpace(n), false
		}
	}
	return "", false
}

// stripBlocks deletes the blocks of the given modules from text, markers included; it returns how
// many it deleted. A block that does not close, or one inside another, is an error.
func stripBlocks(t *testing.T, file, text string, modules map[string]bool) (string, int) {
	t.Helper()
	var out []string
	open, n := "", 0
	for i, line := range strings.Split(text, "\n") {
		name, opens := markerOf(line)
		switch {
		case name != "" && opens:
			if open != "" {
				t.Fatalf("%s line %d: block %s opens inside block %s", file, i+1, name, open)
			}
			open = name
			if modules[name] {
				n++
				continue
			}
		case name != "":
			if name != open {
				t.Fatalf("%s line %d: block %s closes, %q is open", file, i+1, name, open)
			}
			open = ""
			if modules[name] {
				continue
			}
		case modules[open]:
			continue
		}
		out = append(out, line)
	}
	if open != "" {
		t.Fatalf("%s: block %s does not close", file, open)
	}
	return strings.Join(out, "\n"), n
}

// leftBlocks returns the files of dir that still hold a block of one of the modules.
func leftBlocks(t *testing.T, dir string, modules map[string]bool) []string {
	t.Helper()
	var left []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if name, opens := markerOf(line); opens && modules[name] {
				rel, _ := filepath.Rel(dir, p)
				left = append(left, rel)
				break
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return left
}

// fullSuiteRemovals are the trees that run their whole test suite, not only the guards: the optional modules
// most of the code and the tests lean on (access, and auth with media), and the WebSocket module.
// fullSuiteTimeout bounds each run.
var fullSuiteRemovals = map[string]bool{"access": true, "ws": true, "auth+access+media+ws": true}

const fullSuiteTimeout = "30m"

// composeEnv is a stand-in env/.env for validating the server compose file (names only matter).
const composeEnv = "POSTGRES_USER=u\nPOSTGRES_PASSWORD=p\nPOSTGRES_DB=d\nREDIS_PASSWORD=r\n" +
	"OPS_IMAGE=registry.example.com/acme/app\nOPS_DOMAIN=api.example.com\n"

func TestModuleRemoval_EveryOptionalModuleLeavesNothingBehind(t *testing.T) {
	root := repoRoot(t)
	list := removals(t, root)
	for _, want := range []string{"bot", "worker", "worker+redis", "firebase", "media", "backups", "alert", "alert+backups",
		"access", "ws", "auth+access+media+ws"} {
		if _, ok := list[want]; !ok {
			t.Fatalf("MODULARITY.md lists no removal for %s", want)
		}
	}
	for name, paths := range list {
		// One removal at a time: each compiles the whole tree, and five at once came close to the
		// gate's memory ceiling.
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			copyTree(t, root, dir)
			modules := map[string]bool{}
			for _, m := range strings.Split(name, "+") {
				modules[m] = true
			}
			composeTouched := false
			for _, p := range paths {
				if file, ok := strings.CutPrefix(p, "block:"); ok {
					full := filepath.Join(dir, filepath.FromSlash(file))
					raw, err := os.ReadFile(full)
					if err != nil {
						t.Fatalf("MODULARITY.md lists block:%s, which cannot be read: %v", file, err)
					}
					text, n := stripBlocks(t, file, string(raw), modules)
					if n == 0 {
						t.Fatalf("MODULARITY.md lists block:%s, which holds no block of %s", file, name)
					}
					if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
						t.Fatal(err)
					}
					composeTouched = composeTouched || file == "docker/docker-compose.yml"
					continue
				}
				full := filepath.Join(dir, filepath.FromSlash(strings.TrimSuffix(p, "/")))
				if _, err := os.Stat(full); err != nil {
					t.Fatalf("MODULARITY.md lists %s, which does not exist", p)
				}
				if err := os.RemoveAll(full); err != nil {
					t.Fatal(err)
				}
			}
			if left := leftBlocks(t, dir, modules); len(left) > 0 {
				t.Fatalf("blocks of %s left in files MODULARITY.md does not list: %v", name, left)
			}
			run(t, dir, "go", "run", "./cmd/tools/digen")
			run(t, dir, "go", "build", "./...")
			run(t, dir, "go", "vet", "./...")
			if out := run(t, dir, "bash", "-c", `git init -q && git add -A && git ls-files -z -co --exclude-standard '*.go' | xargs -0 gofmt -l`); strings.TrimSpace(out) != "" {
				t.Fatalf("the tree without %s is not gofmt-clean:\n%s", name, out)
			}
			// The guards (tests/*_test.go, run in the copy with its own git index).
			run(t, dir, "go", "test", "-count=1", "./tests")
			if fullSuiteRemovals[name] {
				// The whole suite of the stripped tree (its swagger regenerated first: the removed module's
				// routes leave the contract). Plain go test: this runs inside the gate, which holds the shared
				// lock already (scripts/test.sh here would wait for itself). tests/modularity is left out (it
				// would strip the copy again).
				run(t, dir, "bash", "scripts/swagger.sh")
				// The copy has no env files: its tests get this tree's database settings.
				runWith(t, databaseEnv(t, root), dir, "bash", "-c", "go test -count=1 -timeout "+fullSuiteTimeout+
					` $(go list ./... | grep -v '/tests/modularity$') -args -test.timeout=`+fullSuiteTimeout)
			}
			// ./ops still parses and runs its help.
			run(t, dir, "bash", "-n", "ops")
			run(t, dir, "./ops", "help")
			if composeTouched {
				// A stand-in env/.env (the app parts' env_file must exist) and an empty env/backup.env (the
				// backup's env_file, when the tree keeps the backups module: a real one is never in the
				// repository); validation only: nothing is created (no container, network or volume).
				env := filepath.Join(dir, "env", ".env")
				if err := os.WriteFile(env, []byte(composeEnv), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "env", "backup.env"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				run(t, dir, "docker", "compose", "--env-file", env, "-f", "docker/docker-compose.yml", "config", "-q")
			}
		})
	}
}

// Every path MODULARITY.md names in its tables and lists exists.
func TestModularityDoc_PathsExist(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "MODULARITY.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range strings.FieldsFunc(string(raw), func(r rune) bool { return r == '`' || r == ' ' || r == '\n' || r == '|' || r == ',' }) {
		if !strings.HasPrefix(field, "internal/") && !strings.HasPrefix(field, "tests/") && !strings.HasPrefix(field, "cmd/") {
			continue
		}
		if strings.ContainsAny(field, "<*") {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, strings.TrimSuffix(field, "/"))); err != nil {
			t.Errorf("MODULARITY.md names %s, which does not exist", field)
		}
	}
}
