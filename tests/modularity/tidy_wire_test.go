package modularity_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// go mod tidy (MODULARITY.md step 4) and digen agree about go.mod and go.sum: wire is a go.mod tool, so tidy
// keeps its dependencies and digen runs `go tool wire`. In a copy of the tree, offline (GOPROXY=off): tidy
// changes nothing, then digen changes nothing (neither the module files nor the generated container).
func TestModularity_TidyThenDigenLeavesNoDiff(t *testing.T) {
	root := repoRoot(t)
	goMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(goMod), "\ntool github.com/google/wire/cmd/wire\n") {
		t.Error("go.mod has no `tool github.com/google/wire/cmd/wire` line: go mod tidy would drop wire's dependencies")
	}
	dir := t.TempDir()
	copyTree(t, root, dir)
	watched := []string{"go.mod", "go.sum", "internal/core/container/container_gen.go",
		"internal/core/container/wire_gen.go", "internal/core/container/wire.go"}
	read := func() map[string]string {
		out := map[string]string{}
		for _, f := range watched {
			raw, err := os.ReadFile(filepath.Join(dir, f))
			if err != nil {
				t.Fatal(err)
			}
			out[f] = string(raw)
		}
		return out
	}
	before := read()
	t.Setenv("GOPROXY", "off") // offline: nothing may need the network
	run(t, dir, "go", "mod", "tidy")
	afterTidy := read()
	for _, f := range watched {
		if afterTidy[f] != before[f] {
			t.Errorf("go mod tidy changed %s", f)
		}
	}
	run(t, dir, "go", "run", "./cmd/tools/digen")
	afterDigen := read()
	for _, f := range watched {
		if afterDigen[f] != before[f] {
			t.Errorf("digen after go mod tidy changed %s", f)
		}
	}
}
