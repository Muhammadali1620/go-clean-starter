// Package digen generates the dependency-injection container from the `// @inject` constructors.
//
// It scans, in a fixed order:
//   - the layers internal/repositories, internal/services, internal/handlers,
//     internal/worker/handlers and internal/bot/handlers;
//   - every module folder internal/modules/<name> (one container struct per module);
//   - every provider folder internal/providers/<name>;
//   - the bot service (internal/bot) when that folder exists.
//
// It writes internal/core/container/container_gen.go and wire.go and runs wire. The output is
// deterministic (files and constructors sorted), gofmt'ed, and only written when every scan
// succeeded; when wire fails the previous files are restored. A second run produces no diff.
//
// Optional infrastructure comes in through the generated Deps struct, one field per module that
// is present: Redis (internal/core/database/redis.go), the task distributor (internal/worker),
// the push sender (internal/providers/firebase). Removing a module folder and rerunning digen
// removes its field.
package digen

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"text/template"
	"unicode"
)

// injectDirective is the comment that marks a constructor: a line of its own, `// @inject`.
const injectDirective = "@inject"

// Target is one @inject constructor.
type Target struct {
	Package   string // the Go package name as imported in the container
	Func      string
	FieldName string
	FieldType string
}

// Module is one internal/modules/<name> package.
type Module struct {
	Name       string // the folder name, e.g. "auth"
	StructName string // e.g. "AuthModule"
	FieldName  string // the Container field, e.g. "Auth"
	ImportPath string
	Targets    []Target
}

// Provider is one internal/providers/<name> package with @inject constructors.
type Provider struct {
	Package    string
	ImportPath string
	Targets    []Target
}

// Data is what the templates render.
type Data struct {
	ModuleName     string
	Repositories   []Target
	Services       []Target
	Handlers       []Target
	WorkerHandlers []Target
	BotHandlers    []Target
	Modules        []Module
	Providers      []Provider

	HasRedis    bool
	HasWorker   bool
	HasFirebase bool
	HasBot      bool
}

// Options are the paths digen works on (tests point Root at a copy).
type Options struct {
	Root string // the repository root (holds go.mod)
	// RunWire runs wire in the container folder; nil means `go run github.com/google/wire/cmd/wire`.
	RunWire func(dir string) error
}

// Run scans the tree, writes the two generated files and runs wire.
func Run(opts Options) error {
	data, err := Scan(opts.Root)
	if err != nil {
		return err
	}
	containerSrc, wireSrc, err := Render(data)
	if err != nil {
		return err
	}
	dir := filepath.Join(opts.Root, "internal", "core", "container")
	files := map[string][]byte{
		filepath.Join(dir, "container_gen.go"): containerSrc,
		filepath.Join(dir, "wire.go"):          wireSrc,
	}
	backup := map[string][]byte{}
	for path := range files {
		if old, err := os.ReadFile(path); err == nil {
			backup[path] = old
		}
	}
	for path, src := range files {
		if err := os.WriteFile(path, src, 0o644); err != nil {
			return errors.Join(fmt.Errorf("write %s: %w", path, err), restore(backup))
		}
	}
	runWire := opts.RunWire
	if runWire == nil {
		runWire = goRunWire
	}
	if err := runWire(dir); err != nil {
		return errors.Join(fmt.Errorf("wire failed (generated files restored): %w", err), restore(backup))
	}
	return nil
}

func restore(backup map[string][]byte) error {
	var errs []error
	for path, src := range backup {
		if err := os.WriteFile(path, src, 0o644); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func goRunWire(dir string) error {
	cmd := exec.Command("go", "run", "-mod=mod", "github.com/google/wire/cmd/wire")
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// Scan reads the tree under root and returns the template data. Any parse error is an error: a
// silently skipped layer would drop it from the container.
func Scan(root string) (Data, error) {
	module, err := ModuleName(filepath.Join(root, "go.mod"))
	if err != nil {
		return Data{}, err
	}
	data := Data{ModuleName: module}
	exists := func(rel string) bool {
		_, err := os.Stat(filepath.Join(root, rel))
		return err == nil
	}
	data.HasRedis = exists("internal/core/database/redis.go")
	data.HasWorker = exists("internal/worker")
	data.HasFirebase = exists("internal/providers/firebase")
	data.HasBot = exists("internal/bot")

	layers := []struct {
		dir, pkg string
		into     *[]Target
	}{
		{"internal/repositories", "repositories", &data.Repositories},
		{"internal/services", "services", &data.Services},
		{"internal/handlers", "handlers", &data.Handlers},
		{"internal/worker/handlers", "worker_handlers", &data.WorkerHandlers},
		{"internal/bot/handlers", "bot_handlers", &data.BotHandlers},
	}
	for _, layer := range layers {
		targets, _, err := scanPackage(filepath.Join(root, layer.dir), layer.pkg)
		if err != nil {
			return Data{}, err
		}
		*layer.into = targets
	}

	modules, err := subdirs(filepath.Join(root, "internal", "modules"))
	if err != nil {
		return Data{}, err
	}
	for _, name := range modules {
		targets, pkgName, err := scanPackage(filepath.Join(root, "internal", "modules", name), "")
		if err != nil {
			return Data{}, err
		}
		if len(targets) == 0 {
			continue
		}
		field := exportName(name)
		data.Modules = append(data.Modules, Module{
			Name:       pkgName,
			StructName: field + "Module",
			FieldName:  field,
			ImportPath: module + "/internal/modules/" + name,
			Targets:    targets,
		})
	}

	providers, err := subdirs(filepath.Join(root, "internal", "providers"))
	if err != nil {
		return Data{}, err
	}
	for _, name := range providers {
		targets, pkgName, err := scanPackage(filepath.Join(root, "internal", "providers", name), "")
		if err != nil {
			return Data{}, err
		}
		if len(targets) == 0 {
			continue
		}
		data.Providers = append(data.Providers, Provider{
			Package:    pkgName,
			ImportPath: module + "/internal/providers/" + name,
			Targets:    targets,
		})
	}
	return data, nil
}

// ModuleName reads the module path of a go.mod file.
func ModuleName(goMod string) (string, error) {
	f, err := os.Open(goMod)
	if err != nil {
		return "", fmt.Errorf("read go.mod: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if rest, ok := strings.CutPrefix(line, "module "); ok {
			return strings.TrimSpace(rest), nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("read go.mod: %w", err)
	}
	return "", errors.New("go.mod has no module line")
}

// subdirs returns the sorted folder names under dir; a missing dir is empty.
func subdirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// scanPackage parses the non-test Go files of dir (sorted) and returns its @inject constructors
// and the package name. alias, when set, is the name the container imports the package under.
// A missing dir is empty.
func scanPackage(dir, alias string) ([]Target, string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)
	fset := token.NewFileSet()
	var targets []Target
	pkgName := ""
	for _, name := range files {
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.ParseComments)
		if err != nil {
			return nil, "", fmt.Errorf("parse %s: %w", filepath.Join(dir, name), err)
		}
		pkgName = f.Name.Name
		qualifier := alias
		if qualifier == "" {
			qualifier = pkgName
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !hasInjectDirective(fn.Doc) {
				continue
			}
			if fn.Type.Results == nil || len(fn.Type.Results.List) == 0 {
				return nil, "", fmt.Errorf("%s: @inject constructor %s returns nothing", name, fn.Name.Name)
			}
			typ, err := qualifiedType(fn.Type.Results.List[0].Type, qualifier)
			if err != nil {
				return nil, "", fmt.Errorf("%s: @inject constructor %s: %w", name, fn.Name.Name, err)
			}
			targets = append(targets, Target{
				Package:   qualifier,
				Func:      fn.Name.Name,
				FieldName: fieldName(fn.Name.Name),
				FieldType: typ,
			})
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].Func < targets[j].Func })
	seen := map[string]string{}
	for _, t := range targets {
		if prev, dup := seen[t.FieldName]; dup {
			return nil, "", fmt.Errorf("%s: constructors %s and %s both map to the field %s", dir, prev, t.Func, t.FieldName)
		}
		seen[t.FieldName] = t.Func
	}
	return targets, pkgName, nil
}

func hasInjectDirective(doc *ast.CommentGroup) bool {
	if doc == nil {
		return false
	}
	for _, c := range doc.List {
		text, ok := strings.CutPrefix(c.Text, "//")
		if ok && strings.TrimSpace(text) == injectDirective {
			return true
		}
	}
	return false
}

// fieldName derives the container field from a constructor: NewUserRepository -> User,
// NewJwtService -> Jwt, NewService -> Service (a bare role keeps its name).
func fieldName(fn string) string {
	name := strings.TrimPrefix(fn, "New")
	for _, suffix := range []string{"Repository", "Service", "Handler"} {
		if trimmed := strings.TrimSuffix(name, suffix); trimmed != "" && trimmed != name {
			return trimmed
		}
	}
	return name
}

// qualifiedType renders a result type as the container sees it.
func qualifiedType(expr ast.Expr, qualifier string) (string, error) {
	switch t := expr.(type) {
	case *ast.Ident:
		if t.IsExported() {
			return qualifier + "." + t.Name, nil
		}
		return t.Name, nil
	case *ast.StarExpr:
		inner, err := qualifiedType(t.X, qualifier)
		if err != nil {
			return "", err
		}
		return "*" + inner, nil
	case *ast.SelectorExpr:
		pkg, ok := t.X.(*ast.Ident)
		if !ok {
			return "", errors.New("unsupported result type")
		}
		return pkg.Name + "." + t.Sel.Name, nil
	}
	return "", fmt.Errorf("unsupported result type %T (return a named type or a pointer to one)", expr)
}

func exportName(folder string) string {
	var b strings.Builder
	upper := true
	for _, r := range folder {
		if r == '_' || r == '-' {
			upper = true
			continue
		}
		if upper {
			r = unicode.ToUpper(r)
			upper = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Render returns the two generated files (container_gen.go, wire.go) for data, gofmt'ed.
func Render(data Data) (containerSrc, wireSrc []byte, err error) {
	if containerSrc, err = render(containerTemplate, data); err != nil {
		return nil, nil, fmt.Errorf("render container_gen.go: %w", err)
	}
	if wireSrc, err = render(wireTemplate, data); err != nil {
		return nil, nil, fmt.Errorf("render wire.go: %w", err)
	}
	return containerSrc, wireSrc, nil
}

func render(tmpl string, data Data) ([]byte, error) {
	t, err := template.New("digen").Parse(tmpl)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return nil, err
	}
	return format.Source(buf.Bytes())
}
