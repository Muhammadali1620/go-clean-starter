package tests

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The goroutine guard: no fire-and-forget goroutines (CONTRIBUTING.md "Queries and async work").
// Background work is an asynq task, enqueued after the commit; a goroutine in production code
// (cmd/, internal/) exists only where its owner waits for it or bounds it, and every such site is
// listed here with its reason: the file, the enclosing function (a method as (*T).M, a function
// literal as the function it is written in) and how many go statements it holds. A new go
// statement, one more in a listed function, or a listed site that no longer has them fails.
// An optional module's entry sits in its block (MODULARITY.md): removing the module deletes it.

type goroutineSite struct {
	site   string // "file:function"
	count  int
	reason string
}

var goroutineAllowlist = []goroutineSite{
	{
		site: "internal/app/http_runner.go:runHTTP", count: 3,
		reason: "the HTTP server, the background jobs and the bounded wait for them: runHTTP waits for each " +
			"before it returns (the jobs within the shutdown timeout)",
	},
	{
		site: "internal/app/supervisor.go:supervise", count: 1,
		reason: "one goroutine per selected mode (a single mode, a local list or all): Supervise stops them in " +
			"order and receives every one's exit before it returns (a mode that overruns its stop bound is " +
			"reported, and the app is then not closed under it)",
	},
	// >>> module: alert
	{
		site: "internal/modules/alert/errors.go:(*Alerter).ServerError", count: 1,
		reason: "the ONE bounded exception: an error alert is sent right after the 5xx so the request never " +
			"waits; at most MaxErrorsInFlight at once (else dropped and counted), each within SendTimeout, with " +
			"recover; the app waits for them when it closes (Alerter.Close)",
	},
	// <<< module: alert
	// >>> module: ws
	{
		site: "internal/modules/ws/conn.go:(*conn).serve", count: 2,
		reason: "the writer and the pinger of one WebSocket connection: serve joins both before it returns (the " +
			"reader is the HTTP handler goroutine itself); the hub waits for every serve at shutdown",
	},
	{
		site: "internal/modules/ws/hub.go:(*Hub).Run", count: 1,
		reason: "the one PubSub subscription loop of the process (bounded reconnect backoff, no goroutine per " +
			"message): Run cancels and joins it before it shuts the connections down and returns",
	},
	// <<< module: ws
}

// goroutineSites counts the go statements of the parsed files per "file:function".
func goroutineSites(files map[string]*ast.File) map[string]int {
	out := map[string]int{}
	for rel, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			name := fn.Name.Name
			if fn.Recv != nil && len(fn.Recv.List) == 1 {
				name = "(" + receiverName(fn.Recv.List[0].Type) + ")." + name
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if _, ok := n.(*ast.GoStmt); ok {
					out[rel+":"+name]++
				}
				return true
			})
		}
		// A go statement outside any function body (a package-level var's function literal).
		for _, decl := range f.Decls {
			if gd, ok := decl.(*ast.GenDecl); ok {
				ast.Inspect(gd, func(n ast.Node) bool {
					if _, ok := n.(*ast.GoStmt); ok {
						out[rel+":(package level)"]++
					}
					return true
				})
			}
		}
	}
	return out
}

func receiverName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return "*" + receiverName(x.X)
	case *ast.Ident:
		return x.Name
	case *ast.IndexExpr:
		return receiverName(x.X)
	case *ast.IndexListExpr:
		return receiverName(x.X)
	}
	return "?"
}

// goroutineFindings compares the sites with the allowlist: unlisted sites, wrong counts, stale entries
// and entries without a reason.
func goroutineFindings(sites map[string]int, allow []goroutineSite) []string {
	var out []string
	listed := map[string]goroutineSite{}
	for _, a := range allow {
		if strings.TrimSpace(a.reason) == "" {
			out = append(out, a.site+": an allowlist entry without a reason")
		}
		listed[a.site] = a
	}
	for site, n := range sites {
		a, ok := listed[site]
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("%s: %d go statement(s) not in the allowlist (async work is an asynq task)", site, n))
		case a.count != n:
			out = append(out, fmt.Sprintf("%s: %d go statement(s), the allowlist says %d", site, n, a.count))
		}
	}
	for _, a := range allow {
		if _, ok := sites[a.site]; !ok {
			out = append(out, a.site+": a stale allowlist entry (no go statement there)")
		}
	}
	sort.Strings(out)
	return out
}

// TestGoroutineGuard_OnlyListedSites: every go statement of cmd/ and internal/ is at a listed site.
func TestGoroutineGuard_OnlyListedSites(t *testing.T) {
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("failed to locate repository root: %v", err)
	}
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(fset, p, nil, 0)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			files[filepath.ToSlash(rel)] = f
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	if len(files) < 30 {
		t.Fatalf("only %d files parsed: the walk is blind", len(files))
	}
	sites := goroutineSites(files)
	if len(sites) == 0 {
		t.Fatal("no go statement found: the scan is blind (runHTTP has three)")
	}
	if findings := goroutineFindings(sites, goroutineAllowlist); len(findings) > 0 {
		t.Fatalf("goroutines outside the allowlist:\n  %s", strings.Join(findings, "\n  "))
	}
}

// TestGoroutineGuard_TheRule: the scan finds go statements in functions, methods and function literals, by
// enclosing declaration; the comparison reports an unlisted site, a wrong count, a stale entry and a missing
// reason.
func TestGoroutineGuard_TheRule(t *testing.T) {
	src := `package x

type T struct{}

func a() { go func() {}() }
func b() { f := func() { go a() }; f() }
func (t *T) m() { go a(); go a() }
func c() {}
var v = func() { go a() }
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	sites := goroutineSites(map[string]*ast.File{"x.go": f})
	want := map[string]int{"x.go:a": 1, "x.go:b": 1, "x.go:(*T).m": 2, "x.go:(package level)": 1}
	if fmt.Sprint(sites) != fmt.Sprint(want) {
		t.Fatalf("sites %v, want %v", sites, want)
	}
	got := goroutineFindings(sites, []goroutineSite{
		{site: "x.go:a", count: 1, reason: "r"},
		{site: "x.go:(*T).m", count: 1, reason: "r"},
		{site: "x.go:c", count: 1, reason: "r"},
		{site: "x.go:(package level)", count: 1},
	})
	wantFindings := []string{
		"x.go:(*T).m: 2 go statement(s), the allowlist says 1",
		"x.go:(package level): an allowlist entry without a reason",
		"x.go:b: 1 go statement(s) not in the allowlist (async work is an asynq task)",
		"x.go:c: a stale allowlist entry (no go statement there)",
	}
	if strings.Join(got, "\n") != strings.Join(wantFindings, "\n") {
		t.Fatalf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantFindings, "\n"))
	}
}
