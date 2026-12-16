package tests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// skippedDirs are never walked: VCS metadata, dependency caches and docker's bind-mounted data
// directory, which is not world-readable and not ours to inspect.
var skippedDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	".volumes":     true,
	"tmp":          true,
}

// TestNoTestFilesOutsideTests walks the repository root and fails, listing every offender, if any
// *_test.go file exists outside tests/. All tests and test-support code must live under tests/.
func TestNoTestFilesOutsideTests(t *testing.T) {
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("failed to locate repository root: %v", err)
	}
	offenders, err := testFilesOutsideTests(root)
	if err != nil {
		t.Fatalf("failed to walk repository: %v", err)
	}
	if len(offenders) > 0 {
		t.Fatalf("found *_test.go files outside tests/ (all tests must live under tests/):\n%s", strings.Join(offenders, "\n"))
	}
}

// The guard sees a planted test file outside tests/ and none inside it.
func TestNoTestFilesOutsideTests_SeesAPlantedFile(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"go.mod", "tests/a_test.go", "internal/x/x.go", "internal/x/x_test.go", "tmp/scratch_test.go"} {
		path := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("package x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	offenders, err := testFilesOutsideTests(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("internal", "x", "x_test.go"); len(offenders) != 1 || offenders[0] != want {
		t.Fatalf("offenders = %v, want [%s]", offenders, want)
	}
}

// testFilesOutsideTests returns every *_test.go under root outside tests/ (skippedDirs excluded).
func testFilesOutsideTests(root string) ([]string, error) {
	var offenders []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if skippedDirs[info.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if strings.HasPrefix(rel, "tests"+string(filepath.Separator)) {
			return nil
		}
		offenders = append(offenders, rel)
		return nil
	})
	return offenders, err
}

// repoRoot returns the repository root (the directory containing go.mod), found by walking up
// from the current working directory.
func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", os.ErrNotExist
		}
		dir = parent
	}
}
