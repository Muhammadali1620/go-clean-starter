package tests

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// A database error never looks like a missing row. In internal/services, internal/handlers,
// internal/worker, internal/modules and internal/bot, the error of a repository call (a method of an internal/repositories type)
// must not be
//   - combined with another condition into a 4xx answer (`if err != nil || x == nil { return 404 }`:
//     the repositories never return (nil, nil), so every database error became the 404 / 403 / 401 /
//     400 of a missing row),
//   - answered with a 4xx on its own without asking whether it is a no-row (`if err != nil {
//     return 404 }`; the fix is notFoundAs, or an IsErrorType(NotFound) branch), or
//   - ignored by a success-only branch with no error branch before it (`if err == nil && x != nil
//     { update }` then a create: a database error fell through into a duplicate insert).
// A 4xx anywhere in the if body counts, except inside a
// nested branch that classifies the error (an if or case whose condition calls IsErrorType,
// errors.Is or errors.As: the correct form) and inside a function literal. A 4xx is a NewAppError /
// NewAppErrorWrap call of a 4xx type or a variable initialised with one (a pre-built error
// value). The error may come from `x, err := repo.F()`, `x, err = repo.F()` or
// `var x, err = repo.F()`; `nil != err` counts as `err != nil`.  the shape
// `err != nil && cond` answered with a 4xx (unless an operand classifies the error). Every
// allowlist entry carries a reason and must match a site.

var notFoundMaskPackages = []string{"./internal/services/...", "./internal/handlers/...", "./internal/worker/...", "./internal/modules/...", "./internal/bot/..."}

// notFoundMaskSite identifies a finding independently of its line: file, function, the shape and
// the if condition as written.
type notFoundMaskSite struct {
	File  string
	Func  string
	Shape string
	Cond  string
}

func (s notFoundMaskSite) String() string {
	return s.File + " " + s.Func + " " + s.Shape + " " + s.Cond
}

type notFoundMaskFinding struct {
	Site notFoundMaskSite
	Pos  token.Position
}

// notFoundMaskAllowlist: each entry needs a reason; a site not listed here is a failure.
var notFoundMaskAllowlist = map[notFoundMaskSite]string{}

// The shapes.
const (
	shapeCombined    = "combined"     // err != nil || ... -> 4xx
	shapeAnd         = "and"          // err != nil && ... -> 4xx, no operand classifying the error
	shapePlain       = "plain"        // err != nil -> 4xx
	shapeFallThrough = "fall-through" // err == nil && ... with no error branch before
)

// fourXXTypes are the error types a missing row is answered with.
var fourXXTypes = map[string]bool{"ErrorTypeNotFound": true, "ErrorTypeForbidden": true,
	"ErrorTypeUnauthorized": true, "ErrorTypeValidation": true}

func maskCalleeName(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return fn.Sel.Name
	}
	return ""
}

func maskExprName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	}
	return ""
}

// is4xxCall reports whether e is NewAppError / NewAppErrorWrap of a 4xx error type (a type given as
// a variable is unknown: not counted).
func is4xxCall(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) == 0 {
		return false
	}
	n := maskCalleeName(call)
	return (n == "NewAppError" || n == "NewAppErrorWrap") && fourXXTypes[maskExprName(call.Args[0])]
}

// classifiesError reports whether e calls IsErrorType, errors.Is or errors.As (not negated): the
// branch it guards answers a classified error, the correct form.
func classifiesError(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.UnaryExpr:
			if x.Op == token.NOT {
				return false // !IsErrorType(...) does not classify the branch
			}
		case *ast.CallExpr:
			switch maskCalleeName(x) {
			case "IsErrorType", "Is", "As":
				found = true
			}
		}
		return !found
	})
	return found
}

// prebuilt4xx tells a variable initialised with a 4xx NewAppError (a pre-built error value).
type prebuilt4xx struct {
	pkgLevel map[string]bool       // "pkgpath.Name" of package-level variables (every loaded package)
	local    map[types.Object]bool // function-level variables of the scanned file
}

func objKey(obj types.Object) string {
	if obj.Pkg() == nil {
		return obj.Name()
	}
	return obj.Pkg().Path() + "." + obj.Name()
}

func (p prebuilt4xx) has(info *types.Info, e ast.Expr) bool {
	var id *ast.Ident
	switch x := e.(type) {
	case *ast.Ident:
		id = x
	case *ast.SelectorExpr:
		id = x.Sel
	default:
		return false
	}
	obj, ok := info.Uses[id].(*types.Var)
	if !ok {
		return false
	}
	return p.local[obj] || p.pkgLevel[objKey(obj)]
}

// collectPrebuilt4xx adds the package-level variables of f initialised with a 4xx NewAppError.
func collectPrebuilt4xx(f *ast.File, info *types.Info, into map[string]bool) {
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if i < len(vs.Values) && is4xxCall(vs.Values[i]) {
					if obj := info.Defs[name]; obj != nil {
						into[objKey(obj)] = true
					}
				}
			}
		}
	}
}

// returns4xx reports whether body returns a 4xx (a call or a pre-built value) anywhere outside a
// nested branch that classifies the error and outside function literals.
func returns4xx(info *types.Info, body *ast.BlockStmt, pre prebuilt4xx) bool {
	found := false
	var walk func(n ast.Node) bool
	walk = func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.IfStmt:
			if classifiesError(x.Cond) {
				if x.Else != nil {
					ast.Inspect(x.Else, walk)
				}
				return false
			}
		case *ast.CaseClause:
			for _, e := range x.List {
				if classifiesError(e) {
					return false
				}
			}
		case *ast.ReturnStmt:
			for _, r := range x.Results {
				if is4xxCall(r) || pre.has(info, r) {
					found = true
					return false
				}
			}
		}
		return true
	}
	ast.Inspect(body, walk)
	return found
}

// flatten returns the operands of a chain of op (a || b || c).
func flatten(e ast.Expr, op token.Token) []ast.Expr {
	if p, ok := e.(*ast.ParenExpr); ok {
		return flatten(p.X, op)
	}
	if b, ok := e.(*ast.BinaryExpr); ok && b.Op == op {
		return append(flatten(b.X, op), flatten(b.Y, op)...)
	}
	return []ast.Expr{e}
}

// nilCompare returns the error variable of `v <op> nil` (or `nil <op> v`, ).
func nilCompare(info *types.Info, e ast.Expr, op token.Token) types.Object {
	b, ok := e.(*ast.BinaryExpr)
	if !ok || b.Op != op {
		return nil
	}
	isNil := func(x ast.Expr) bool {
		y, ok := x.(*ast.Ident)
		return ok && y.Name == "nil"
	}
	var id *ast.Ident
	switch {
	case isNil(b.Y):
		id, ok = b.X.(*ast.Ident)
	case isNil(b.X):
		id, ok = b.Y.(*ast.Ident)
	default:
		return nil
	}
	if !ok {
		return nil
	}
	obj := info.Uses[id]
	if obj == nil || !isErrorType(obj.Type()) {
		return nil
	}
	return obj
}

// errAssign is one assignment of an error variable: where it ends and whether its value came from
// a repository call.
type errAssign struct {
	end  token.Pos
	repo bool
}

// scanNotFoundMasks returns the findings of one type-checked file. isRepo tells a repository method;
// pkgPrebuilt holds the package-level pre-built 4xx values of every loaded package.
func scanNotFoundMasks(fset *token.FileSet, f *ast.File, info *types.Info, relFile string, isRepo func(*types.Func) bool,
	pkgPrebuilt map[string]bool) []notFoundMaskFinding {
	var out []notFoundMaskFinding
	pre := prebuilt4xx{pkgLevel: pkgPrebuilt, local: map[types.Object]bool{}}
	repoCall := func(e ast.Expr) bool {
		call, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		fn, ok := info.Uses[sel.Sel].(*types.Func)
		return ok && isRepo(fn)
	}
	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		name := funcDeclName(fd)
		assigns := map[types.Object][]errAssign{}
		errChecks := map[types.Object][]token.Pos{} // ifs that test v != nil anywhere in the condition
		var ifs []*ast.IfStmt
		// record notes one assignment of the identifiers ids from the values vals (one call for
		// several ids, or one value per id).
		record := func(ids []*ast.Ident, vals []ast.Expr, end token.Pos) {
			fromRepo := len(vals) == 1 && repoCall(vals[0])
			for i, id := range ids {
				if id == nil {
					continue // a field or index target (s.x, a[i]): not a variable of its own
				}
				obj := info.Defs[id]
				if obj == nil {
					obj = info.Uses[id]
				}
				if obj == nil {
					continue
				}
				if len(vals) == len(ids) && is4xxCall(vals[i]) {
					pre.local[obj] = true
				}
				if isErrorType(obj.Type()) {
					assigns[obj] = append(assigns[obj], errAssign{end: end, repo: fromRepo})
				}
			}
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch st := n.(type) {
			case *ast.AssignStmt:
				// Every identifier is recorded, also next to a field or index target
				// (`s.out, err = repo.F()`); nil keeps the positions aligned with the values.
				ids := make([]*ast.Ident, len(st.Lhs))
				for i, l := range st.Lhs {
					if id, ok := l.(*ast.Ident); ok {
						ids[i] = id
					}
				}
				record(ids, st.Rhs, st.End())
			case *ast.DeclStmt:
				// var x, err = repo.F()
				if gd, ok := st.Decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
					for _, spec := range gd.Specs {
						vs := spec.(*ast.ValueSpec)
						record(vs.Names, vs.Values, vs.End())
					}
				}
			case *ast.IfStmt:
				ifs = append(ifs, st)
				ast.Inspect(st.Cond, func(c ast.Node) bool {
					if e, ok := c.(ast.Expr); ok {
						if obj := nilCompare(info, e, token.NEQ); obj != nil {
							errChecks[obj] = append(errChecks[obj], st.Pos())
						}
					}
					return true
				})
			}
			return true
		})
		// lastAssign is the assignment of obj that ends last before pos.
		lastAssign := func(obj types.Object, pos token.Pos) (errAssign, bool) {
			var best errAssign
			found := false
			for _, a := range assigns[obj] {
				if a.end <= pos && (!found || a.end > best.end) {
					best, found = a, true
				}
			}
			return best, found
		}
		report := func(st *ast.IfStmt, shape string) {
			out = append(out, notFoundMaskFinding{
				Site: notFoundMaskSite{File: relFile, Func: name, Shape: shape, Cond: types.ExprString(st.Cond)},
				Pos:  fset.Position(st.Pos()),
			})
		}
		// repoErrAmong reports whether one of ops is `err != nil` of an error from a repository call.
		repoErrAmong := func(st *ast.IfStmt, ops []ast.Expr) bool {
			for _, op := range ops {
				if obj := nilCompare(info, op, token.NEQ); obj != nil {
					if a, ok := lastAssign(obj, st.Cond.Pos()); ok && a.repo {
						return true
					}
				}
			}
			return false
		}
		for _, st := range ifs {
			ors := flatten(st.Cond, token.LOR)
			if len(ors) > 1 && returns4xx(info, st.Body, pre) {
				if repoErrAmong(st, ors) {
					report(st, shapeCombined)
				}
				continue
			}
			if obj := nilCompare(info, st.Cond, token.NEQ); obj != nil && returns4xx(info, st.Body, pre) {
				if a, ok := lastAssign(obj, st.Cond.Pos()); ok && a.repo {
					report(st, shapePlain)
				}
				continue
			}
			if ands := flatten(st.Cond, token.LAND); len(ands) > 1 && !classifiesError(st.Cond) &&
				returns4xx(info, st.Body, pre) && repoErrAmong(st, ands) {
				report(st, shapeAnd) // err != nil && cond -> 4xx
				continue
			}
			for _, op := range flatten(st.Cond, token.LAND) {
				obj := nilCompare(info, op, token.EQL)
				if obj == nil {
					continue
				}
				a, ok := lastAssign(obj, st.Cond.Pos())
				if !ok || !a.repo {
					continue
				}
				checked := false
				for _, p := range errChecks[obj] {
					if p > a.end && p < st.Pos() {
						checked = true
					}
				}
				// `if err == nil { ... } else if !IsErrorType(err, NotFound) { ... }`: the else
				// chain classifies the error.
				if st.Else != nil && mentions(info, st.Else, obj) {
					checked = true
				}
				if !checked {
					report(st, shapeFallThrough)
				}
				break
			}
		}
	}
	return out
}

// mentions reports whether n uses obj.
func mentions(info *types.Info, n ast.Node, obj types.Object) bool {
	found := false
	ast.Inspect(n, func(c ast.Node) bool {
		if id, ok := c.(*ast.Ident); ok && info.Uses[id] == obj {
			found = true
		}
		return !found
	})
	return found
}

// isRepositoryMethod: a method declared in internal/repositories (a repository type or interface,
// including the generic base repository's methods).
func isRepositoryMethod(fn *types.Func) bool {
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil || fn.Pkg() == nil {
		return false
	}
	if strings.HasSuffix(fn.Pkg().Path(), "/internal/repositories") {
		return true
	}
	// A module's own repository: a method of a type named *Repository in internal/modules.
	recv := sig.Recv().Type()
	if p, isPtr := recv.(*types.Pointer); isPtr {
		recv = p.Elem()
	}
	named, isNamed := recv.(*types.Named)
	return isNamed && strings.Contains(fn.Pkg().Path(), "/internal/modules/") &&
		strings.HasSuffix(strings.ToLower(named.Obj().Name()), "repository")
}

func loadNotFoundMaskFindings(t *testing.T) []notFoundMaskFinding {
	t.Helper()
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("repo root: %v", err)
	}
	pkgs := guardHostPackages(t, notFoundMaskPackages...) // the shared load
	if len(pkgs) == 0 {
		t.Fatal("no packages loaded")
	}
	prebuilt := map[string]bool{}
	for _, p := range pkgs {
		for _, f := range p.Syntax {
			collectPrebuilt4xx(f, p.TypesInfo, prebuilt)
		}
	}
	var out []notFoundMaskFinding
	for _, p := range pkgs {
		for _, e := range p.Errors {
			t.Fatalf("package %s: %v", p.PkgPath, e)
		}
		for _, f := range p.Syntax {
			rel, err := filepath.Rel(root, p.Fset.Position(f.Pos()).Filename)
			if err != nil {
				t.Fatalf("rel path: %v", err)
			}
			out = append(out, scanNotFoundMasks(p.Fset, f, p.TypesInfo, filepath.ToSlash(rel), isRepositoryMethod, prebuilt)...)
		}
	}
	return out
}

func checkNotFoundMasks(findings []notFoundMaskFinding, allow map[notFoundMaskSite]string) (unlisted, stale, noReason []string) {
	matched := map[notFoundMaskSite]bool{}
	for _, f := range findings {
		if _, ok := allow[f.Site]; ok {
			matched[f.Site] = true
			continue
		}
		unlisted = append(unlisted, fmt.Sprintf("%s:%d: %s: if %s (%s)", f.Site.File, f.Pos.Line, f.Site.Shape, f.Site.Cond, f.Site.Func))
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

func TestNotFoundMaskGuard_NoMaskedDatabaseErrors(t *testing.T) {
	t.Parallel()
	findings := loadNotFoundMaskFindings(t)
	unlisted, stale, noReason := checkNotFoundMasks(findings, notFoundMaskAllowlist)
	if len(unlisted) > 0 {
		t.Errorf("a repository error answered as a missing row (use notFoundAs: only a real no-row is the 4xx, "+
			"any other error is returned; or allowlist the site with a reason):\n%s", strings.Join(unlisted, "\n"))
	}
	if len(stale) > 0 {
		t.Errorf("stale not-found allowlist entries (no matching site any more):\n%s", strings.Join(stale, "\n"))
	}
	if len(noReason) > 0 {
		t.Errorf("not-found allowlist entries without a reason:\n%s", strings.Join(noReason, "\n"))
	}
	t.Logf("%d findings, %d allowlisted", len(findings), len(notFoundMaskAllowlist))
}

const plantedMaskSource = `package planted

type ErrorType string

const (
	ErrorTypeNotFound  ErrorType = "NOT_FOUND"
	ErrorTypeInternal  ErrorType = "INTERNAL"
	ErrorTypeForbidden ErrorType = "FORBIDDEN"
)

type appErr struct{}

func (*appErr) Error() string { return "x" }

func NewAppError(t ErrorType, msg string) error             { return &appErr{} }
func NewAppErrorWrap(t ErrorType, msg string, e error) error { return &appErr{} }
func IsErrorType(err error, t ErrorType) bool                { return false }
func notFoundAs(err error, t ErrorType, msg string) error    { return err }

type thing struct{ OwnerID int64 }

type repo struct{}

func (repo) Find() (*thing, error) { return nil, nil }
func (repo) Create() error         { return nil }

func parse() (int, error) { return 0, nil }

type svc struct {
	r    repo
	last *thing
}

func helper() (int64, error) { return 0, nil }

func (s *svc) Bad() error {
	a, err := s.r.Find()
	if err != nil || a == nil {
		return NewAppError(ErrorTypeNotFound, "a")
	}
	b, err := s.r.Find()
	if err != nil {
		return NewAppErrorWrap(ErrorTypeNotFound, "b", err)
	}
	c, err := s.r.Find()
	if err != nil || c.OwnerID != 1 {
		return NewAppError(ErrorTypeForbidden, "c")
	}
	d, err := s.r.Find()
	if err == nil && d != nil {
		return nil
	}
	_ = b
	return s.r.Create()
}

func (s *svc) Good() error {
	a, err := s.r.Find()
	if err != nil {
		return notFoundAs(err, ErrorTypeNotFound, "a")
	}
	_, err = s.r.Find()
	if err != nil {
		if IsErrorType(err, ErrorTypeNotFound) {
			return NewAppError(ErrorTypeNotFound, "b")
		}
		return err
	}
	n, err := parse()
	if err != nil || n < 0 {
		return NewAppError(ErrorTypeNotFound, "parse errors are not lookups")
	}
	_, err = s.r.Find()
	if err != nil || a == nil {
		return NewAppError(ErrorTypeInternal, "an internal answer is not a mask")
	}
	d, err := s.r.Find()
	if err != nil && !IsErrorType(err, ErrorTypeNotFound) {
		return err
	}
	if err == nil && d != nil {
		return nil
	}
	if _, err := s.r.Find(); err == nil {
		return NewAppError(ErrorTypeForbidden, "exists")
	} else if !IsErrorType(err, ErrorTypeNotFound) {
		return err
	}
	return s.r.Create()
}

// the shapes an earlier scanner missed.
var errGone = NewAppError(ErrorTypeNotFound, "gone")

var errBusy = NewAppError(ErrorTypeInternal, "busy")

func (s *svc) Bad2(flag bool) error {
	var a, err = s.r.Find()
	if err != nil {
		return NewAppError(ErrorTypeNotFound, "var form")
	}
	_, err = s.r.Find()
	if err != nil {
		return errGone
	}
	errLocal := NewAppError(ErrorTypeForbidden, "local")
	_, err = s.r.Find()
	if err != nil {
		return errLocal
	}
	_, err = s.r.Find()
	if err != nil {
		if flag {
			return NewAppError(ErrorTypeNotFound, "nested")
		}
		return err
	}
	_, err = s.r.Find()
	if nil != err {
		return NewAppError(ErrorTypeNotFound, "reversed")
	}
	_, err = s.r.Find()
	if err != nil && a.OwnerID != 1 {
		return NewAppError(ErrorTypeForbidden, "and")
	}
	_, err = s.r.Find()
	if err != nil {
		switch {
		case flag:
			return NewAppError(ErrorTypeNotFound, "in a switch")
		}
		return err
	}
	_, err = s.r.Find()
	if err != nil {
		if IsErrorType(err, ErrorTypeNotFound) {
			return nil
		} else {
			return NewAppError(ErrorTypeNotFound, "the else of a classified branch")
		}
	}
	s.last, err = s.r.Find()
	if err != nil {
		return NewAppError(ErrorTypeNotFound, "next to a field target")
	}
	return nil
}

func (s *svc) Good2(flag bool) error {
	var _, err = s.r.Find()
	if err != nil {
		return notFoundAs(err, ErrorTypeNotFound, "var form, classified")
	}
	_, err = s.r.Find()
	if err != nil {
		return errBusy
	}
	_, err = s.r.Find()
	if err != nil && IsErrorType(err, ErrorTypeNotFound) {
		return NewAppError(ErrorTypeNotFound, "and with the classification")
	}
	_, err = s.r.Find()
	if err != nil {
		switch {
		case IsErrorType(err, ErrorTypeNotFound):
			return NewAppError(ErrorTypeNotFound, "a classified case")
		}
		return err
	}
	_, err = s.r.Find()
	if err != nil {
		f := func() error { return NewAppError(ErrorTypeNotFound, "a closure is not this return") }
		_ = f
		return err
	}
	_, err = s.r.Find()
	if nil != err {
		return notFoundAs(err, ErrorTypeNotFound, "reversed, classified")
	}
	if flag {
		return errGone
	}
	_, err = s.r.Find()
	if err != nil {
		return err
	}
	s.last.OwnerID, err = helper()
	if err != nil {
		return NewAppError(ErrorTypeNotFound, "a helper's error after a repo call is not the repo's")
	}
	return nil
}
`

// TestNotFoundMaskGuard_ScannerFindsPlantedMasks: red on every shape, silent on the good forms (Good, Good2).
func TestNotFoundMaskGuard_ScannerFindsPlantedMasks(t *testing.T) {
	t.Parallel()
	fset, f, info := typeCheckSource(t, plantedMaskSource)
	isRepo := func(fn *types.Func) bool {
		sig, ok := fn.Type().(*types.Signature)
		if !ok || sig.Recv() == nil {
			return false
		}
		named, ok := sig.Recv().Type().(*types.Named)
		return ok && named.Obj().Name() == "repo"
	}
	prebuilt := map[string]bool{}
	collectPrebuilt4xx(f, info, prebuilt)
	var got []string
	for _, fd := range scanNotFoundMasks(fset, f, info, "planted.go", isRepo, prebuilt) {
		got = append(got, fmt.Sprintf("%d %s %s %s", fd.Pos.Line, fd.Site.Func, fd.Site.Shape, fd.Site.Cond))
	}
	want := []string{
		"38 svc.Bad combined err != nil || a == nil",
		"42 svc.Bad plain err != nil",
		"46 svc.Bad combined err != nil || c.OwnerID != 1",
		"50 svc.Bad fall-through err == nil && d != nil",
		// var form, package-level and local pre-built 4xx values, a nested return, nil != err,
		// err != nil && cond, a return in a switch case, the else of a classified branch, an error
		// assigned next to a field target.
		"99 svc.Bad2 plain err != nil",
		"103 svc.Bad2 plain err != nil",
		"108 svc.Bad2 plain err != nil",
		"112 svc.Bad2 plain err != nil",
		"119 svc.Bad2 plain nil != err",
		"123 svc.Bad2 and err != nil && a.OwnerID != 1",
		"127 svc.Bad2 plain err != nil",
		"135 svc.Bad2 plain err != nil",
		"143 svc.Bad2 plain err != nil",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("scanner findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestNotFoundMaskGuard_AllowlistStaleAndUnlisted: an entry with no site is stale, an entry without a
// reason is reported, an unlisted site fails.
func TestNotFoundMaskGuard_AllowlistStaleAndUnlisted(t *testing.T) {
	t.Parallel()
	findings := []notFoundMaskFinding{
		{Site: notFoundMaskSite{"a.go", "F", shapePlain, "err != nil"}},
		{Site: notFoundMaskSite{"a.go", "G", shapeCombined, "err != nil || x == nil"}},
	}
	allow := map[notFoundMaskSite]string{
		{"a.go", "F", shapePlain, "err != nil"}:    "",
		{"a.go", "Gone", shapePlain, "err != nil"}: "a site that no longer exists",
	}
	unlisted, stale, noReason := checkNotFoundMasks(findings, allow)
	if len(unlisted) != 1 || !strings.Contains(unlisted[0], "(G)") {
		t.Fatalf("unlisted = %v, want only G", unlisted)
	}
	if len(stale) != 1 || !strings.Contains(stale[0], "Gone") {
		t.Fatalf("stale = %v, want only Gone", stale)
	}
	if len(noReason) != 1 || !strings.Contains(noReason[0], " F ") {
		t.Fatalf("noReason = %v, want only F", noReason)
	}
}
