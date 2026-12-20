// Package digen generates the dependency-injection container from the `// @inject` constructors.
//
// It scans, in a fixed order:
//   - the layers internal/repositories, internal/services, internal/handlers,
//     internal/worker/handlers and internal/bot/handlers, each with every folder below it
//     (internal/services/orders/... joins the Services struct);
//   - every module folder internal/modules/<name> with every folder below it: one container struct
//     per module folder, even while the module has no @inject constructor yet;
//   - every provider folder internal/providers/<name>;
//   - the bot service (internal/bot) when that folder exists.
//
// A container field is named after the constructor's result type: NewXyzStorage() *XyzStorage
// gives XyzStorage, NewRedisCacheRepository() CacheRepository gives CacheRepository, and a generic
// result joins the type arguments: *Repo[models.User] gives RepoUser. Two constructors of one
// struct with the same field name are an error naming both.
//
// It writes internal/core/container/container_gen.go and wire.go and runs wire. The output is
// deterministic (files, folders and constructors sorted), gofmt'ed, and only written when every
// scan succeeded; when wire fails the previous files are restored. A second run produces no diff.
//
// Optional infrastructure comes in through the generated Deps struct, one field per module that
// is present: Redis (internal/core/database/redis.go), the task distributor (internal/worker),
// the push sender (internal/providers/firebase). Removing a module folder and rerunning digen
// removes its field. Without the redis module the cache and the pub/sub interfaces come from their
// memory stores.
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
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"unicode"
)

// injectDirective is the comment that marks a constructor: a line of its own, `// @inject`
// (also `//@inject` and the `swag fmt` spelling `//<tab>@inject`).
const injectDirective = "@inject"

// Target is one @inject constructor.
type Target struct {
	Package   string // the name the container imports the constructor's package under
	Func      string
	FieldName string
	FieldType string
}

// Module is one internal/modules/<name> folder.
type Module struct {
	Name       string // the folder name, e.g. "auth"
	StructName string // e.g. "AuthModule"
	FieldName  string // the Container field, e.g. "Auth"
	Targets    []Target
}

// Provider is one internal/providers/<name> package with @inject constructors.
type Provider struct {
	Package string
	Targets []Target
}

// Import is one import of the generated container_gen.go. Alias is empty when the package is
// imported under its own name.
type Import struct {
	Alias string
	Path  string
}

// Spec is the import line's content: `alias "path"` or `"path"`.
func (i Import) Spec() string {
	if i.Alias == "" {
		return strconv.Quote(i.Path)
	}
	return i.Alias + " " + strconv.Quote(i.Path)
}

// Data is what the templates render.
type Data struct {
	ModuleName     string
	Imports        []Import // every import of container_gen.go but wire and bun, sorted by path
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
	// MemoryCache: without the redis module, the cache interface is provided by the memory store
	// (repositories.NewMemoryCacheRepository, never marked @inject).
	MemoryCache bool
	// MemoryPubSub: without the redis module, the pub/sub interface is provided by the in-process store
	// (repositories.NewMemoryPubSubRepository, never marked @inject).
	MemoryPubSub bool
}

// Options are the paths digen works on (tests point Root at a copy).
type Options struct {
	Root string // the repository root (holds go.mod)
	// RunWire runs wire in the container folder; nil means `go tool wire` (the go.mod tool line: go mod tidy
	// keeps its dependencies, so tidy and digen never disagree about go.sum).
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
	cmd := exec.Command("go", "tool", "wire")
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// importSet collects the container's imports: one name per path, one path per name.
type importSet struct {
	byPath map[string]string // path -> the name the container uses
	byName map[string]string // name -> path
	own    map[string]string // path -> the package's own name (an alias is written only when it differs)
}

func newImportSet() *importSet {
	return &importSet{byPath: map[string]string{}, byName: map[string]string{}, own: map[string]string{}}
}

// add records path under name (ownName is the package's declared name) and returns the name the
// container uses: an already imported path keeps its first name; a name taken by another path is
// an error.
func (s *importSet) add(name, ownName, path string) (string, error) {
	if used, ok := s.byPath[path]; ok {
		return used, nil
	}
	if other, ok := s.byName[name]; ok {
		return "", fmt.Errorf("the container would import %q and %q under the same name %q: rename a folder", other, path, name)
	}
	s.byPath[path] = name
	s.byName[name] = path
	s.own[path] = ownName
	return name, nil
}

// reserve claims name for path without making it an import of the scanned packages' list (the
// fixed imports of the template).
func (s *importSet) reserve(name, path string) {
	s.byPath[path] = name
	s.byName[name] = path
	s.own[path] = name
}

func (s *importSet) list(fixed map[string]bool) []Import {
	var out []Import
	for p, name := range s.byPath {
		if fixed[p] {
			continue
		}
		imp := Import{Path: p}
		if name != s.own[p] {
			imp.Alias = name
		}
		out = append(out, imp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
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

	imports := newImportSet()
	// The template's own imports (wire and bun are written by the template itself).
	fixed := map[string]bool{
		"github.com/google/wire":         true,
		"github.com/uptrace/bun":         true,
		module + "/internal/core/config": true,
	}
	imports.reserve("wire", "github.com/google/wire")
	imports.reserve("bun", "github.com/uptrace/bun")
	imports.reserve("config", module+"/internal/core/config")
	if _, err := imports.add("database", "database", module+"/internal/core/database"); err != nil {
		return Data{}, err
	}
	if data.HasRedis {
		if _, err := imports.add("redis", "redis", "github.com/redis/go-redis/v9"); err != nil {
			return Data{}, err
		}
	}
	if data.HasWorker {
		if _, err := imports.add("client", "client", module+"/internal/worker/client"); err != nil {
			return Data{}, err
		}
	}
	if data.HasFirebase {
		if _, err := imports.add("firebase", "firebase", module+"/internal/providers/firebase"); err != nil {
			return Data{}, err
		}
	}
	if data.HasBot {
		if _, err := imports.add("bot", "bot", module+"/internal/bot"); err != nil {
			return Data{}, err
		}
	}
	data.MemoryCache = !data.HasRedis && exists("internal/repositories/cache_repository.go")
	data.MemoryPubSub = !data.HasRedis && exists("internal/repositories/pubsub_repository.go")
	if data.MemoryCache || data.MemoryPubSub {
		if _, err := imports.add("repositories", "repositories", module+"/internal/repositories"); err != nil {
			return Data{}, err
		}
	}

	sc := scanner{root: root, module: module, imports: imports}
	layers := []struct {
		dir, alias, structName string
		into                   *[]Target
	}{
		{"internal/repositories", "repositories", "Repositories", &data.Repositories},
		{"internal/services", "services", "Services", &data.Services},
		{"internal/handlers", "handlers", "Handlers", &data.Handlers},
		{"internal/worker/handlers", "worker_handlers", "WorkerHandlers", &data.WorkerHandlers},
		{"internal/bot/handlers", "bot_handlers", "BotHandlers", &data.BotHandlers},
	}
	for _, layer := range layers {
		targets, err := sc.scanTree(layer.dir, layer.alias, true)
		if err != nil {
			return Data{}, err
		}
		if err := checkFields(layer.structName, targets); err != nil {
			return Data{}, err
		}
		*layer.into = targets
	}

	modules, err := subdirs(filepath.Join(root, "internal", "modules"))
	if err != nil {
		return Data{}, err
	}
	for _, name := range modules {
		targets, err := sc.scanTree("internal/modules/"+name, "", true)
		if err != nil {
			return Data{}, err
		}
		field := exportName(name)
		if err := checkFields(field+"Module", targets); err != nil {
			return Data{}, err
		}
		data.Modules = append(data.Modules, Module{
			Name:       name,
			StructName: field + "Module",
			FieldName:  field,
			Targets:    targets,
		})
	}

	providers, err := subdirs(filepath.Join(root, "internal", "providers"))
	if err != nil {
		return Data{}, err
	}
	for _, name := range providers {
		targets, err := sc.scanTree("internal/providers/"+name, "", false)
		if err != nil {
			return Data{}, err
		}
		if len(targets) == 0 {
			continue
		}
		data.Providers = append(data.Providers, Provider{Package: targets[0].Package, Targets: targets})
	}
	data.Imports = imports.list(fixed)
	return data, nil
}

// checkFields refuses two constructors of one struct that map to the same field.
func checkFields(structName string, targets []Target) error {
	seen := map[string]string{}
	for _, t := range targets {
		fn := t.Package + "." + t.Func
		if prev, dup := seen[t.FieldName]; dup {
			return fmt.Errorf("%s: constructors %s and %s both map to the field %s (rename a result type)", structName, prev, fn, t.FieldName)
		}
		seen[t.FieldName] = fn
	}
	return nil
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

// subdirs returns the sorted folder names under dir that a scan visits; a missing dir is empty.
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
		if e.IsDir() && !skippedDir(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// skippedDir is a folder the go tool ignores too: testdata, and names starting with _ or a dot.
func skippedDir(name string) bool {
	return name == "testdata" || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".")
}

type scanner struct {
	root    string
	module  string
	imports *importSet
}

// scanTree scans the package in rel (relative to the root, slash-separated) and, when recursive,
// every package below it. topAlias, when set, is the name the container imports the top package
// under (else its own package name, else the folder name); a package below it is imported as
// <top name>_<sub>_<path>. The targets are sorted by package folder, then by constructor name. A
// missing folder is empty.
func (s scanner) scanTree(rel, topAlias string, recursive bool) ([]Target, error) {
	topName := topAlias
	var out []Target
	var walk func(rel string, sub []string) error
	walk = func(rel string, sub []string) error {
		dir := filepath.Join(s.root, filepath.FromSlash(rel))
		aliasOf := func(pkgName string) string {
			if len(sub) == 0 {
				if topName == "" {
					topName = pkgName
				}
				return topName
			}
			return topName + "_" + identifier(strings.Join(sub, "_"))
		}
		pkgName, targets, err := s.scanDir(dir, rel, aliasOf)
		if err != nil {
			return err
		}
		if len(sub) == 0 && topName == "" {
			topName = pkgName
			if topName == "" {
				topName = identifier(path.Base(rel))
			}
		}
		out = append(out, targets...)
		if !recursive {
			return nil
		}
		names, err := subdirs(dir)
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := walk(rel+"/"+name, append(append([]string(nil), sub...), name)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(rel, nil); err != nil {
		return nil, err
	}
	return out, nil
}

// identifier turns a folder name into a Go identifier part ("-" and "." become "_").
func identifier(s string) string {
	return strings.NewReplacer("-", "_", ".", "_").Replace(s)
}

// scanDir parses the non-test Go files of one folder (sorted) and returns its package name and
// its @inject constructors. aliasOf gives the name the container imports the package under. A
// folder without Go files is empty.
func (s scanner) scanDir(dir, rel string, aliasOf func(pkgName string) string) (string, []Target, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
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
	qualifier := ""
	for _, name := range files {
		file := filepath.Join(dir, name)
		f, err := parser.ParseFile(fset, file, nil, parser.ParseComments)
		if err != nil {
			return "", nil, fmt.Errorf("parse %s: %w", file, err)
		}
		pkgName = f.Name.Name
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !hasInjectDirective(fn.Doc) {
				continue
			}
			where := rel + "/" + name
			if fn.Type.TypeParams != nil && len(fn.Type.TypeParams.List) > 0 {
				return "", nil, fmt.Errorf("%s: @inject constructor %s has type parameters (wire cannot call it; write a constructor for one instantiation)", where, fn.Name.Name)
			}
			if fn.Type.Results == nil || len(fn.Type.Results.List) == 0 {
				return "", nil, fmt.Errorf("%s: @inject constructor %s returns nothing", where, fn.Name.Name)
			}
			if qualifier == "" {
				qualifier, err = s.imports.add(aliasOf(pkgName), pkgName, s.module+"/"+rel)
				if err != nil {
					return "", nil, fmt.Errorf("%s: %w", where, err)
				}
			}
			result := fn.Type.Results.List[0].Type
			field, err := fieldNameOf(result, true)
			if err != nil {
				return "", nil, fmt.Errorf("%s: @inject constructor %s: %w", where, fn.Name.Name, err)
			}
			typ, err := s.qualifiedType(result, qualifier, fileImports(f))
			if err != nil {
				return "", nil, fmt.Errorf("%s: @inject constructor %s: %w", where, fn.Name.Name, err)
			}
			targets = append(targets, Target{Package: qualifier, Func: fn.Name.Name, FieldName: field, FieldType: typ})
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].Func < targets[j].Func })
	return pkgName, targets, nil
}

// fileImports maps the names a file uses for its imports to their paths.
func fileImports(f *ast.File) map[string]string {
	out := map[string]string{}
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		name := guessPackageName(p)
		if imp.Name != nil {
			name = imp.Name.Name
		}
		out[name] = p
	}
	return out
}

// guessPackageName is the conventional name of an import path: its last element, skipping a
// major-version element and a "go-" prefix (github.com/redis/go-redis/v9 is package redis). A
// file that imports a package under another name names it, and that name wins.
func guessPackageName(p string) string {
	name := path.Base(p)
	if len(name) > 1 && name[0] == 'v' && strings.Trim(name[1:], "0123456789") == "" {
		name = path.Base(path.Dir(p))
	}
	return identifier(strings.TrimPrefix(name, "go-"))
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

// unsupportedResult is the error of every result type digen cannot name.
func unsupportedResult(expr ast.Expr) error {
	return fmt.Errorf("unsupported result type %T (return a named type, a pointer to one, or an instantiation of a generic named type)", expr)
}

// fieldNameOf derives the container field from a constructor's result type: *XyzStorage ->
// XyzStorage, pkg.CacheRepository -> CacheRepository, *Repo[models.User] -> RepoUser,
// Repo[Pair[A, B]] -> RepoPairAB. top refuses an unexported or builtin type name.
func fieldNameOf(expr ast.Expr, top bool) (string, error) {
	switch t := expr.(type) {
	case *ast.Ident:
		if top && !t.IsExported() {
			return "", fmt.Errorf("result type %s is not exported (the container cannot hold it)", t.Name)
		}
		return upperFirst(t.Name), nil
	case *ast.StarExpr:
		if _, double := t.X.(*ast.StarExpr); double {
			return "", unsupportedResult(expr)
		}
		return fieldNameOf(t.X, top)
	case *ast.SelectorExpr:
		if _, ok := t.X.(*ast.Ident); !ok {
			return "", unsupportedResult(expr)
		}
		return fieldNameOf(t.Sel, top)
	case *ast.IndexExpr:
		return genericFieldName(t.X, []ast.Expr{t.Index}, top)
	case *ast.IndexListExpr:
		return genericFieldName(t.X, t.Indices, top)
	}
	return "", unsupportedResult(expr)
}

func genericFieldName(base ast.Expr, args []ast.Expr, top bool) (string, error) {
	name, err := fieldNameOf(base, top)
	if err != nil {
		return "", err
	}
	for _, arg := range args {
		part, err := fieldNameOf(arg, false)
		if err != nil {
			return "", err
		}
		name += part
	}
	return name, nil
}

func upperFirst(s string) string {
	r := []rune(s)
	if len(r) == 0 {
		return s
	}
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

// qualifiedType renders a result type as the container sees it: a type of the constructor's own
// package gets the package's container name, a type of an imported package gets that import
// (added to the container's imports), a builtin stays as it is.
func (s scanner) qualifiedType(expr ast.Expr, qualifier string, imports map[string]string) (string, error) {
	switch t := expr.(type) {
	case *ast.Ident:
		if t.IsExported() {
			return qualifier + "." + t.Name, nil
		}
		return t.Name, nil // a builtin type argument (int, string, ...); fieldNameOf refused it on top
	case *ast.StarExpr:
		inner, err := s.qualifiedType(t.X, qualifier, imports)
		if err != nil {
			return "", err
		}
		return "*" + inner, nil
	case *ast.SelectorExpr:
		pkg, ok := t.X.(*ast.Ident)
		if !ok {
			return "", unsupportedResult(expr)
		}
		p, ok := imports[pkg.Name]
		if !ok {
			return "", fmt.Errorf("result type %s.%s: package %s is not imported by the file", pkg.Name, t.Sel.Name, pkg.Name)
		}
		name, err := s.imports.add(pkg.Name, guessPackageName(p), p)
		if err != nil {
			return "", err
		}
		return name + "." + t.Sel.Name, nil
	case *ast.IndexExpr:
		return s.qualifiedGeneric(t.X, []ast.Expr{t.Index}, qualifier, imports)
	case *ast.IndexListExpr:
		return s.qualifiedGeneric(t.X, t.Indices, qualifier, imports)
	}
	return "", unsupportedResult(expr)
}

func (s scanner) qualifiedGeneric(base ast.Expr, args []ast.Expr, qualifier string, imports map[string]string) (string, error) {
	out, err := s.qualifiedType(base, qualifier, imports)
	if err != nil {
		return "", err
	}
	parts := make([]string, 0, len(args))
	for _, arg := range args {
		part, err := s.qualifiedType(arg, qualifier, imports)
		if err != nil {
			return "", err
		}
		parts = append(parts, part)
	}
	return out + "[" + strings.Join(parts, ", ") + "]", nil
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
