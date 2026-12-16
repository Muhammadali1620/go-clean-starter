package tests

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// CLAUDE.md "Finite value sets": a value of a finite set (a status, a type, a role, an environment
// ...) is written through its typed constant, never as a raw string literal, anywhere in internal/
// and cmd/. The guard collects every constant of a named string type in internal/ and reports:
//   - a string literal whose whole value equals such a constant's value (outside const declarations,
//     imports and struct tags), e.g. `u.Role == "ADMIN"` or `Where("status = ?", "HELD")`;
//   - a single-quoted SQL token inside a string literal equal to such a value, e.g.
//     `WHERE status = 'HELD'` (bun formats a typed argument into the same SQL text).
// UPPER_SNAKE values count for every named string type; lowercase values count only for the types
// in rawFiniteLiteralLowercaseTypes (a lowercase value such as "phone" is a field or a JSON key far
// more often than a set member), so `cfg.AppEnv == "production"` is caught. Every allowlist entry
// carries a reason and must match a site.

var rawFiniteLiteralScanned = []string{"./internal/...", "./cmd/..."}

var rawFiniteLiteralConstPackages = []string{"./internal/..."}

// rawFiniteLiteralLowercaseTypes are the named string types whose lowercase values are set members
// too ("pkg.Type"). A type whose values are common words (app.Mode: "http" is also a URL scheme)
// stays out.
var rawFiniteLiteralLowercaseTypes = map[string]bool{
	"config.AppEnv":        true,
	"config.BotUpdateMode": true,
	"config.SQLLogMode":    true,
	"auth.TokenType":       true,
	"media.Folder":         true,
	"utils.FilterType":     true,
}

// rawFiniteLiteralAllowlist: file + " " + value -> reason.
var rawFiniteLiteralAllowlist = map[string]string{}

var upperSnake = regexp.MustCompile(`^[A-Z][A-Z0-9_]*[A-Z0-9]$`)

var sqlQuotedToken = regexp.MustCompile(`'([A-Z][A-Z0-9_]*[A-Z0-9])'`)

type rawLiteralFinding struct {
	Key string // file + " " + value (the allowlist key)
	Pos token.Position
	Why string
}

// collectFiniteValues maps every UPPER_SNAKE value of a constant of a named string type to the
// constants that carry it ("pkg.Name").
func collectFiniteValues(pkgs []*packages.Package, into map[string][]string) {
	for _, p := range pkgs {
		if p.Types == nil {
			continue
		}
		scope := p.Types.Scope()
		for _, name := range scope.Names() {
			c, ok := scope.Lookup(name).(*types.Const)
			if !ok {
				continue
			}
			if _, named := c.Type().(*types.Named); !named {
				continue
			}
			b, ok := c.Type().Underlying().(*types.Basic)
			if !ok || b.Info()&types.IsString == 0 || c.Val().Kind() != constant.String {
				continue
			}
			v := constant.StringVal(c.Val())
			named := c.Type().(*types.Named)
			typeName := named.Obj().Pkg().Name() + "." + named.Obj().Name()
			if upperSnake.MatchString(v) || (rawFiniteLiteralLowercaseTypes[typeName] && v != "") {
				into[v] = append(into[v], p.Types.Name()+"."+name)
			}
		}
	}
}

// scanRawFiniteLiterals returns the findings of one file.
func scanRawFiniteLiterals(fset *token.FileSet, f *ast.File, relFile string, values map[string][]string) []rawLiteralFinding {
	var out []rawLiteralFinding
	skip := map[*ast.BasicLit]bool{}
	for _, imp := range f.Imports {
		skip[imp.Path] = true
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.GenDecl:
			if x.Tok == token.CONST {
				ast.Inspect(x, func(c ast.Node) bool {
					if lit, ok := c.(*ast.BasicLit); ok {
						skip[lit] = true
					}
					return true
				})
			}
		case *ast.Field:
			if x.Tag != nil {
				skip[x.Tag] = true
			}
		}
		return true
	})
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING || skip[lit] {
			return true
		}
		val, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		if consts, ok := values[val]; ok {
			out = append(out, rawLiteralFinding{Key: relFile + " " + val, Pos: fset.Position(lit.Pos()),
				Why: "the value of " + strings.Join(consts, ", ")})
			return true
		}
		for _, m := range sqlQuotedToken.FindAllStringSubmatch(val, -1) {
			if consts, ok := values[m[1]]; ok {
				out = append(out, rawLiteralFinding{Key: relFile + " " + m[1], Pos: fset.Position(lit.Pos()),
					Why: "a quoted SQL value of " + strings.Join(consts, ", ")})
			}
		}
		return true
	})
	return out
}

func loadPackages(t *testing.T, patterns []string) []*packages.Package {
	t.Helper()
	pkgs := guardHostPackages(t, patterns...)
	for _, p := range pkgs {
		for _, e := range p.Errors {
			t.Fatalf("package %s: %v", p.PkgPath, e)
		}
	}
	return pkgs
}

func TestRawFiniteLiteralGuard_NoRawSetValues(t *testing.T) {
	t.Parallel()
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("repo root: %v", err)
	}
	values := map[string][]string{}
	collectFiniteValues(loadPackages(t, rawFiniteLiteralConstPackages), values)
	if len(values) < 20 {
		t.Fatalf("only %d finite values collected: the constant scan is broken", len(values))
	}
	var findings []rawLiteralFinding
	for _, p := range loadPackages(t, rawFiniteLiteralScanned) {
		for _, f := range p.Syntax {
			rel, err := filepath.Rel(root, p.Fset.Position(f.Pos()).Filename)
			if err != nil {
				t.Fatalf("rel: %v", err)
			}
			findings = append(findings, scanRawFiniteLiterals(p.Fset, f, filepath.ToSlash(rel), values)...)
		}
	}
	unlisted, stale, noReason := checkRawFiniteLiterals(findings, rawFiniteLiteralAllowlist)
	if len(unlisted) > 0 {
		t.Errorf("a raw literal of a finite value set (use its typed constant; bun formats a typed argument into the same SQL):\n%s",
			strings.Join(unlisted, "\n"))
	}
	if len(stale) > 0 {
		t.Errorf("stale raw-literal allowlist entries:\n%s", strings.Join(stale, "\n"))
	}
	if len(noReason) > 0 {
		t.Errorf("raw-literal allowlist entries without a reason:\n%s", strings.Join(noReason, "\n"))
	}
	t.Logf("%d finite values, %d findings, %d allowlisted", len(values), len(findings), len(rawFiniteLiteralAllowlist))
}

func checkRawFiniteLiterals(findings []rawLiteralFinding, allow map[string]string) (unlisted, stale, noReason []string) {
	matched := map[string]bool{}
	for _, f := range findings {
		if _, ok := allow[f.Key]; ok {
			matched[f.Key] = true
			continue
		}
		unlisted = append(unlisted, fmt.Sprintf("%s:%d: %q (%s)", f.Pos.Filename, f.Pos.Line, f.Key[strings.LastIndex(f.Key, " ")+1:], f.Why))
	}
	for k, reason := range allow {
		if strings.TrimSpace(reason) == "" {
			noReason = append(noReason, k)
		}
		if !matched[k] {
			stale = append(stale, k)
		}
	}
	sort.Strings(unlisted)
	sort.Strings(stale)
	sort.Strings(noReason)
	return unlisted, stale, noReason
}

const plantedRawLiteralSource = `package planted

type Status string

const (
	StatusHeld Status = "HELD"
	plain             = "RUNNING"
)

type row struct {
	S string ` + "`json:\"HELD\"`" + `
}

func where(q string, args ...any) {}

func Bad(s Status, role string) map[string]any {
	where("status = ?", "HELD")
	where("status = 'HELD' AND x = 'UTC'")
	if role == "HELD" {
		return nil
	}
	return map[string]any{"env": "production"}
}

func Good(s Status) map[string]any {
	where("status = ?", StatusHeld)
	where("a log line about HELD holds")
	where("WHERE tz = 'UTC'")
	_ = plain
	return map[string]any{"status": string(StatusHeld), "kind": "held"}
}
`

// TestRawFiniteLiteralGuard_ScannerOnPlantedSource: red on a raw value in an argument, a quoted SQL
// token, a comparison and a raw lowercase set value; silent on const declarations, struct tags, a value inside a
// longer text, a quoted token that is no set value and typed use.
func TestRawFiniteLiteralGuard_ScannerOnPlantedSource(t *testing.T) {
	t.Parallel()
	fset, f, _ := typeCheckSource(t, plantedRawLiteralSource)
	values := map[string][]string{"HELD": {"planted.StatusHeld"}, "production": {"config.EnvProduction"}}
	var got []string
	for _, fd := range scanRawFiniteLiterals(fset, f, "planted.go", values) {
		got = append(got, fmt.Sprintf("%d %s", fd.Pos.Line, fd.Key))
	}
	sort.Strings(got)
	want := []string{
		"17 planted.go HELD",
		"18 planted.go HELD",
		"19 planted.go HELD",
		"22 planted.go production",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	unlisted, stale, noReason := checkRawFiniteLiterals(
		[]rawLiteralFinding{{Key: "a.go HELD"}, {Key: "b.go HELD"}},
		map[string]string{"a.go HELD": "", "gone.go X": "a site that no longer exists"})
	if len(unlisted) != 1 || len(stale) != 1 || len(noReason) != 1 {
		t.Fatalf("allowlist: unlisted %v stale %v noReason %v", unlisted, stale, noReason)
	}
}
