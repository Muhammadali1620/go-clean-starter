package tests

import (
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/tools/go/packages"
)

// The guards of this package type-check the repository's own packages (packages.Load). Loading is
// expensive (a `go list -export` compile per load and a type-checked copy in memory), so there is ONE
// load per test process: ./internal/... and ./cmd/... with types and type info. Each guard selects its
// packages from it and never changes what it gets (the syntax trees and types are shared, read only).

// guardLoadPatterns is what the shared load covers.
var guardLoadPatterns = []string{"./internal/...", "./cmd/..."}

// guardModule is the module path, read from go.mod (scripts/new-project.sh renames it).
var guardModule = mustModulePath()

func mustModulePath() string {
	root, err := repoRoot()
	if err != nil {
		panic(err)
	}
	raw, err := os.ReadFile(root + "/go.mod")
	if err != nil {
		panic(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.TrimSpace(rest)
		}
	}
	panic("go.mod has no module line")
}

const guardLoadMode = packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes |
	packages.NeedTypesInfo

type guardLoad struct {
	once sync.Once
	pkgs []*packages.Package
	err  error
}

var guardHost guardLoad

func (l *guardLoad) get(t *testing.T, env, tags, patterns []string) []*packages.Package {
	t.Helper()
	l.once.Do(func() {
		root, err := repoRoot()
		if err != nil {
			l.err = err
			return
		}
		cfg := &packages.Config{Dir: root, Mode: guardLoadMode}
		if len(env) > 0 {
			cfg.Env = append(os.Environ(), env...)
		}
		if len(tags) > 0 {
			cfg.BuildFlags = []string{"-tags=" + strings.Join(tags, ",")}
		}
		l.pkgs, l.err = packages.Load(cfg, patterns...)
	})
	if l.err != nil {
		t.Fatalf("load packages: %v", l.err)
	}
	return l.pkgs
}

// guardHostPackages are the packages of patterns (each within the shared load) from the shared
// load, in the load's order. A package's own errors are left to the caller.
func guardHostPackages(t *testing.T, patterns ...string) []*packages.Package {
	t.Helper()
	return selectGuardPackages(t, guardHost.get(t, nil, nil, guardLoadPatterns), guardLoadPatterns, patterns)
}

// selectGuardPackages keeps the packages matching patterns; every pattern must be covered by one of
// the load's own patterns (a guard that needs more extends the shared load, never loads again).
func selectGuardPackages(t *testing.T, pkgs []*packages.Package, loaded, patterns []string) []*packages.Package {
	t.Helper()
	for _, p := range patterns {
		if !slices.ContainsFunc(loaded, func(l string) bool { return guardPatternCovers(l, p) }) {
			t.Fatalf("pattern %s is not in the shared load %v: add it there", p, loaded)
		}
	}
	var out []*packages.Package
	for _, pkg := range pkgs {
		if slices.ContainsFunc(patterns, func(p string) bool { return guardPatternMatches(p, pkg.PkgPath) }) {
			out = append(out, pkg)
		}
	}
	return out
}

// guardPatternMatches reports whether a ./relative pattern (with an optional /... suffix) matches the
// import path.
func guardPatternMatches(pattern, path string) bool {
	rel, ok := strings.CutPrefix(pattern, "./")
	if !ok {
		return false
	}
	if base, ok := strings.CutSuffix(rel, "/..."); ok {
		full := guardModule + "/" + base
		return path == full || strings.HasPrefix(path, full+"/")
	}
	return path == guardModule+"/"+rel
}

// guardPatternCovers reports whether every package of p is a package of the load pattern l.
func guardPatternCovers(l, p string) bool {
	lb, lAll := strings.CutSuffix(strings.TrimPrefix(l, "./"), "/...")
	pb, _ := strings.CutSuffix(strings.TrimPrefix(p, "./"), "/...")
	if !lAll {
		return lb == pb && !strings.HasSuffix(p, "/...")
	}
	return pb == lb || strings.HasPrefix(pb, lb+"/")
}
