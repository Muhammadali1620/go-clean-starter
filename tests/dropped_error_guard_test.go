package tests

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// No dropped errors in internal/services, internal/handlers, internal/worker, internal/modules
// and internal/bot. Inside a transaction a swallowed failed statement aborts it, and COMMIT of the
// aborted transaction
// answers no error through bun/pgdriver while storing nothing (TestAbortedTx_CommitReturnsNilAndStoresNothing):
// the caller answers success for work that never happened.
//
// The guard type-checks the guarded packages (go/packages): syntax alone cannot tell whether a
// call returns an error. A finding is
//   - an expression statement whose call returns an error (alone or in a tuple), or
//   - an assignment that puts an error result into `_` (`_ = f()`, `x, _ := f()`, `_, _ = f()`).
//
// Outside the rule: the whole subtree of a defer statement, type conversions, builtins, and
// dropped values that are not errors (a `, ok` bool). Every entry of the allowlist carries a
// one-line reason and must match a finding (a stale entry fails).

// droppedErrorPackages are the guarded package patterns, relative to the repository root.
var droppedErrorPackages = []string{"./internal/services/...", "./internal/handlers/...", "./internal/worker/...", "./internal/modules/...", "./internal/bot/..."}

// droppedErrorSite identifies a finding independently of its line: the file (repository-relative),
// the enclosing function (`Recv.Method` or `Func`) and the callee as written.
type droppedErrorSite struct {
	File   string
	Func   string
	Callee string
}

func (s droppedErrorSite) String() string { return s.File + " " + s.Func + " " + s.Callee }

// droppedErrorAllowlist: each entry needs a reason; a site not listed here is a failure.
var droppedErrorAllowlist = map[droppedErrorSite]string{}

var errorIface = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

func isErrorType(t types.Type) bool {
	return t != nil && types.Implements(t, errorIface)
}

// resultTypes returns the result types of a call expression (nil when it is not a value call).
func resultTypes(info *types.Info, call *ast.CallExpr) []types.Type {
	if fun, ok := info.Types[call.Fun]; ok && (fun.IsType() || fun.IsBuiltin()) {
		return nil
	}
	tv, ok := info.Types[call]
	if !ok || tv.Type == nil {
		return nil
	}
	if tuple, ok := tv.Type.(*types.Tuple); ok {
		out := make([]types.Type, tuple.Len())
		for i := 0; i < tuple.Len(); i++ {
			out[i] = tuple.At(i).Type()
		}
		return out
	}
	return []types.Type{tv.Type}
}

func isBlank(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "_"
}

func funcDeclName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	recv := fd.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}
	if idx, ok := recv.(*ast.IndexExpr); ok { // generic receiver T[P]
		recv = idx.X
	}
	if id, ok := recv.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return types.ExprString(recv) + "." + fd.Name.Name
}

// droppedErrorFinding is one site with its position, for the failure message.
type droppedErrorFinding struct {
	Site droppedErrorSite
	Pos  token.Position
}

// scanDroppedErrors returns every dropped error of one type-checked file. relFile is the file's
// repository-relative path used in the site key.
func scanDroppedErrors(fset *token.FileSet, f *ast.File, info *types.Info, relFile string) []droppedErrorFinding {
	var out []droppedErrorFinding
	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		name := funcDeclName(fd)
		report := func(call *ast.CallExpr) {
			out = append(out, droppedErrorFinding{
				Site: droppedErrorSite{File: relFile, Func: name, Callee: types.ExprString(call.Fun)},
				Pos:  fset.Position(call.Pos()),
			})
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch st := n.(type) {
			case *ast.DeferStmt:
				return false
			case *ast.ExprStmt:
				call, ok := ast.Unparen(st.X).(*ast.CallExpr)
				if !ok {
					return true
				}
				for _, t := range resultTypes(info, call) {
					if isErrorType(t) {
						report(call)
						break
					}
				}
			case *ast.AssignStmt:
				if len(st.Rhs) == 1 && len(st.Lhs) > 1 {
					call, ok := ast.Unparen(st.Rhs[0]).(*ast.CallExpr)
					if !ok {
						return true
					}
					res := resultTypes(info, call)
					if len(res) != len(st.Lhs) {
						return true
					}
					for i, lhs := range st.Lhs {
						if isBlank(lhs) && isErrorType(res[i]) {
							report(call)
							break
						}
					}
					return true
				}
				for i, lhs := range st.Lhs {
					if i >= len(st.Rhs) || !isBlank(lhs) {
						continue
					}
					call, ok := ast.Unparen(st.Rhs[i]).(*ast.CallExpr)
					if !ok {
						continue
					}
					if res := resultTypes(info, call); len(res) == 1 && isErrorType(res[0]) {
						report(call)
					}
				}
			}
			return true
		})
	}
	return out
}

// loadDroppedErrorFindings type-checks the guarded packages and scans them.
func loadDroppedErrorFindings(t *testing.T) []droppedErrorFinding {
	t.Helper()
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("repo root: %v", err)
	}
	pkgs := guardHostPackages(t, droppedErrorPackages...) // the shared load
	if len(pkgs) == 0 {
		t.Fatal("no packages loaded")
	}
	var out []droppedErrorFinding
	for _, p := range pkgs {
		for _, e := range p.Errors {
			t.Fatalf("package %s: %v", p.PkgPath, e)
		}
		for _, f := range p.Syntax {
			rel, err := filepath.Rel(root, p.Fset.Position(f.Pos()).Filename)
			if err != nil {
				t.Fatalf("rel path: %v", err)
			}
			out = append(out, scanDroppedErrors(p.Fset, f, p.TypesInfo, filepath.ToSlash(rel))...)
		}
	}
	return out
}

// checkDroppedErrors compares findings with an allowlist: unlisted findings and stale entries.
func checkDroppedErrors(findings []droppedErrorFinding, allow map[droppedErrorSite]string) (unlisted, stale, noReason []string) {
	matched := map[droppedErrorSite]bool{}
	for _, f := range findings {
		if _, ok := allow[f.Site]; ok {
			matched[f.Site] = true
			continue
		}
		unlisted = append(unlisted, fmt.Sprintf("%s:%d: %s (%s)", f.Site.File, f.Pos.Line, f.Site.Callee, f.Site.Func))
	}
	for site, reason := range allow {
		if strings.TrimSpace(reason) == "" {
			noReason = append(noReason, site.String())
		}
		if !matched[site] {
			stale = append(stale, site.String())
		}
	}
	sort.Strings(unlisted)
	sort.Strings(stale)
	sort.Strings(noReason)
	return unlisted, stale, noReason
}

func TestDroppedErrorGuard_NoDroppedErrors(t *testing.T) {
	t.Parallel()
	findings := loadDroppedErrorFindings(t)
	unlisted, stale, noReason := checkDroppedErrors(findings, droppedErrorAllowlist)
	if len(unlisted) > 0 {
		t.Errorf("dropped errors (return the error; a best-effort side effect outside a transaction logs it; "+
			"or allowlist the site with a reason):\n%s", strings.Join(unlisted, "\n"))
	}
	if len(stale) > 0 {
		t.Errorf("stale dropped-error allowlist entries (no matching site any more):\n%s", strings.Join(stale, "\n"))
	}
	if len(noReason) > 0 {
		t.Errorf("dropped-error allowlist entries without a reason:\n%s", strings.Join(noReason, "\n"))
	}
	t.Logf("%d findings, %d allowlisted", len(findings), len(droppedErrorAllowlist))
}

// typeCheckSource type-checks an inline, import-free source for the scanner tests.
func typeCheckSource(t *testing.T, src string) (*token.FileSet, *ast.File, *types.Info) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "planted.go", src, 0)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	if _, err := (&types.Config{}).Check("planted", fset, []*ast.File{f}, info); err != nil {
		t.Fatalf("type-check: %v", err)
	}
	return fset, f, info
}

const plantedSource = `package planted

type myErr struct{}

func (*myErr) Error() string { return "x" }

type repo struct{}

func (repo) Write() error                { return nil }
func (repo) Find() (int, error)          { return 0, nil }
func (repo) Lookup() (int, bool)         { return 0, true }
func (repo) Typed() *myErr               { return nil }
func (repo) Void()                       {}
func pair() (error, error)               { return nil, nil }

type svc struct{ r repo }

func (s *svc) Bad() {
	s.r.Write()
	_ = s.r.Write()
	n, _ := s.r.Find()
	_, _ = s.r.Find()
	s.r.Typed()
	func() { s.r.Write() }()
	var e1 error
	e1, _ = pair()
	_, _ = n, e1
}

func (s *svc) Good() error {
	defer s.r.Write()
	defer func() { _ = s.r.Write() }()
	v, _ := s.r.Lookup()
	s.r.Void()
	_ = v
	_ = error(nil)
	if err := s.r.Write(); err != nil {
		return err
	}
	_, err := s.r.Find()
	return err
}
`

// TestDroppedErrorGuard_ScannerFindsPlantedDrops: red on planted drops, silent on the good forms.
func TestDroppedErrorGuard_ScannerFindsPlantedDrops(t *testing.T) {
	t.Parallel()
	fset, f, info := typeCheckSource(t, plantedSource)
	findings := scanDroppedErrors(fset, f, info, "planted.go")

	var got []string
	for _, fd := range findings {
		got = append(got, fmt.Sprintf("%d %s %s", fd.Pos.Line, fd.Site.Func, fd.Site.Callee))
	}
	want := []string{
		"19 svc.Bad s.r.Write", // bare call
		"20 svc.Bad s.r.Write", // _ = f()
		"21 svc.Bad s.r.Find",  // x, _ := f()
		"22 svc.Bad s.r.Find",  // _, _ = f()
		"23 svc.Bad s.r.Typed", // a concrete error type
		"24 svc.Bad s.r.Write", // inside a closure
		"26 svc.Bad pair",      // the second error into _
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("scanner findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestDroppedErrorGuard_AllowlistStaleAndUnlisted: an entry with no matching site is stale, a
// site with no entry is unlisted, an entry without a reason is reported.
func TestDroppedErrorGuard_AllowlistStaleAndUnlisted(t *testing.T) {
	t.Parallel()
	fset, f, info := typeCheckSource(t, plantedSource)
	findings := scanDroppedErrors(fset, f, info, "planted.go")

	allow := map[droppedErrorSite]string{
		{"planted.go", "svc.Bad", "s.r.Write"}:  "reason",
		{"planted.go", "svc.Bad", "s.r.Find"}:   "reason",
		{"planted.go", "svc.Bad", "s.r.Typed"}:  "",
		{"planted.go", "svc.Gone", "s.r.Write"}: "a site that no longer exists",
	}
	unlisted, stale, noReason := checkDroppedErrors(findings, allow)
	if len(unlisted) != 1 || !strings.Contains(unlisted[0], "pair") {
		t.Fatalf("unlisted = %v, want only the pair site", unlisted)
	}
	if len(stale) != 1 || !strings.Contains(stale[0], "svc.Gone") {
		t.Fatalf("stale = %v, want only svc.Gone", stale)
	}
	if len(noReason) != 1 || !strings.Contains(noReason[0], "s.r.Typed") {
		t.Fatalf("noReason = %v, want only s.r.Typed", noReason)
	}
}
