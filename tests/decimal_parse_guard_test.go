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

// A decimal written as text that came from outside is parsed only by decimalx.ParseDecimal (the
// length bound, then decimal.NewFromString, then CheckDecimalBounds). shopspring/decimal accepts an
// exponent up to ±2^31, and the first arithmetic on such a value computes 10^|exponent| as a
// big.Int; parsing a long digit string is quadratic.
//
// The guard type-checks the packages that handle outside input (go/packages) and fails on every use
// (a call or a function value) of decimal.NewFromString, RequireFromString, NewFromFloat,
// NewFromFloat32 or NewFromFormattedString, resolved through the type information so that an import
// alias hides nothing. Every entry of the allowlist carries a one-line reason and must match a
// finding (a stale entry fails).

// decimalParsePackages are the guarded package patterns, relative to the repository root: every
// package that handles outside input (requests, list filters, provider answers, task payloads, bot
// updates).
var decimalParsePackages = []string{
	"./internal/handlers/...", "./internal/services/...", "./internal/providers/...", "./internal/core/...",
	"./internal/modules/...", "./internal/worker/...", "./internal/bot/...",
}

// decimalParseFuncs are the forbidden functions of github.com/shopspring/decimal.
var decimalParseFuncs = map[string]bool{
	"NewFromString": true, "RequireFromString": true, "NewFromFloat": true, "NewFromFloat32": true,
	"NewFromFormattedString": true,
}

const decimalPkgPath = "github.com/shopspring/decimal"

// decimalParseSite identifies a finding independently of its line.
type decimalParseSite struct {
	File   string
	Func   string
	Callee string
}

func (s decimalParseSite) String() string { return s.File + " " + s.Func + " " + s.Callee }

// decimalParseAllowlist: each entry needs a reason; a site not listed here is a failure.
var decimalParseAllowlist = map[decimalParseSite]string{
	{"internal/core/decimalx/decimal.go", "ParseDecimal", "decimal.NewFromString"}: "THE shared parser: the text length is bounded before, CheckDecimalBounds runs after",
}

type decimalParseFinding struct {
	Site decimalParseSite
	Pos  token.Position
}

// scanDecimalParses returns every use of a forbidden decimal function in one type-checked file.
func scanDecimalParses(fset *token.FileSet, f *ast.File, info *types.Info, relFile string) []decimalParseFinding {
	var out []decimalParseFinding
	check := func(fnName string, body ast.Node) {
		ast.Inspect(body, func(n ast.Node) bool {
			var id *ast.Ident
			var expr ast.Expr
			switch e := n.(type) {
			case *ast.SelectorExpr:
				id, expr = e.Sel, e
			case *ast.Ident:
				id, expr = e, e
			default:
				return true
			}
			fn, ok := info.Uses[id].(*types.Func)
			if !ok || fn.Pkg() == nil || fn.Pkg().Path() != decimalPkgPath || !decimalParseFuncs[fn.Name()] {
				return true
			}
			if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
				return true // a method of the same name, not the package function
			}
			out = append(out, decimalParseFinding{
				Site: decimalParseSite{File: relFile, Func: fnName, Callee: "decimal." + fn.Name()},
				Pos:  fset.Position(expr.Pos()),
			})
			return false
		})
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Body != nil {
				check(funcDeclName(d), d.Body)
			}
		case *ast.GenDecl: // package-level var initialisers
			check("<package>", d)
		}
	}
	return out
}

func loadDecimalParseFindings(t *testing.T) []decimalParseFinding {
	t.Helper()
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("repo root: %v", err)
	}
	pkgs := guardHostPackages(t, decimalParsePackages...) // the shared load
	if len(pkgs) == 0 {
		t.Fatal("no packages loaded")
	}
	var out []decimalParseFinding
	for _, p := range pkgs {
		for _, e := range p.Errors {
			t.Fatalf("package %s: %v", p.PkgPath, e)
		}
		for _, f := range p.Syntax {
			rel, err := filepath.Rel(root, p.Fset.Position(f.Pos()).Filename)
			if err != nil {
				t.Fatalf("rel path: %v", err)
			}
			out = append(out, scanDecimalParses(p.Fset, f, p.TypesInfo, filepath.ToSlash(rel))...)
		}
	}
	return out
}

func checkDecimalParses(findings []decimalParseFinding, allow map[decimalParseSite]string) (unlisted, stale, noReason []string) {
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

func TestDecimalParseGuard_OnlyThroughTheSharedParser(t *testing.T) {
	t.Parallel()
	findings := loadDecimalParseFindings(t)
	unlisted, stale, noReason := checkDecimalParses(findings, decimalParseAllowlist)
	if len(unlisted) > 0 {
		t.Errorf("direct decimal parses (use decimalx.ParseDecimal, or a request field of type decimalx.Decimal; "+
			"or allowlist the site with a reason):\n%s", strings.Join(unlisted, "\n"))
	}
	if len(stale) > 0 {
		t.Errorf("stale decimal-parse allowlist entries (no matching site any more):\n%s", strings.Join(stale, "\n"))
	}
	if len(noReason) > 0 {
		t.Errorf("decimal-parse allowlist entries without a reason:\n%s", strings.Join(noReason, "\n"))
	}
	t.Logf("%d findings, %d allowlisted", len(findings), len(decimalParseAllowlist))
}

// decimalStubSource stands in for github.com/shopspring/decimal in the planted test.
const decimalStubSource = `package decimal

type Decimal struct{}

func NewFromString(s string) (Decimal, error)          { return Decimal{}, nil }
func RequireFromString(s string) Decimal               { return Decimal{} }
func NewFromFloat(f float64) Decimal                   { return Decimal{} }
func NewFromInt(i int64) Decimal                       { return Decimal{} }
func (Decimal) NewFromString(s string) (Decimal, error) { return Decimal{}, nil }
`

const plantedDecimalSource = `package planted

import (
	dec "github.com/shopspring/decimal"
)

var parse = dec.NewFromString

type handler struct{}

func (h *handler) Bad(s string) {
	_, _ = dec.NewFromString(s)
	_ = dec.RequireFromString(s)
	f := dec.NewFromFloat
	_ = f(1)
	_, _ = parse(s)
}

func Good(s string) {
	_ = dec.NewFromInt(1)
	var d dec.Decimal
	_, _ = d.NewFromString(s)
}
`

// typeCheckWithDecimalStub type-checks the planted source against the stub decimal package.
func typeCheckWithDecimalStub(t *testing.T) (*token.FileSet, *ast.File, *types.Info) {
	t.Helper()
	fset := token.NewFileSet()
	stubFile, err := parser.ParseFile(fset, "decimal.go", decimalStubSource, 0)
	if err != nil {
		t.Fatalf("parse stub: %v", err)
	}
	stub, err := (&types.Config{}).Check(decimalPkgPath, fset, []*ast.File{stubFile}, nil)
	if err != nil {
		t.Fatalf("type-check stub: %v", err)
	}
	f, err := parser.ParseFile(fset, "planted.go", plantedDecimalSource, 0)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	imp := importerFunc(func(path string) (*types.Package, error) {
		if path == decimalPkgPath {
			return stub, nil
		}
		return nil, fmt.Errorf("unexpected import %s", path)
	})
	if _, err := (&types.Config{Importer: imp}).Check("planted", fset, []*ast.File{f}, info); err != nil {
		t.Fatalf("type-check: %v", err)
	}
	return fset, f, info
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

// TestDecimalParseGuard_ScannerFindsPlantedParses: red on every planted use (an alias, a function
// value, a package-level var), silent on NewFromInt and on a method of the same name.
func TestDecimalParseGuard_ScannerFindsPlantedParses(t *testing.T) {
	t.Parallel()
	fset, f, info := typeCheckWithDecimalStub(t)
	var got []string
	for _, fd := range scanDecimalParses(fset, f, info, "planted.go") {
		got = append(got, fmt.Sprintf("%d %s %s", fd.Pos.Line, fd.Site.Func, fd.Site.Callee))
	}
	want := []string{
		"7 <package> decimal.NewFromString", // a package-level function value
		"12 handler.Bad decimal.NewFromString",
		"13 handler.Bad decimal.RequireFromString",
		"14 handler.Bad decimal.NewFromFloat", // a function value
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("scanner findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestDecimalParseGuard_AllowlistStaleAndUnlisted: an entry with no matching site is stale, a site
// with no entry is unlisted, an entry without a reason is reported.
func TestDecimalParseGuard_AllowlistStaleAndUnlisted(t *testing.T) {
	t.Parallel()
	fset, f, info := typeCheckWithDecimalStub(t)
	findings := scanDecimalParses(fset, f, info, "planted.go")
	allow := map[decimalParseSite]string{
		{"planted.go", "<package>", "decimal.NewFromString"}:        "reason",
		{"planted.go", "handler.Bad", "decimal.NewFromString"}:      "reason",
		{"planted.go", "handler.Bad", "decimal.NewFromFloat"}:       "",
		{"planted.go", "handler.Gone", "decimal.RequireFromString"}: "a site that no longer exists",
	}
	unlisted, stale, noReason := checkDecimalParses(findings, allow)
	if len(unlisted) != 1 || !strings.Contains(unlisted[0], "RequireFromString") {
		t.Fatalf("unlisted = %v, want only the RequireFromString site", unlisted)
	}
	if len(stale) != 1 || !strings.Contains(stale[0], "handler.Gone") {
		t.Fatalf("stale = %v, want only handler.Gone", stale)
	}
	if len(noReason) != 1 || !strings.Contains(noReason[0], "NewFromFloat") {
		t.Fatalf("noReason = %v, want only NewFromFloat", noReason)
	}
}
