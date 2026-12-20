package server_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/decimalx"
	"new_project/internal/core/server"
)

// Every number a request can set has explicit limits. This guard walks the type bound at every
// bind site of internal/handlers and internal/modules (the bind-coverage scan) like encoding/json does and checks each numeric leaf
// (int*, uint*, float*, decimalx.Decimal) against the validate tag IN FORCE for it:
//   - a leaf under a slice or map whose field has no `dive` has no tag in force (the validator never
//     reaches it), whatever the element's own tags say;
//   - an integer or float needs a lower and an upper bound; an int64 id (json name `id`, `*_id`, or
//     an element of `*_ids`) only a lower bound: it is a lookup, its type is its upper limit;
//   - a decimal needs a lower bound, an upper bound and the scale (`cents`), stated with the decimal
//     tags (the builtin range tags panic on a struct) or the money aliases;
//   - `required` on a non-pointer decimal never runs (the validator skips it on a struct) and states
//     a limit that does not exist: refused; so is `omitempty` there (an omitted value, the zero
//     struct, skips every rule after it), and every builtin rule that panics on a struct (range
//     rules, oneof, latitude, longitude);
//   - a decimal tag parameter must parse.
//
// A leaf whose limits live in a service (a rule over two fields, a provider protocol) is on
// numServiceBounded with the function and the limits; a stale entry (no such leaf, or a leaf that is
// now bounded by its tags) fails.

// numNumLeaf is a numeric leaf of a bound type with the validate tag in force for it.
type numNumLeaf struct {
	Path    []string
	Kind    string // "int", "float", "decimal"
	Tag     string // the tag in force ("" when none)
	Pointer bool   // the field holding the leaf is a pointer
	Dead    bool   // under a slice or map without dive: no tag runs
}

func (l numNumLeaf) path() string { return strings.Join(l.Path, ".") }

// numNumLeaves walks t; tag is the validate tag in force for t itself.
func numNumLeaves(t types.Type) []numNumLeaf {
	var out []numNumLeaf
	var walk func(t types.Type, path []string, tag string, ptr, dead bool, seen map[types.Type]bool)
	walk = func(t types.Type, path []string, tag string, ptr, dead bool, seen map[types.Type]bool) {
		add := func(kind string) {
			if dead {
				tag = ""
			}
			out = append(out, numNumLeaf{Path: append([]string{}, path...), Kind: kind, Tag: tag, Pointer: ptr, Dead: dead})
		}
		switch {
		case namedIs(t, bindDecimalxPkg, "Decimal"), namedIs(t, bindDecimalPkg, "Decimal"):
			add("decimal")
			return
		case namedIs(t, bindDecimalxPkg, "Money"), namedIs(t, bindDecimalPkg, "NullDecimal"):
			add("decimal")
			return
		}
		if b, ok := t.Underlying().(*types.Basic); ok {
			switch {
			case b.Info()&types.IsInteger != 0:
				add("int")
			case b.Info()&types.IsFloat != 0:
				add("float")
			}
			return
		}
		if seen[t] {
			return
		}
		seen[t] = true
		defer delete(seen, t)
		child := func(p ...string) []string { return append(append([]string{}, path...), p...) }
		switch u := t.Underlying().(type) {
		case *types.Pointer:
			walk(u.Elem(), path, tag, true, dead, seen)
		case *types.Slice, *types.Array, *types.Map:
			var elem types.Type
			mark := "[]"
			switch c := u.(type) {
			case *types.Slice:
				elem = c.Elem()
			case *types.Array:
				elem = c.Elem()
			case *types.Map:
				elem, mark = c.Elem(), "{}"
			}
			elemTag, hasDive := numAfterDive(tag)
			walk(elem, child(mark), elemTag, false, dead || !hasDive, seen)
		case *types.Struct:
			for i := 0; i < u.NumFields(); i++ {
				f := u.Field(i)
				name := reflectTagName(u.Tag(i))
				if name == "-" || (!f.Exported() && !f.Embedded()) {
					continue
				}
				ftag := reflect.StructTag(u.Tag(i)).Get("validate")
				if f.Embedded() && name == "" {
					walk(f.Type(), path, ftag, false, dead, seen)
					continue
				}
				if name == "" {
					name = f.Name()
				}
				walk(f.Type(), child(name), ftag, false, dead, seen)
			}
		}
	}
	walk(t, nil, "", false, false, map[types.Type]bool{})
	return out
}

// numAfterDive returns the part of a slice field's tag that applies to its elements.
func numAfterDive(tag string) (string, bool) {
	parts := strings.Split(tag, ",")
	for i, p := range parts {
		if p == "dive" {
			return strings.Join(parts[i+1:], ","), true
		}
	}
	return "", false
}

var (
	numLowerTags   = map[string]bool{"min": true, "gte": true, "gt": true, "oneof": true, "latitude": true, "longitude": true, server.TagDecimalGT: true, server.TagDecimalGTE: true, server.TagMoney: true, server.TagMoneyPos: true}
	numUpperTags   = map[string]bool{"max": true, "lte": true, "lt": true, "oneof": true, "latitude": true, "longitude": true, server.TagDecimalLTE: true, server.TagMoney: true, server.TagMoneyPos: true, server.TagMoneyCap: true}
	numScaleTags   = map[string]bool{server.TagCents: true, server.TagMoney: true, server.TagMoneyPos: true}
	numBuiltinCmp  = map[string]bool{"min": true, "max": true, "gt": true, "gte": true, "lt": true, "lte": true, "eq": true, "ne": true, "oneof": true, "latitude": true, "longitude": true}
	numDecimalTags = map[string]bool{server.TagDecimalGT: true, server.TagDecimalGTE: true, server.TagDecimalLTE: true, server.TagCents: true, server.TagMoney: true, server.TagMoneyPos: true, server.TagMoneyCap: true}
)

// numIsID: an int64 lookup id by its JSON name.
func numIsID(l numNumLeaf) bool {
	n := len(l.Path)
	if n == 0 || l.Kind != "int" {
		return false
	}
	last := l.Path[n-1]
	if last == "[]" && n >= 2 {
		return strings.HasSuffix(l.Path[n-2], "_ids")
	}
	return last == "id" || strings.HasSuffix(last, "_id")
}

// numLeafProblems lists what is wrong with one leaf ("" problems = bounded).
func numLeafProblems(l numNumLeaf) []string {
	var lower, upper, scale bool
	var problems []string
	for _, rule := range strings.Split(l.Tag, ",") {
		name, param, _ := strings.Cut(rule, "=")
		lower = lower || numLowerTags[name]
		upper = upper || numUpperTags[name]
		scale = scale || numScaleTags[name]
		if l.Kind == "decimal" && numBuiltinCmp[name] {
			problems = append(problems, "builtin rule '"+name+"' on a decimal (it panics; use dgt/dgte/dlte)")
		}
		if l.Kind != "decimal" && numDecimalTags[name] {
			problems = append(problems, "decimal rule '"+name+"' on a non-decimal (it always fails)")
		}
		if name == server.TagDecimalGT || name == server.TagDecimalGTE || name == server.TagDecimalLTE {
			if _, err := decimalx.ParseDecimal(param); err != nil {
				problems = append(problems, "unparsable parameter of '"+name+"'")
			}
		}
		if name == "required" && l.Kind == "decimal" && !l.Pointer {
			problems = append(problems, "'required' on a non-pointer decimal never runs (a dead tag)")
		}
		if name == "omitempty" && l.Kind == "decimal" && !l.Pointer {
			problems = append(problems, "'omitempty' on a non-pointer decimal skips an omitted value (0): a dead tag")
		}
	}
	switch {
	case l.Kind == "decimal" && !(lower && upper && scale):
		problems = append(problems, fmt.Sprintf("decimal without its limits (lower %v, upper %v, scale %v)", lower, upper, scale))
	case l.Kind != "decimal" && numIsID(l) && !lower:
		problems = append(problems, "id without a lower bound")
	case l.Kind != "decimal" && !numIsID(l) && !(lower && upper):
		problems = append(problems, fmt.Sprintf("%s without its limits (lower %v, upper %v)", l.Kind, lower, upper))
	}
	if l.Dead {
		problems = append(problems, "under a slice or map without dive: no tag runs")
	}
	return problems
}

// numServiceBounded: leaves whose limits a service applies (a rule over two fields, a provider
// protocol). Each entry names where and what.
var numServiceBounded = map[string]string{
	// An optional module's entries sit in its block (MODULARITY.md): removing the module deletes them.
	// >>> module: ws
	"ws.Envelope.payload.[]": "the raw JSON bytes of a WebSocket message's payload (json.RawMessage), bounded as a whole by the read limit (WS_MAX_MESSAGE_BYTES, close 1009); a handler decodes and bounds its own payload",
	"ws.hubMessage.d.[]":     "the raw bytes of a hub message from another process of the deployment (Redis, never a client): Hub.receive drops one over WS_MAX_MESSAGE_BYTES",
	"ws.hubMessage.keep":     "a session id in a hub message from another process (Redis, never a client): a lookup; Hub.receive ignores a kick whose user id is below 1",
	"ws.hubMessage.s":        "a session id in a hub message from another process (Redis, never a client): a lookup; Hub.receive ignores a kick whose user id is below 1",
	"ws.hubMessage.u":        "a user id in a hub message from another process (Redis, never a client): a lookup; Hub.receive ignores one below 1",
	// <<< module: ws
}

// numViolations checks every leaf of every bound type against the allowlist.
func numViolations(sites []bindSite, allow map[string]string) (violations, stale []string, leaves int) {
	seenType := map[string]bool{}
	present := map[string]bool{}
	bounded := map[string]bool{}
	for _, s := range sites {
		if s.Type == nil || seenType[s.Target] {
			continue
		}
		seenType[s.Target] = true
		for _, l := range numNumLeaves(s.Type) {
			leaves++
			key := s.Target + "." + l.path()
			present[key] = true
			problems := numLeafProblems(l)
			if len(problems) == 0 {
				bounded[key] = true
				continue
			}
			if _, ok := allow[key]; ok && !numHardProblem(problems) {
				continue
			}
			violations = append(violations, fmt.Sprintf("%s (tag %q; bound at %s:%d): %s", key, l.Tag, s.File, s.Line, strings.Join(problems, "; ")))
		}
	}
	for key, reason := range allow {
		switch {
		case strings.TrimSpace(reason) == "":
			stale = append(stale, key+": no reason")
		case !present[key]:
			stale = append(stale, key+": no such leaf")
		case bounded[key]:
			stale = append(stale, key+": now bounded by its tags")
		}
	}
	sort.Strings(violations)
	sort.Strings(stale)
	return violations, stale, leaves
}

// numHardProblem: a problem the allowlist cannot excuse (a tag that panics, never runs or cannot parse).
func numHardProblem(problems []string) bool {
	for _, p := range problems {
		if strings.Contains(p, "builtin rule") || strings.Contains(p, "dead tag") || strings.Contains(p, "unparsable") || strings.Contains(p, "on a non-decimal") {
			return true
		}
	}
	return false
}

// TestNumberLimits_EveryNumericRequestFieldIsBounded: the static guard over the real handlers.
func TestNumberLimits_EveryNumericRequestFieldIsBounded(t *testing.T) {
	t.Parallel()
	sites, _ := bindLoadHandlers(t)
	violations, stale, leaves := numViolations(sites, numServiceBounded)
	if len(violations) > 0 {
		t.Errorf("numeric request fields without declared limits (add the tags, or allowlist the service that bounds them with a reason):\n%s", strings.Join(violations, "\n"))
	}
	if len(stale) > 0 {
		t.Errorf("stale numServiceBounded entries:\n%s", strings.Join(stale, "\n"))
	}
	t.Logf("%d numeric leaves checked, %d allowlisted", leaves, len(numServiceBounded))
	if testing.Verbose() {
		seen := map[string]bool{}
		for _, s := range sites {
			if s.Type == nil || seen[s.Target] {
				continue
			}
			seen[s.Target] = true
			for _, l := range numNumLeaves(s.Type) {
				key := s.Target + "." + l.path()
				how := "tags"
				if _, ok := numServiceBounded[key]; ok {
					how = "service"
				}
				t.Logf("leaf %-70s %-8s %-7s %q", key, l.Kind, how, l.Tag)
			}
		}
	}
}

const numPlantedHandlers = `package handlers

import (
	"github.com/labstack/echo/v4"

	"new_project/internal/core/decimalx"
	"new_project/internal/core/utils"
)

type okReq struct {
	Price  decimalx.Decimal  ` + "`json:\"price\" validate:\"money_pos\"`" + `
	Opt    *decimalx.Decimal ` + "`json:\"opt\" validate:\"required,dgte=0,dlte=1.5,cents\"`" + `
	N      int               ` + "`json:\"n\" validate:\"min=1,max=5\"`" + `
	OwnerID int64             ` + "`json:\"owner_id\" validate:\"required,min=1\"`" + `
	IDs    []int64           ` + "`json:\"item_ids\" validate:\"required,dive,min=1\"`" + `
	Lat    float64           ` + "`json:\"lat\" validate:\"latitude\"`" + `
	Items  []struct {
		X int ` + "`json:\"x\" validate:\"oneof=1 2\"`" + `
	} ` + "`json:\"items\" validate:\"dive\"`" + `
}

type unboundedInt struct {
	N int ` + "`json:\"n\" validate:\"required\"`" + `
}

type centsOnly struct {
	D decimalx.Decimal ` + "`json:\"d\" validate:\"cents\"`" + `
}

type noDive struct {
	Items []struct {
		X int ` + "`json:\"x\" validate:\"min=1,max=2\"`" + `
	} ` + "`json:\"items\" validate:\"required,min=1\"`" + `
}

type builtinOnDecimal struct {
	D decimalx.Decimal ` + "`json:\"d\" validate:\"min=0,dlte=1,cents\"`" + `
}

type deadRequired struct {
	D decimalx.Decimal ` + "`json:\"d\" validate:\"required,money\"`" + `
}

type oneofOnDecimal struct {
	D decimalx.Decimal ` + "`json:\"d\" validate:\"oneof=1 2,cents\"`" + `
}

type omitemptyDecimal struct {
	D decimalx.Decimal ` + "`json:\"d\" validate:\"omitempty,money_pos\"`" + `
}

type badParam struct {
	D decimalx.Decimal ` + "`json:\"d\" validate:\"dgte=abc,dlte=1,cents\"`" + `
}

type allowed struct {
	N int ` + "`json:\"n\"`" + `
}

type H struct{}

func (h *H) A(c echo.Context) error { var r okReq; return utils.BindAndValidate(c, &r) }
func (h *H) B(c echo.Context) error { var r unboundedInt; return utils.BindAndValidate(c, &r) }
func (h *H) C(c echo.Context) error { var r centsOnly; return utils.BindAndValidate(c, &r) }
func (h *H) D(c echo.Context) error { var r noDive; return utils.BindAndValidate(c, &r) }
func (h *H) E(c echo.Context) error { var r builtinOnDecimal; return utils.BindAndValidate(c, &r) }
func (h *H) F(c echo.Context) error { var r deadRequired; return utils.BindAndValidate(c, &r) }
func (h *H) G(c echo.Context) error { var r badParam; return utils.BindAndValidate(c, &r) }
func (h *H) I(c echo.Context) error { var r allowed; return utils.BindAndValidate(c, &r) }
func (h *H) J(c echo.Context) error { var r oneofOnDecimal; return utils.BindAndValidate(c, &r) }
func (h *H) K(c echo.Context) error { var r omitemptyDecimal; return utils.BindAndValidate(c, &r) }
`

// numPlantedSites type-checks the planted handlers against the bind-coverage stubs.
func numPlantedSites(t *testing.T) []bindSite {
	t.Helper()
	return plantedBindSites(t, numPlantedHandlers)
}

// plantedBindSites type-checks a planted handlers source against the bind-coverage stubs and returns its bind
// sites (the number and string guards).
func plantedBindSites(t *testing.T, src string) []bindSite {
	t.Helper()
	fset := token.NewFileSet()
	checked := map[string]*types.Package{}
	var imp importerFunc
	imp = func(path string) (*types.Package, error) {
		if p, ok := checked[path]; ok {
			return p, nil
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
	f, err := parser.ParseFile(fset, "/planted/handlers.go", src, 0)
	require.NoError(t, err)
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	_, err = (&types.Config{Importer: imp}).Check("new_project/internal/handlers", fset, []*ast.File{f}, info)
	require.NoError(t, err)
	sites, _ := bindScan(fset, []*ast.File{f}, info, "/planted")
	return sites
}

// TestNumberLimits_GuardOnPlantedHandlers: red on an unbounded int, a decimal with only its
// scale, an element behind a slice without dive, a builtin range rule on a decimal, a dead required
// on a decimal and an unparsable parameter; green on the fully tagged type and on an allowlisted
// leaf; a stale allowlist entry fails.
func TestNumberLimits_GuardOnPlantedHandlers(t *testing.T) {
	t.Parallel()
	sites := numPlantedSites(t)
	allow := map[string]string{
		"handlers.allowed.n":      "a planted service-bounded field",
		"handlers.okReq.n":        "stale: bounded by its tags",
		"handlers.missing.x":      "stale: no such leaf",
		"handlers.deadRequired.d": "the allowlist cannot excuse a dead tag",
	}
	violations, stale, _ := numViolations(sites, allow)
	joined := strings.Join(violations, "\n")
	var keys []string
	for _, v := range violations {
		keys = append(keys, strings.SplitN(v, " ", 2)[0])
	}
	assert.Equal(t, []string{
		"handlers.badParam.d", "handlers.builtinOnDecimal.d", "handlers.centsOnly.d", "handlers.deadRequired.d",
		"handlers.noDive.items.[].x", "handlers.omitemptyDecimal.d", "handlers.oneofOnDecimal.d", "handlers.unboundedInt.n",
	}, keys, joined)
	assert.Contains(t, joined, "dead tag")
	assert.Contains(t, joined, "builtin rule 'min' on a decimal")
	assert.Contains(t, joined, "builtin rule 'oneof' on a decimal")
	assert.Contains(t, joined, "'omitempty' on a non-pointer decimal")
	assert.Contains(t, joined, "unparsable parameter of 'dgte'")
	assert.Contains(t, joined, "no tag runs")
	assert.Equal(t, []string{"handlers.missing.x: no such leaf", "handlers.okReq.n: now bounded by its tags"}, stale)
}

// TestNumberLimits_TagInForce: the walk applies the tag after dive to elements, and none behind
// a slice without dive.
func TestNumberLimits_TagInForce(t *testing.T) {
	t.Parallel()
	for _, s := range numPlantedSites(t) {
		if s.Target != "handlers.okReq" {
			continue
		}
		got := map[string]string{}
		for _, l := range numNumLeaves(s.Type) {
			got[l.path()] = l.Tag
		}
		assert.Equal(t, map[string]string{
			"price": "money_pos", "opt": "required,dgte=0,dlte=1.5,cents", "n": "min=1,max=5", "owner_id": "required,min=1",
			"item_ids.[]": "min=1", "lat": "latitude", "items.[].x": "oneof=1 2",
		}, got)
	}
}
