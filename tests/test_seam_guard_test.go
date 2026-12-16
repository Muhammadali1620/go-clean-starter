package tests

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// The test-seam guard: a field whose name ends in ForTests is a test seam (a shorter timeout, a
// fake hook, a relaxed check). No production file may set one (in a composite literal or by
// assignment); the package that defines it reads it, which is allowed. Name every test-only field
// with the ForTests suffix, so this guard covers it.

// testSeamSuffix marks a test-only field.
const testSeamSuffix = "ForTests"

// testSeamSets lists where parsed files set a seam field (a composite literal key or an assignment's
// left side): "file:line field".
func testSeamSets(fset *token.FileSet, files map[string]*ast.File) []string {
	isSeam := func(name string) bool { return strings.HasSuffix(name, testSeamSuffix) }
	var out []string
	for rel, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.KeyValueExpr:
				if id, ok := x.Key.(*ast.Ident); ok && isSeam(id.Name) {
					out = append(out, fmt.Sprintf("%s:%d %s", rel, fset.Position(x.Pos()).Line, id.Name))
				}
			case *ast.AssignStmt:
				for _, l := range x.Lhs {
					if sel, ok := l.(*ast.SelectorExpr); ok && isSeam(sel.Sel.Name) {
						out = append(out, fmt.Sprintf("%s:%d %s", rel, fset.Position(x.Pos()).Line, sel.Sel.Name))
					}
				}
			}
			return true
		})
	}
	return out
}

// TestTestSeamGuard_NeverSetInProduction: no non-test file under cmd/ or internal/ sets a test
// seam field.
func TestTestSeamGuard_NeverSetInProduction(t *testing.T) {
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("failed to locate repository root: %v", err)
	}
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(fset, p, nil, 0)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			files[filepath.ToSlash(rel)] = f
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	if len(files) < 30 {
		t.Fatalf("only %d files parsed: the walk is wrong", len(files))
	}
	if sets := testSeamSets(fset, files); len(sets) > 0 {
		t.Fatalf("a production file sets a test seam (tests only):\n  %s", strings.Join(sets, "\n  "))
	}
}

// TestTestSeamGuard_TheRule: the check finds a seam set by a literal or an assignment, and nothing else.
func TestTestSeamGuard_TheRule(t *testing.T) {
	src := `package x

type Options struct{ AllowLoopbackForTests bool; ExtraArgsForTests []string; Other bool }

func a() Options { return Options{AllowLoopbackForTests: true} }
func b(o *Options) { o.ExtraArgsForTests = []string{"-x"} }
func c(o Options) bool { return o.AllowLoopbackForTests && o.Other }
func d() Options { return Options{Other: true} }
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := testSeamSets(fset, map[string]*ast.File{"x.go": f})
	want := []string{"x.go:5 AllowLoopbackForTests", "x.go:6 ExtraArgsForTests"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v, want %v", got, want)
	}
}
