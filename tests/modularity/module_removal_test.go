// Package modularity builds the template once per optional module removed, exactly as
// MODULARITY.md says: delete the listed paths, regenerate the container, build and vet. A module
// that leaves anything behind (a dangling import, a generated reference) fails here.
package modularity_test

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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

// removals reads the ```removals block of MODULARITY.md: "name: path path ...".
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

func run(t *testing.T, dir string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %s in %s: %v\n%s", name, strings.Join(args, " "), dir, err, out)
	}
}

func TestModuleRemoval_EveryOptionalModuleLeavesNothingBehind(t *testing.T) {
	root := repoRoot(t)
	list := removals(t, root)
	for _, want := range []string{"bot", "worker", "worker+redis", "firebase", "media"} {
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
			for _, p := range paths {
				full := filepath.Join(dir, filepath.FromSlash(strings.TrimSuffix(p, "/")))
				if _, err := os.Stat(full); err != nil {
					t.Fatalf("MODULARITY.md lists %s, which does not exist", p)
				}
				if err := os.RemoveAll(full); err != nil {
					t.Fatal(err)
				}
			}
			run(t, dir, "go", "run", "./cmd/tools/digen")
			run(t, dir, "go", "build", "./...")
			run(t, dir, "go", "vet", "./...")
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
