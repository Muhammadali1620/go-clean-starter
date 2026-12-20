package tests

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Number guards next to the request-field guard (tests/api/f3_number_limits_guard_test.go):
//
//  1. A number parsed by hand from a query, path or form parameter (strconv.Atoi / ParseInt /
//     ParseUint / ParseFloat) in internal/handlers, internal/core/utils, internal/core/middleware or
//     internal/modules is a site with stated limits:
//     every site is on numHandParsedNumbers with the limits it applies; a new site fails, a stale
//     entry fails.
//  2. "At most two decimals" has ONE implementation, decimalx.HasAtMostTwoDecimals (self-safe: it
//     bounds the value first). A local copy (x.Equal(x.Round(2)), x.Round(2).Equal(x), the same
//     with Cmp) anywhere in internal/ outside internal/core/decimalx fails.

// The request paths: handlers, the request helpers and the middleware (config parsing is not a request).
var numHandParsedDirs = []string{"internal/handlers", "internal/core/utils", "internal/core/middleware", "internal/modules"}

var numHandParsedFuncs = map[string]bool{"Atoi": true, "ParseInt": true, "ParseUint": true, "ParseFloat": true}

// numHandParsedNumbers: file, function and callee of every hand-parsed number, with its limits.
var numHandParsedNumbers = map[decimalParseSite]string{
	{"internal/core/utils/http_utils.go", "ParseIntInRange", "strconv.ParseInt"}: "THE request integer parser: every caller states [min, max]; malformed or out of range = 400 naming the parameter and the limits",
	// >>> module: auth
	{"internal/modules/auth/jwt_service.go", "JwtService.validate", "strconv.ParseInt"}: "the subject of a token whose signature and expiry were verified first; < 1 or malformed = the uniform invalid-token answer",
	// <<< module: auth
	// >>> module: ws
	{"internal/modules/ws/ticket.go", "parseTicketValue", "strconv.ParseInt"}: "the server's own stored ticket value (written by Issue, read back from the cache), never request input; < 1 or malformed = a 500 (a server bug)",
	// <<< module: ws
}

type numHandParsedFinding struct {
	Site decimalParseSite
	Pos  token.Position
}

// scanHandParsed returns the strconv number parses of one file (syntax only; the import name of
// strconv is resolved, so an alias hides nothing).
func scanHandParsed(fset *token.FileSet, f *ast.File, relFile string) []numHandParsedFinding {
	name := ""
	for _, imp := range f.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p == "strconv" {
			name = "strconv"
			if imp.Name != nil {
				name = imp.Name.Name
			}
		}
	}
	if name == "" {
		return nil
	}
	var out []numHandParsedFinding
	check := func(fn string, body ast.Node) {
		ast.Inspect(body, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == name && numHandParsedFuncs[sel.Sel.Name] {
				out = append(out, numHandParsedFinding{
					Site: decimalParseSite{File: relFile, Func: fn, Callee: "strconv." + sel.Sel.Name},
					Pos:  fset.Position(sel.Pos()),
				})
			}
			return true
		})
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Body != nil {
				check(funcDeclName(d), d.Body)
			}
		case *ast.GenDecl:
			check("<package>", d)
		}
	}
	return out
}

func loadHandParsed(t *testing.T) []numHandParsedFinding {
	t.Helper()
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("repo root: %v", err)
	}
	var out []numHandParsedFinding
	fset := token.NewFileSet()
	for _, dir := range numHandParsedDirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
				return err
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			out = append(out, scanHandParsed(fset, f, filepath.ToSlash(rel))...)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	return out
}

func checkHandParsed(findings []numHandParsedFinding, allow map[decimalParseSite]string) (unlisted, stale []string) {
	matched := map[decimalParseSite]bool{}
	for _, f := range findings {
		if _, ok := allow[f.Site]; ok {
			matched[f.Site] = true
			continue
		}
		unlisted = append(unlisted, fmt.Sprintf("%s:%d: %s (%s)", f.Site.File, f.Pos.Line, f.Site.Callee, f.Site.Func))
	}
	for site, reason := range allow {
		if strings.TrimSpace(reason) == "" {
			stale = append(stale, site.String()+": no reason")
		} else if !matched[site] {
			stale = append(stale, site.String()+": no such site")
		}
	}
	sort.Strings(unlisted)
	sort.Strings(stale)
	return unlisted, stale
}

func TestNumberParse_HandParsedNumbers_EverySiteHasStatedLimits(t *testing.T) {
	t.Parallel()
	findings := loadHandParsed(t)
	unlisted, stale := checkHandParsed(findings, numHandParsedNumbers)
	if len(unlisted) > 0 {
		t.Errorf("hand-parsed request numbers without stated limits (bound the value, then list the site with its limits):\n%s", strings.Join(unlisted, "\n"))
	}
	if len(stale) > 0 {
		t.Errorf("stale numHandParsedNumbers entries:\n%s", strings.Join(stale, "\n"))
	}
	t.Logf("%d hand-parsed sites, %d entries", len(findings), len(numHandParsedNumbers))
}

const numPlantedHandParsed = `package planted

import (
	sc "strconv"
	"strings"
)

func (h *handler) Page(q string) int { n, _ := sc.Atoi(q); return n }
func Coord(q string) float64       { f, _ := sc.ParseFloat(q, 64); return f }
func Text(q string) string         { return strings.ToUpper(q) + sc.Itoa(1) }
`

func TestNumberParse_HandParsedNumbers_Planted(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "planted.go", numPlantedHandParsed, 0)
	if err != nil {
		t.Fatal(err)
	}
	findings := scanHandParsed(fset, f, "planted.go")
	unlisted, stale := checkHandParsed(findings, map[decimalParseSite]string{
		{"planted.go", "handler.Page", "strconv.Atoi"}: "planted",
		{"planted.go", "Gone", "strconv.Atoi"}:         "a site that no longer exists",
	})
	if len(unlisted) != 1 || !strings.Contains(unlisted[0], "strconv.ParseFloat (Coord)") {
		t.Fatalf("unlisted = %v, want only Coord's ParseFloat (an alias, Itoa ignored)", unlisted)
	}
	if len(stale) != 1 || !strings.Contains(stale[0], "Gone") {
		t.Fatalf("stale = %v, want only Gone", stale)
	}
}

// ---------- local two-decimals copies ----------

var numRoundMethods = map[string]bool{"Round": true, "RoundBank": true, "RoundDown": true, "RoundUp": true, "RoundCeil": true, "RoundFloor": true, "Truncate": true}

// scanCentsCopies finds x.Equal(x.Round(2)), x.Round(2).Equal(x) and the Cmp forms on a decimal.
func scanCentsCopies(fset *token.FileSet, f *ast.File, info *types.Info, relFile string) []string {
	isRound2 := func(e ast.Expr) (ast.Expr, bool) {
		call, ok := e.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return nil, false
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !numRoundMethods[sel.Sel.Name] {
			return nil, false
		}
		if lit, ok := call.Args[0].(*ast.BasicLit); !ok || lit.Value != "2" {
			return nil, false
		}
		fn, ok := info.Uses[sel.Sel].(*types.Func)
		if !ok || fn.Pkg() == nil || fn.Pkg().Path() != decimalPkgPath {
			return nil, false
		}
		return sel.X, true
	}
	var out []string
	check := func(fn string, body ast.Node) {
		ast.Inspect(body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "Equal" && sel.Sel.Name != "Cmp") {
				return true
			}
			same := func(a, b ast.Expr) bool { return types.ExprString(a) == types.ExprString(b) }
			if x, ok := isRound2(call.Args[0]); ok && same(x, sel.X) {
				out = append(out, fmt.Sprintf("%s:%d (%s): %s", relFile, fset.Position(call.Pos()).Line, fn, types.ExprString(call)))
			} else if x, ok := isRound2(sel.X); ok && same(x, call.Args[0]) {
				out = append(out, fmt.Sprintf("%s:%d (%s): %s", relFile, fset.Position(call.Pos()).Line, fn, types.ExprString(call)))
			}
			return true
		})
	}
	for _, decl := range f.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && fd.Body != nil {
			check(funcDeclName(fd), fd.Body)
		}
	}
	return out
}

func TestNumberParse_TwoDecimals_OnlyTheSharedCheck(t *testing.T) {
	t.Parallel()
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("repo root: %v", err)
	}
	pkgs := guardHostPackages(t, "./internal/...") // the shared load
	var copies []string
	files := 0
	for _, p := range pkgs {
		if p.PkgPath == guardModule+"/internal/core/decimalx" {
			continue
		}
		for _, e := range p.Errors {
			t.Fatalf("package %s: %v", p.PkgPath, e)
		}
		for _, f := range p.Syntax {
			files++
			rel, _ := filepath.Rel(root, p.Fset.Position(f.Pos()).Filename)
			copies = append(copies, scanCentsCopies(p.Fset, f, p.TypesInfo, filepath.ToSlash(rel))...)
		}
	}
	if files < 30 {
		t.Fatalf("only %d files scanned", files)
	}
	if len(copies) > 0 {
		sort.Strings(copies)
		t.Errorf("local two-decimals checks (call decimalx.HasAtMostTwoDecimals, which bounds the value first):\n%s", strings.Join(copies, "\n"))
	}
}

const numPlantedCents = `package planted

import "github.com/shopspring/decimal"

func a(d decimal.Decimal) bool { return d.Equal(d.Round(2)) }
func b(d decimal.Decimal) bool { return d.Round(2).Equal(d) }
func c(d decimal.Decimal) bool { return d.Cmp(d.Truncate(2)) == 0 }
func ok1(d decimal.Decimal) bool { return d.Equal(d.Round(0)) }
func ok2(d, e decimal.Decimal) bool { return d.Equal(e.Round(2)) }
`

const numCentsStub = `package decimal

type Decimal struct{}

func (d Decimal) Equal(o Decimal) bool      { return true }
func (d Decimal) Cmp(o Decimal) int         { return 0 }
func (d Decimal) Round(p int32) Decimal     { return d }
func (d Decimal) Truncate(p int32) Decimal  { return d }
`

func TestNumberParse_TwoDecimals_Planted(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	stubFile, err := parser.ParseFile(fset, "decimal.go", numCentsStub, 0)
	if err != nil {
		t.Fatal(err)
	}
	stub, err := (&types.Config{}).Check(decimalPkgPath, fset, []*ast.File{stubFile}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f, err := parser.ParseFile(fset, "planted.go", numPlantedCents, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	imp := importerFunc(func(path string) (*types.Package, error) {
		if path == decimalPkgPath {
			return stub, nil
		}
		return nil, fmt.Errorf("unexpected import %s", path)
	})
	if _, err := (&types.Config{Importer: imp}).Check("planted", fset, []*ast.File{f}, info); err != nil {
		t.Fatal(err)
	}
	got := scanCentsCopies(fset, f, info, "planted.go")
	want := []string{
		"planted.go:5 (a): d.Equal(d.Round(2))",
		"planted.go:6 (b): d.Round(2).Equal(d)",
		"planted.go:7 (c): d.Cmp(d.Truncate(2))",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
