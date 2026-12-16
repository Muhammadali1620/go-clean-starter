package tests

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Logging: the standard log package only, and never a secret in a log line. In every non-test Go
// file under internal/ and cmd/ (cmd/tools may print: they are command-line tools) it fails on
//   - fmt.Print, fmt.Printf, fmt.Println and the print/println builtins (output that bypasses the
//     log);
//   - an import of another logging library (log/slog, logrus, zap, zerolog) or echo's own logger
//     (c.Logger(), e.Logger);
//   - a log call (log.Print*, log.Fatal*, log.Panic*) with an argument that names a secret: a
//     selector or identifier whose name is in loggingSecretNames (cfg.JWT.Secret,
//     user.PasswordHash, pair.RefreshToken ...).
// The allowlist is empty; an entry needs a reason and must match.

// loggingSecretNames are field and variable names that hold secrets.
var loggingSecretNames = map[string]bool{
	"Secret": true, "secret": true, "Password": true, "password": true, "BasicAuthPassword": true,
	"PasswordHash": true, "passwordHash": true, "Token": true, "token": true, "AccessToken": true,
	"RefreshToken": true, "WebhookSecretToken": true, "credentials": true, "Credentials": true,
}

var loggingForbiddenImports = map[string]bool{
	"log/slog": true, "github.com/sirupsen/logrus": true, "go.uber.org/zap": true, "github.com/rs/zerolog": true,
}

// loggingAllowlist: "file finding" -> reason.
var loggingAllowlist = map[string]string{
	"cmd/migrator/main.go fmt.Printf": "the interactive confirmation prompt of `down` (no newline, no timestamp): terminal output, not a log line",
}

// loggingFindings returns "line what" findings of one file.
func loggingFindings(fset *token.FileSet, f *ast.File) []string {
	names := map[string]string{} // local import name -> path
	var out []string
	for _, imp := range f.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		if loggingForbiddenImports[p] {
			out = append(out, fmt.Sprintf("%d import %s", fset.Position(imp.Pos()).Line, p))
		}
		name := p[strings.LastIndex(p, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		names[name] = p
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			switch fn := x.Fun.(type) {
			case *ast.Ident:
				if fn.Name == "print" || fn.Name == "println" {
					out = append(out, fmt.Sprintf("%d %s builtin", fset.Position(x.Pos()).Line, fn.Name))
				}
			case *ast.SelectorExpr:
				pkg, ok := fn.X.(*ast.Ident)
				if !ok {
					if fn.Sel.Name == "Logger" {
						out = append(out, fmt.Sprintf("%d echo Logger()", fset.Position(x.Pos()).Line))
					}
					return true
				}
				switch {
				case names[pkg.Name] == "fmt" && strings.HasPrefix(fn.Sel.Name, "Print"):
					out = append(out, fmt.Sprintf("%d fmt.%s", fset.Position(x.Pos()).Line, fn.Sel.Name))
				case names[pkg.Name] == "log" && (strings.HasPrefix(fn.Sel.Name, "Print") || strings.HasPrefix(fn.Sel.Name, "Fatal") || strings.HasPrefix(fn.Sel.Name, "Panic")):
					for _, arg := range x.Args {
						ast.Inspect(arg, func(m ast.Node) bool {
							var name string
							switch y := m.(type) {
							case *ast.SelectorExpr:
								name = y.Sel.Name
							case *ast.Ident:
								name = y.Name
							}
							if loggingSecretNames[name] {
								out = append(out, fmt.Sprintf("%d secret %s in log.%s", fset.Position(m.Pos()).Line, name, fn.Sel.Name))
								return false
							}
							return true
						})
					}
				case fn.Sel.Name == "Logger":
					out = append(out, fmt.Sprintf("%d echo Logger()", fset.Position(x.Pos()).Line))
				}
			}
		case *ast.SelectorExpr:
			if x.Sel.Name == "Logger" {
				if id, ok := x.X.(*ast.Ident); ok && names[id.Name] == "" {
					// e.Logger as a field (echo instance)
					out = append(out, fmt.Sprintf("%d echo Logger", fset.Position(x.Pos()).Line))
				}
			}
		}
		return true
	})
	return dedupe(out)
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func TestLoggingGuard_StandardLogOnlyAndNoSecrets(t *testing.T) {
	t.Parallel()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var findings []string
	files := 0
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(rel, "cmd/tools/") || strings.HasPrefix(rel, "internal/core/container/wire_gen.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, p, nil, 0)
			if err != nil {
				return err
			}
			files++
			for _, fd := range loggingFindings(fset, f) {
				findings = append(findings, rel+" "+fd)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	if files < 40 {
		t.Fatalf("only %d files parsed: the walk is blind", files)
	}
	var unlisted []string
	matched := map[string]bool{}
	for _, f := range findings {
		key := f[:strings.Index(f, " ")] + " " + f[strings.Index(f, " ")+1:][strings.Index(f[strings.Index(f, " ")+1:], " ")+1:]
		if _, ok := loggingAllowlist[key]; ok {
			matched[key] = true
			continue
		}
		unlisted = append(unlisted, f)
	}
	if len(unlisted) > 0 {
		t.Errorf("logging outside the standard log package, or a secret in a log line:\n%s", strings.Join(unlisted, "\n"))
	}
	for k, reason := range loggingAllowlist {
		if strings.TrimSpace(reason) == "" || !matched[k] {
			t.Errorf("stale or unexplained logging allowlist entry %s", k)
		}
	}
}

const loggingPlantedSource = `package planted

import (
	"fmt"
	"log"
	"log/slog"
)

type cfg struct{ Secret string; Port string }

func Bad(c cfg, password string, e struct{ Logger any }) {
	fmt.Println("hello")
	println("x")
	log.Printf("secret is %s", c.Secret)
	log.Println("login", password)
	slog.Info("x")
	_ = e.Logger
}

func Good(c cfg) {
	log.Printf("listening on %s", c.Port)
	_ = fmt.Sprintf("%d", 1)
	_ = fmt.Errorf("wrapped: %w", nil)
}
`

func TestLoggingGuard_FindsPlantedShapes(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "planted.go", loggingPlantedSource, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := loggingFindings(fset, f)
	want := []string{
		"12 fmt.Println",
		"13 println builtin",
		"14 secret Secret in log.Printf",
		"15 secret password in log.Println",
		"17 echo Logger",
		"6 import log/slog",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
