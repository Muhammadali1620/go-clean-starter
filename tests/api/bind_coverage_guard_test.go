package server_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

// Every decimal of a request body is bounded in ONE place. The handlers bind through
// utils.BindAndValidate; a request decimal is a decimalx.Decimal (bounded at decoding, before its
// text is parsed), and BindAndValidate walks the bound struct with utils.CheckDecimalsIn. This
// file enumerates the bind sites mechanically (go/packages over internal/handlers and
// internal/modules) and fails when a target that contains a decimal is bound by anything but
// BindAndValidate, holds a raw decimal.Decimal / NullDecimal (it must be decimalx.Decimal), or hides
// one in an unexported field. bind_validate_routes_test.go proves the 400 over the real router.

const (
	bindUtilsPkg    = "new_project/internal/core/utils"
	bindDecimalxPkg = "new_project/internal/core/decimalx"
	bindDecimalPkg  = "github.com/shopspring/decimal"
	bindEchoPkg     = "github.com/labstack/echo/v4"
)

// bindLeaf is a decimal leaf of a bound type: its JSON path (field names, "[]" for an array element,
// "{}" for a map value) and its kind.
type bindLeaf struct {
	Path []string
	Kind string // "request" (decimalx.Decimal), "raw" (decimal.Decimal / NullDecimal)
}

// bindShape is what a bound target type holds.
type bindShape struct {
	Leaves     []bindLeaf
	Unexported []string // decimal-holding fields a decoder cannot set
}

func (s bindShape) hasDecimal() bool { return len(s.Leaves) > 0 || len(s.Unexported) > 0 }

func namedIs(t types.Type, pkg, name string) bool {
	n, ok := t.(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == pkg && n.Obj().Name() == name
}

// bindShapeOf walks a type like encoding/json does: pointers, slices, arrays, map values, exported
// fields and embedded structs (flattened unless they carry a json name).
func bindShapeOf(t types.Type) bindShape {
	var s bindShape
	var walk func(t types.Type, path []string, seen map[types.Type]bool)
	walk = func(t types.Type, path []string, seen map[types.Type]bool) {
		switch {
		case namedIs(t, bindDecimalxPkg, "Decimal"):
			s.Leaves = append(s.Leaves, bindLeaf{Path: path, Kind: "request"})
			return
		case namedIs(t, bindDecimalPkg, "Decimal"), namedIs(t, bindDecimalPkg, "NullDecimal"):
			s.Leaves = append(s.Leaves, bindLeaf{Path: path, Kind: "raw"})
			return
		}
		if seen[t] {
			return
		}
		seen[t] = true
		defer delete(seen, t)
		switch u := t.Underlying().(type) {
		case *types.Pointer:
			walk(u.Elem(), path, seen)
		case *types.Slice:
			walk(u.Elem(), append(append([]string{}, path...), "[]"), seen)
		case *types.Array:
			walk(u.Elem(), append(append([]string{}, path...), "[]"), seen)
		case *types.Map:
			if kv := bindShapeOf(u.Key()); kv.hasDecimal() {
				s.Leaves = append(s.Leaves, bindLeaf{Path: append(append([]string{}, path...), "{key}"), Kind: "raw"})
			}
			walk(u.Elem(), append(append([]string{}, path...), "{}"), seen)
		case *types.Struct:
			for i := 0; i < u.NumFields(); i++ {
				f := u.Field(i)
				tag := reflectTagName(u.Tag(i))
				if tag == "-" {
					continue
				}
				if !f.Exported() && !f.Embedded() {
					if bindShapeOf(f.Type()).hasDecimal() {
						s.Unexported = append(s.Unexported, strings.Join(append(append([]string{}, path...), f.Name()), "."))
					}
					continue
				}
				if f.Embedded() && tag == "" {
					walk(f.Type(), path, seen)
					continue
				}
				name := tag
				if name == "" {
					name = f.Name()
				}
				walk(f.Type(), append(append([]string{}, path...), name), seen)
			}
		}
	}
	walk(t, nil, map[types.Type]bool{})
	return s
}

// reflectTagName returns the name a request gives a field, as the validator's messages do
// (server.requestFieldName): the json tag, else the query, form or param tag (a path-only field); "" when none is set, "-" when json says so.
func reflectTagName(tag string) string {
	for _, key := range []string{"json", "query", "form", "param"} {
		m := regexp.MustCompile(key + `:"([^"]*)"`).FindStringSubmatch(tag)
		if m == nil {
			continue
		}
		if name := strings.SplitN(m[1], ",", 2)[0]; name != "" {
			return name
		}
	}
	return ""
}

// bindSite is one call that decodes request data into a value.
type bindSite struct {
	File    string
	Line    int
	Recv    string // handler type ("" for a function)
	Method  string
	Callee  string
	Covered bool // utils.BindAndValidate
	Target  string
	Shape   bindShape
	Type    types.Type // the bound type (pointer removed); the number guard walks its numeric leaves
}

// bindScan returns the bind sites of a type-checked package and, per handler method, the sibling
// methods it calls on its receiver (to attribute a bind inside a helper to the routed method).
func bindScan(fset *token.FileSet, files []*ast.File, info *types.Info, root string) ([]bindSite, map[string][]string) {
	var sites []bindSite
	calls := map[string][]string{}
	for _, f := range files {
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			recv := ""
			if fd.Recv != nil && len(fd.Recv.List) == 1 {
				rt := fd.Recv.List[0].Type
				if star, ok := rt.(*ast.StarExpr); ok {
					rt = star.X
				}
				if id, ok := rt.(*ast.Ident); ok {
					recv = id.Name
				}
			}
			key := recv + "." + fd.Name.Name
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				fn, ok := info.Uses[sel.Sel].(*types.Func)
				if !ok || fn.Pkg() == nil {
					return true
				}
				sig := fn.Type().(*types.Signature)
				var target ast.Expr
				covered := false
				switch {
				case fn.Pkg().Path() == bindUtilsPkg && fn.Name() == "BindAndValidate" && len(call.Args) == 2:
					target, covered = call.Args[1], true
				case fn.Pkg().Path() == bindEchoPkg && strings.HasPrefix(fn.Name(), "Bind"):
					for i := 0; i < sig.Params().Len() && i < len(call.Args); i++ {
						if it, ok := sig.Params().At(i).Type().Underlying().(*types.Interface); ok && it.Empty() {
							target = call.Args[i]
						}
					}
				case (fn.Pkg().Path() == "encoding/json" || fn.Pkg().Path() == "encoding/xml") && fn.Name() == "Unmarshal" && len(call.Args) == 2:
					target = call.Args[1]
				case (fn.Pkg().Path() == "encoding/json" || fn.Pkg().Path() == "encoding/xml") && fn.Name() == "Decode" && len(call.Args) == 1:
					target = call.Args[0]
				default:
					if sig.Recv() != nil && recv != "" {
						rt := sig.Recv().Type()
						if p, ok := rt.(*types.Pointer); ok {
							rt = p.Elem()
						}
						if n, ok := rt.(*types.Named); ok && n.Obj().Name() == recv && n.Obj().Pkg() == fn.Pkg() {
							calls[key] = append(calls[key], recv+"."+fn.Name())
						}
					}
					return true
				}
				if target == nil {
					return true
				}
				tt := info.TypeOf(target)
				if p, ok := tt.(*types.Pointer); ok {
					tt = p.Elem()
				}
				pos := fset.Position(call.Pos())
				rel, err := filepath.Rel(root, pos.Filename)
				if err != nil {
					rel = pos.Filename
				}
				sites = append(sites, bindSite{
					File: filepath.ToSlash(rel), Line: pos.Line, Recv: recv, Method: fd.Name.Name,
					Callee: types.ExprString(call.Fun), Covered: covered, Target: types.TypeString(tt, func(p *types.Package) string { return p.Name() }), Shape: bindShapeOf(tt), Type: tt,
				})
				return true
			})
		}
	}
	return sites, calls
}

// bindViolations: a decimal-holding target bound outside BindAndValidate, a raw decimal in a target,
// a decimal in an unexported field.
func bindViolations(sites []bindSite) []string {
	var out []string
	for _, s := range sites {
		where := fmt.Sprintf("%s:%d %s.%s %s(%s)", s.File, s.Line, s.Recv, s.Method, s.Callee, s.Target)
		if s.Shape.hasDecimal() && !s.Covered {
			out = append(out, where+": a target with a decimal must be bound by utils.BindAndValidate")
		}
		for _, l := range s.Shape.Leaves {
			if l.Kind == "raw" {
				out = append(out, where+": raw decimal at "+strings.Join(l.Path, ".")+" (use decimalx.Decimal)")
			}
		}
		for _, u := range s.Shape.Unexported {
			out = append(out, where+": decimal in unexported field "+u)
		}
	}
	sort.Strings(out)
	return out
}

func bindLoadHandlers(t *testing.T) ([]bindSite, map[string][]string) {
	t.Helper()
	root := bindRepoRoot(t)
	cfg := &packages.Config{Dir: root, Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo}
	pkgs, err := packages.Load(cfg, "./internal/handlers/...", "./internal/modules/...")
	require.NoError(t, err)
	// Not blind: the handler layer and the modules are loaded (the planted tests prove the scanner).
	require.GreaterOrEqual(t, len(pkgs), 3, "the handler packages must load")
	var sites []bindSite
	calls := map[string][]string{}
	for _, p := range pkgs {
		require.Empty(t, p.Errors, p.PkgPath)
		s, c := bindScan(p.Fset, p.Syntax, p.TypesInfo, root)
		sites = append(sites, s...)
		for k, v := range c {
			calls[k] = append(calls[k], v...)
		}
	}
	return sites, calls
}

func bindRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, parent, dir, "go.mod not found")
		dir = parent
	}
}

// TestBindCoverage_EveryDecimalTargetIsBounded: the static half over the real handlers.
func TestBindCoverage_EveryDecimalTargetIsBounded(t *testing.T) {
	t.Parallel()
	sites, _ := bindLoadHandlers(t)
	if v := bindViolations(sites); len(v) > 0 {
		t.Fatalf("request decimals outside the bounded path:\n%s", strings.Join(v, "\n"))
	}
}

// bindPlanted* stand in for the real packages in the planted scan.
var bindPlantedStubs = map[string]string{
	bindDecimalPkg: `package decimal
type Decimal struct{ v int }
type NullDecimal struct { Decimal Decimal; Valid bool }`,
	bindDecimalxPkg: `package decimalx
import "github.com/shopspring/decimal"
type Decimal struct{ decimal.Decimal }`,
	bindEchoPkg: `package echo
type Context interface { Bind(i interface{}) error }`,
	bindUtilsPkg: `package utils
import "github.com/labstack/echo/v4"
func BindAndValidate(c echo.Context, req interface{}) error { return c.Bind(req) }`,
}

const bindPlantedHandlers = `package handlers

import (
	"encoding/json"

	"github.com/labstack/echo/v4"
	"github.com/shopspring/decimal"

	"new_project/internal/core/decimalx"
	"new_project/internal/core/utils"
)

type goodReq struct {
	Amount decimalx.Decimal ` + "`json:\"amount\"`" + `
	Items  []struct{ P *decimalx.Decimal ` + "`json:\"p\"`" + ` } ` + "`json:\"items\"`" + `
}

type rawReq struct {
	Amount decimal.Decimal ` + "`json:\"amount\"`" + `
}

type hiddenReq struct {
	amount decimalx.Decimal
}

type plainReq struct{ Name string }

type H struct{}

func (h *H) Good(c echo.Context) error { var r goodReq; return utils.BindAndValidate(c, &r) }
func (h *H) BypassBind(c echo.Context) error { var r goodReq; return c.Bind(&r) }
func (h *H) BypassJSON(b []byte) error { var r map[string]decimalx.Decimal; return json.Unmarshal(b, &r) }
func (h *H) Raw(c echo.Context) error { var r rawReq; return utils.BindAndValidate(c, &r) }
func (h *H) Hidden(c echo.Context) error { var r hiddenReq; return utils.BindAndValidate(c, &r) }
func (h *H) Plain(c echo.Context) error { var r plainReq; return c.Bind(&r) }
func (h *H) Routed(c echo.Context) error { return h.helper(c) }
func (h *H) helper(c echo.Context) error { var r goodReq; return utils.BindAndValidate(c, &r) }
`

// TestBindCoverage_ScannerOnPlantedHandlers: red on a bypassing bind, a raw decimal and an
// unexported decimal; silent on the covered and decimal-free binds; a helper's bind is attributed
// to the method that calls it.
func TestBindCoverage_ScannerOnPlantedHandlers(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	checked := map[string]*types.Package{}
	var imp importerFunc
	imp = func(path string) (*types.Package, error) {
		if p, ok := checked[path]; ok {
			return p, nil
		}
		if path == "encoding/json" {
			f, err := parser.ParseFile(fset, "json.go", "package json\nfunc Unmarshal(data []byte, v any) error { return nil }", 0)
			if err != nil {
				return nil, err
			}
			p, err := (&types.Config{}).Check(path, fset, []*ast.File{f}, nil)
			checked[path] = p
			return p, err
		}
		src, ok := bindPlantedStubs[path]
		if !ok {
			return nil, fmt.Errorf("unexpected import %s", path)
		}
		f, err := parser.ParseFile(fset, path+".go", src, 0)
		if err != nil {
			return nil, err
		}
		p, err := (&types.Config{Importer: imp}).Check(path, fset, []*ast.File{f}, nil)
		checked[path] = p
		return p, err
	}
	f, err := parser.ParseFile(fset, "/planted/handlers.go", bindPlantedHandlers, 0)
	require.NoError(t, err)
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	_, err = (&types.Config{Importer: imp}).Check("new_project/internal/handlers", fset, []*ast.File{f}, info)
	require.NoError(t, err)

	sites, calls := bindScan(fset, []*ast.File{f}, info, "/planted")
	v := bindViolations(sites)
	joined := strings.Join(v, "\n")
	assert.Len(t, v, 4, joined)
	assert.Contains(t, joined, "H.BypassBind c.Bind(handlers.goodReq): a target with a decimal must be bound by utils.BindAndValidate")
	assert.Contains(t, joined, "H.BypassJSON json.Unmarshal(map[string]decimalx.Decimal): a target with a decimal")
	assert.Contains(t, joined, "H.Raw utils.BindAndValidate(handlers.rawReq): raw decimal at amount")
	assert.Contains(t, joined, "H.Hidden utils.BindAndValidate(handlers.hiddenReq): decimal in unexported field amount")
	assert.Equal(t, []string{"H.helper"}, calls["H.Routed"])

	for _, s := range sites {
		if s.Method == "Good" {
			var paths []string
			for _, l := range s.Shape.Leaves {
				paths = append(paths, strings.Join(l.Path, "."))
			}
			assert.Equal(t, []string{"amount", "items.[].p"}, paths)
		}
	}
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }
