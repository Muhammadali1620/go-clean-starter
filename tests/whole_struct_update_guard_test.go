package tests

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// No whole-struct UPDATE. A whole-struct write of a row read earlier writes back
// every column, so it silently reverts whatever another flow changed in between (the lost update).
// Every write of an existing row lists its columns: BaseRepository.UpdateColumns, or a NewUpdate
// chain with Column / Set / SetColumn / ExcludeColumn. The guard has two parts:
//   - a bun NewUpdate().Model(...) chain without any of those is an offender;
//   - a repository method or interface method named Update (the removed generic whole-struct
//     write) is an offender.
//
// wholeStructUpdateAllowlist is empty on purpose; an entry needs a written reason.
var wholeStructUpdateAllowlist = map[string]string{}

var updateColumnMethods = map[string]bool{"Column": true, "Set": true, "SetColumn": true, "ExcludeColumn": true}

// wholeStructUpdateOffenders scans one Go source and returns the offending positions.
func wholeStructUpdateOffenders(fset *token.FileSet, f *ast.File, inRepositories bool) []string {
	var out []string
	// Chains are examined from their outermost call: a call expression that is not itself the
	// receiver of another selector call.
	inner := map[ast.Node]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if recv, ok := sel.X.(*ast.CallExpr); ok {
					inner[recv] = true
				}
			}
		}
		return true
	})
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || inner[call] {
			return true
		}
		hasUpdate, hasModel, hasColumns := false, false, false
		for cur := ast.Expr(call); cur != nil; {
			c, ok := cur.(*ast.CallExpr)
			if !ok {
				break
			}
			sel, ok := c.Fun.(*ast.SelectorExpr)
			if !ok {
				break
			}
			switch {
			case sel.Sel.Name == "NewUpdate":
				hasUpdate = true
			case sel.Sel.Name == "Model":
				// Model((*T)(nil)) only names the table: there is no struct whose fields could be
				// written, so the columns come from the Set calls added by the caller.
				if !(len(c.Args) == 1 && isNilTypedPointer(c.Args[0])) {
					hasModel = true
				}
			case updateColumnMethods[sel.Sel.Name]:
				hasColumns = true
			}
			cur = sel.X
		}
		if hasUpdate && hasModel && !hasColumns {
			out = append(out, fset.Position(call.Pos()).String()+": NewUpdate().Model(...) without Column/Set/SetColumn/ExcludeColumn (a whole-struct UPDATE)")
		}
		return true
	})
	if inRepositories {
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				if x.Recv != nil && x.Name.Name == "Update" {
					out = append(out, fset.Position(x.Pos()).String()+": a repository method named Update (the whole-struct write)")
				}
			case *ast.InterfaceType:
				for _, m := range x.Methods.List {
					for _, name := range m.Names {
						if name.Name == "Update" {
							out = append(out, fset.Position(m.Pos()).String()+": an interface method named Update (the whole-struct write)")
						}
					}
				}
			}
			return true
		})
	}
	return out
}

// isNilTypedPointer reports whether e is the conversion (*T)(nil).
func isNilTypedPointer(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	if id, ok := call.Args[0].(*ast.Ident); !ok || id.Name != "nil" {
		return false
	}
	paren, ok := call.Fun.(*ast.ParenExpr)
	if !ok {
		return false
	}
	_, ok = paren.X.(*ast.StarExpr)
	return ok
}

func TestWholeStructUpdateGuard_NoWholeStructUpdates(t *testing.T) {
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("failed to locate repository root: %v", err)
	}
	var offenders []string
	used := map[string]bool{}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.Walk(filepath.Join(root, dir), func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if info.IsDir() {
				if skippedDirs[info.Name()] {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			for _, o := range wholeStructUpdateOffenders(fset, f, strings.HasPrefix(rel, "internal/repositories/")) {
				// o starts with the absolute file position; report it relative to the repository.
				o = strings.TrimPrefix(o, root+string(filepath.Separator))
				key := rel
				if _, ok := wholeStructUpdateAllowlist[key]; ok {
					used[key] = true
					continue
				}
				offenders = append(offenders, o)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	for key := range wholeStructUpdateAllowlist {
		if !used[key] {
			offenders = append(offenders, "stale allowlist entry (no offender any more): "+key)
		}
	}
	sort.Strings(offenders)
	if len(offenders) > 0 {
		t.Fatalf("whole-struct UPDATEs are forbidden: write an explicit column list "+
			"(BaseRepository.UpdateColumns, repositories/update_columns.go):\n%s", strings.Join(offenders, "\n"))
	}
}

// TestWholeStructUpdateGuard_ScannerReportsProblems proves the scanner sees the patterns it must
// forbid and accepts the explicit forms.
func TestWholeStructUpdateGuard_ScannerReportsProblems(t *testing.T) {
	const bad = `package repositories
type R struct{}
func (r *R) Update(ctx int, e *int) error {
	_, err := r.db.NewUpdate().Model(e).WherePK().Exec(ctx)
	return err
}
type I interface { Update(ctx int, e *int) error }
`
	const good = `package repositories
func f() {
	db.NewUpdate().Model(e).Column("a").WherePK().Exec(ctx)
	db.NewUpdate().Model(e).Set("a = 1").WherePK().Exec(ctx)
	db.NewUpdate().Table("t").Set("a = 1").Exec(ctx)
	db.NewUpdate().Model(e).ExcludeColumn("a").WherePK().Exec(ctx)
	db.NewUpdate().Model((*T)(nil)).Where("id = 1").Exec(ctx)
}
`
	scan := func(src string) []string {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "x.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		return wholeStructUpdateOffenders(fset, f, true)
	}
	if got := scan(bad); len(got) != 3 {
		t.Fatalf("the bad source must give 3 offenders (chain, method, interface method), got %d: %v", len(got), got)
	}
	if got := scan(good); len(got) != 0 {
		t.Fatalf("the explicit forms must pass, got %v", got)
	}
}
