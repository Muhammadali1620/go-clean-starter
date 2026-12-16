package server_test

import (
	"fmt"
	"go/types"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Every string a request can set through utils.BindAndValidate has an upper length bound.
// The guard walks the type bound at every BindAndValidate site of internal/handlers (the bind-coverage scan) like encoding/json does (the number-limits walk) and
// checks each string leaf, map keys included, against the validate tag IN FORCE for it:
//   - a leaf under a slice or map whose field has no `dive` has no tag in force;
//   - a map key is bounded only by its `keys,...,endkeys` rules;
//   - an upper bound is `max` / `len` / `lte` / `lt` (characters), `oneof`, or a format that fixes
//     the length (uuid, e164, datetime, a number format such as numeric is NOT one: it has no length).
// A value of type any is not a string leaf: the one such request field, a map object's specs
// (map[string]any), has its keys and their number bounded; its values are free-form JSON, bounded by
// the request body limit only.
// A leaf whose bound lives in a service (a provider protocol, a parser that refuses anything longer)
// is on strServiceBounded with the function and the bound; a stale entry fails.

// strStrLeaf is a string leaf of a bound type with the validate tag in force for it.
type strStrLeaf struct {
	Path []string
	Tag  string
	Dead bool
}

func (l strStrLeaf) path() string { return strings.Join(l.Path, ".") }

// strKeys returns the `keys ... endkeys` rules of a map field's tag (the rules of its keys).
func strKeys(tag string) string {
	parts := strings.Split(tag, ",")
	var keys []string
	in := false
	for _, p := range parts {
		switch {
		case p == "keys":
			in = true
		case p == "endkeys":
			in = false
		case in:
			keys = append(keys, p)
		}
	}
	return strings.Join(keys, ",")
}

// strAfterDive is numAfterDive with the keys block removed (the element rules of a map).
func strAfterDive(tag string) (string, bool) {
	elem, ok := numAfterDive(tag)
	if !ok {
		return "", false
	}
	if i := strings.Index(elem, "endkeys"); i >= 0 {
		elem = strings.TrimPrefix(elem[i+len("endkeys"):], ",")
	} else if strings.HasPrefix(elem, "keys") {
		elem = ""
	}
	return elem, true
}

func strStrLeaves(t types.Type) []strStrLeaf {
	var out []strStrLeaf
	var walk func(t types.Type, path []string, tag string, dead bool, seen map[types.Type]bool)
	walk = func(t types.Type, path []string, tag string, dead bool, seen map[types.Type]bool) {
		if namedIs(t, bindDecimalxPkg, "Decimal") || namedIs(t, bindDecimalPkg, "Decimal") ||
			namedIs(t, bindDecimalxPkg, "Money") || namedIs(t, bindDecimalPkg, "NullDecimal") {
			return
		}
		if b, ok := t.Underlying().(*types.Basic); ok {
			if b.Info()&types.IsString != 0 {
				if dead {
					tag = ""
				}
				out = append(out, strStrLeaf{Path: append([]string{}, path...), Tag: tag, Dead: dead})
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
			walk(u.Elem(), path, tag, dead, seen)
		case *types.Slice:
			elemTag, hasDive := numAfterDive(tag)
			walk(u.Elem(), child("[]"), elemTag, dead || !hasDive, seen)
		case *types.Array:
			elemTag, hasDive := numAfterDive(tag)
			walk(u.Elem(), child("[]"), elemTag, dead || !hasDive, seen)
		case *types.Map:
			elemTag, hasDive := strAfterDive(tag)
			walk(u.Key(), child("{key}"), strKeys(tag), dead || !hasDive, seen)
			walk(u.Elem(), child("{}"), elemTag, dead || !hasDive, seen)
		case *types.Struct:
			for i := 0; i < u.NumFields(); i++ {
				f := u.Field(i)
				name := reflectTagName(u.Tag(i))
				if name == "-" || (!f.Exported() && !f.Embedded()) {
					continue
				}
				ftag := reflect.StructTag(u.Tag(i)).Get("validate")
				if f.Embedded() && name == "" {
					walk(f.Type(), path, ftag, dead, seen)
					continue
				}
				if name == "" {
					name = f.Name()
				}
				walk(f.Type(), child(name), ftag, dead, seen)
			}
		}
	}
	walk(t, nil, "", false, map[types.Type]bool{})
	return out
}

// strUpperTags bound a string's length.
var strUpperTags = map[string]bool{"max": true, "len": true, "lte": true, "lt": true, "oneof": true,
	"uuid": true, "uuid4": true, "e164": true, "datetime": true}

// strBounded reports whether the tag in force bounds the leaf's length: some comma-separated rule
// does, and a rule with OR alternatives (`a|b`) counts only when every alternative does.
func strBounded(l strStrLeaf) bool {
	if l.Dead {
		return false
	}
	for _, rule := range strings.Split(l.Tag, ",") {
		alts := strings.Split(rule, "|")
		all := true
		for _, a := range alts {
			name, _, _ := strings.Cut(a, "=")
			all = all && strUpperTags[name]
		}
		if all {
			return true
		}
	}
	return false
}

// strServiceBounded: leaves bound through BindAndValidate whose bound is not a tag (a field whose
// service refuses anything longer). Each entry names where and what. Binds through a plain c.Bind
// (no tag runs; provider callbacks) are outside this guard.
var strServiceBounded = map[string]string{}

func strViolations(sites []bindSite, allow map[string]string) (violations, stale []string, leaves int) {
	seenType := map[string]bool{}
	present := map[string]bool{}
	bounded := map[string]bool{}
	for _, s := range sites {
		// Only the sites bound through utils.BindAndValidate: a plain c.Bind runs no tag
		// (the provider callbacks, Refresh / Logout and the manual hold release bound by its service).
		if s.Type == nil || !s.Covered || seenType[s.Target] {
			continue
		}
		seenType[s.Target] = true
		for _, l := range strStrLeaves(s.Type) {
			leaves++
			key := s.Target + "." + l.path()
			present[key] = true
			if strBounded(l) {
				bounded[key] = true
				continue
			}
			if _, ok := allow[key]; ok {
				continue
			}
			why := "no upper length bound"
			if l.Dead {
				why = "under a slice or map without dive: no tag runs"
			}
			violations = append(violations, fmt.Sprintf("%s (tag %q; bound at %s:%d): %s", key, l.Tag, s.File, s.Line, why))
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

// TestStringLimits_EveryStringRequestFieldIsBounded: the static guard over the real handlers.
func TestStringLimits_EveryStringRequestFieldIsBounded(t *testing.T) {
	t.Parallel()
	sites, _ := bindLoadHandlers(t)
	violations, stale, leaves := strViolations(sites, strServiceBounded)
	if len(violations) > 0 {
		t.Errorf("string request fields without an upper length bound (add a max sized by the column, or allowlist "+
			"the service that bounds them with a reason):\n%s", strings.Join(violations, "\n"))
	}
	assert.Empty(t, stale, "stale strServiceBounded entries")
	t.Logf("%d string leaves, %d allowlisted", leaves, len(strServiceBounded))
}

const strPlantedHandlers = `package handlers

import (
	"github.com/labstack/echo/v4"

	"new_project/internal/core/utils"
)

type okStr struct {
	Name  string            ` + "`json:\"name\" validate:\"required,max=10\"`" + `
	Code  string            ` + "`json:\"code\" validate:\"len=6\"`" + `
	Kind  string            ` + "`json:\"kind\" validate:\"oneof=A B\"`" + `
	Ref   string            ` + "`json:\"ref\" validate:\"omitempty,uuid\"`" + `
	Tags  []string          ` + "`json:\"tags\" validate:\"max=3,dive,max=5\"`" + `
	Names map[string]string ` + "`json:\"names\" validate:\"required,dive,keys,max=5,endkeys,max=20\"`" + `
	Inner struct {
		S *string ` + "`json:\"s\" validate:\"omitempty,max=4\"`" + `
	} ` + "`json:\"inner\"`" + `
}

type unbounded struct {
	S string ` + "`json:\"s\" validate:\"required\"`" + `
}

type noDive struct {
	Tags []string ` + "`json:\"tags\" validate:\"required,min=1\"`" + `
}

type mapNoKeys struct {
	M map[string]string ` + "`json:\"m\" validate:\"dive,max=5\"`" + `
}

type numericOnly struct {
	P string ` + "`json:\"p\" validate:\"required,numeric\"`" + `
}

type orUnbounded struct {
	E string ` + "`json:\"e\" validate:\"email|max=5\"`" + `
}

type allowedStr struct {
	S string ` + "`json:\"s\"`" + `
}

type H struct{}

func (h *H) A(c echo.Context) error { var r okStr; return utils.BindAndValidate(c, &r) }
func (h *H) B(c echo.Context) error { var r unbounded; return utils.BindAndValidate(c, &r) }
func (h *H) C(c echo.Context) error { var r noDive; return utils.BindAndValidate(c, &r) }
func (h *H) D(c echo.Context) error { var r mapNoKeys; return utils.BindAndValidate(c, &r) }
func (h *H) E(c echo.Context) error { var r numericOnly; return utils.BindAndValidate(c, &r) }
func (h *H) F(c echo.Context) error { var r allowedStr; return utils.BindAndValidate(c, &r) }
func (h *H) G(c echo.Context) error { var r orUnbounded; return utils.BindAndValidate(c, &r) }
`

// TestStringLimits_GuardOnPlantedHandlers: red on a string with only `required`, a slice element
// without dive, a map key without a keys block, a `numeric` string (no length) and an OR rule with
// one unbounded alternative; green on max,
// len, oneof, uuid, a dived slice, a keys block, a nested pointer field and an allowlisted leaf; a
// stale allowlist entry fails.
func TestStringLimits_GuardOnPlantedHandlers(t *testing.T) {
	t.Parallel()
	sites := plantedBindSites(t, strPlantedHandlers)
	allow := map[string]string{
		"handlers.allowedStr.s": "a planted service-bounded field",
		"handlers.okStr.name":   "stale: bounded by its tags",
		"handlers.missing.x":    "stale: no such leaf",
	}
	violations, stale, _ := strViolations(sites, allow)
	var keys []string
	for _, v := range violations {
		keys = append(keys, strings.SplitN(v, " ", 2)[0])
	}
	assert.Equal(t, []string{
		"handlers.mapNoKeys.m.{key}", "handlers.noDive.tags.[]", "handlers.numericOnly.p", "handlers.orUnbounded.e", "handlers.unbounded.s",
	}, keys, strings.Join(violations, "\n"))
	assert.Equal(t, []string{"handlers.missing.x: no such leaf", "handlers.okStr.name: now bounded by its tags"}, stale)
}
