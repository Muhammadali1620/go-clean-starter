// Package permgen collects the permission codes of the bun models and writes the access module's two
// generated files: the repeatable permissions seed (migrations/repeatable/permissions_seed.sql, applied
// by every migrator up) and the typed constants (internal/modules/access/permission_code_gen.go).
// cmd/tools/permgen runs it; the tests call it directly.
//
// The rules (CONTRIBUTING.md "Access and permgen"):
//   - a struct gets codes only when it embeds bun.BaseModel (a table): <STRUCT>_CREATE, _READ, _UPDATE
//     and _DELETE, the struct name in upper snake case (HTTPClient -> HTTP_CLIENT);
//   - `// @no-permissions` in its doc gives it none (and none of its custom codes);
//   - `// @permission: CODE [description]` (also `//@permission:`) in the struct's doc or a field's doc
//     or trailing comment adds a custom code;
//   - in a grouped `type ( ... )` declaration a spec's own doc wins, else the group's doc applies;
//   - every code is ^[A-Z][A-Z0-9_]{0,99}$ (an invalid one is an error naming its file and line);
//   - it scans internal/models and every folder below internal/modules, sorted; a file that does not
//     parse is an error and nothing is written.
//
// Both outputs depend only on the set of codes, so a second run gives no diff.
package permgen

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"new_project/internal/tools/migsum"
)

// Paths relative to the repository root.
const (
	ModelsDir     = "internal/models"
	ModulesDir    = "internal/modules"
	MigrationsDir = "migrations"
	// ConstantsFile is the generated Go file of typed permission constants (package access).
	ConstantsFile = "internal/modules/access/permission_code_gen.go"
)

// The directives.
const (
	noPermissionsDirective = "@no-permissions"
	permissionDirective    = "@permission:"
)

// codeRe is a valid permission code (the permissions.code CHECK constraint says the same).
var codeRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,99}$`)

// Code is one permission code with its English description.
type Code struct {
	Code        string
	Description string
}

// Run collects the codes under root and writes the seed and the constants file. It returns the seed's
// path and the number of codes. Nothing is written when collecting or rendering fails.
func Run(root string) (string, int, error) {
	codes, err := Collect(root)
	if err != nil {
		return "", 0, err
	}
	constants, err := RenderConstants(codes)
	if err != nil {
		return "", 0, err
	}
	seed := RenderSQL(codes)
	seedPath := migsum.SeedPath(filepath.Join(root, MigrationsDir))
	if err := os.MkdirAll(filepath.Dir(seedPath), 0o755); err != nil {
		return "", 0, fmt.Errorf("create the seed folder: %w", err)
	}
	if err := os.WriteFile(seedPath, []byte(seed), 0o644); err != nil {
		return "", 0, fmt.Errorf("write the seed: %w", err)
	}
	if err := os.WriteFile(filepath.Join(root, ConstantsFile), constants, 0o644); err != nil {
		return "", 0, fmt.Errorf("write the constants: %w", err)
	}
	return seedPath, len(codes), nil
}

// Collect returns the codes of every model under root, de-duplicated, in scan order (folders and files
// sorted, then declaration order).
func Collect(root string) ([]Code, error) {
	dirs := []string{filepath.Join(root, ModelsDir)}
	modules, err := subtree(filepath.Join(root, ModulesDir))
	if err != nil {
		return nil, err
	}
	dirs = append(dirs, modules...)
	var out []Code
	seen := map[string]bool{}
	for _, dir := range dirs {
		codes, err := collectDir(root, dir)
		if err != nil {
			return nil, err
		}
		for _, c := range codes {
			if !seen[c.Code] {
				seen[c.Code] = true
				out = append(out, c)
			}
		}
	}
	return out, nil
}

// subtree lists dir and every folder below it, sorted (testdata, _* and .* skipped); a missing dir is
// empty.
func subtree(dir string) ([]string, error) {
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var out []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		name := d.Name()
		if path != dir && (name == "testdata" || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".")) {
			return filepath.SkipDir
		}
		out = append(out, path)
		return nil
	})
	sort.Strings(out)
	return out, err
}

func collectDir(root, dir string) ([]Code, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			files = append(files, filepath.Join(dir, name))
		}
	}
	sort.Strings(files)
	var out []Code
	for _, path := range files {
		codes, err := collectFile(root, path)
		if err != nil {
			return nil, err
		}
		out = append(out, codes...)
	}
	return out, nil
}

func collectFile(root, path string) ([]Code, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		rel = path
	}
	bunName := importName(f, "github.com/uptrace/bun")
	var out []Code
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok || bunName == "" || !embeds(st, bunName, "BaseModel") {
				continue
			}
			doc := ts.Doc
			if doc == nil {
				doc = gd.Doc
			}
			if hasDirective(doc, noPermissionsDirective) {
				continue
			}
			base := CamelToSnake(ts.Name.Name)
			for _, action := range []string{"CREATE", "READ", "UPDATE", "DELETE"} {
				code := base + "_" + action
				if !codeRe.MatchString(code) {
					return nil, fmt.Errorf("%s:%d: struct %s gives the code %q, longer than 100 characters", rel, fset.Position(ts.Pos()).Line, ts.Name.Name, code)
				}
				out = append(out, Code{Code: code, Description: strings.ReplaceAll(code, "_", " ")})
			}
			groups := []*ast.CommentGroup{doc}
			for _, field := range st.Fields.List {
				groups = append(groups, field.Doc, field.Comment)
			}
			for _, g := range groups {
				custom, err := customCodes(g, fset, rel)
				if err != nil {
					return nil, err
				}
				out = append(out, custom...)
			}
		}
	}
	return out, nil
}

// importName is the name f uses for the import path p ("" when f does not import it).
func importName(f *ast.File, p string) string {
	for _, imp := range f.Imports {
		if path, err := strconv.Unquote(imp.Path.Value); err == nil && path == p {
			if imp.Name != nil {
				return imp.Name.Name
			}
			return filepath.Base(p)
		}
	}
	return ""
}

// embeds reports whether st embeds pkg.name (a field without a name).
func embeds(st *ast.StructType, pkg, name string) bool {
	for _, field := range st.Fields.List {
		if len(field.Names) != 0 {
			continue
		}
		if sel, ok := field.Type.(*ast.SelectorExpr); ok {
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == pkg && sel.Sel.Name == name {
				return true
			}
		}
	}
	return false
}

// commentText is a line comment's text after the slashes, trimmed; ok is false for a block comment.
func commentText(c *ast.Comment) (string, bool) {
	text, ok := strings.CutPrefix(c.Text, "//")
	return strings.TrimSpace(text), ok
}

func hasDirective(g *ast.CommentGroup, directive string) bool {
	if g == nil {
		return false
	}
	for _, c := range g.List {
		if text, ok := commentText(c); ok && (text == directive || strings.HasPrefix(text, directive+" ")) {
			return true
		}
	}
	return false
}

// customCodes reads the `@permission: CODE [description]` lines of a comment group.
func customCodes(g *ast.CommentGroup, fset *token.FileSet, rel string) ([]Code, error) {
	if g == nil {
		return nil, nil
	}
	var out []Code
	for _, c := range g.List {
		text, ok := commentText(c)
		if !ok {
			continue
		}
		rest, ok := strings.CutPrefix(text, permissionDirective)
		if !ok {
			continue
		}
		code, desc, _ := strings.Cut(strings.TrimSpace(rest), " ")
		if !codeRe.MatchString(code) {
			return nil, fmt.Errorf("%s:%d: invalid permission code %q (use A-Z, 0-9 and _, a letter first, at most 100)", rel, fset.Position(c.Pos()).Line, code)
		}
		desc = strings.TrimSpace(desc)
		if desc == "" {
			desc = strings.ReplaceAll(code, "_", " ")
		}
		out = append(out, Code{Code: code, Description: desc})
	}
	return out, nil
}

// CamelToSnake is a Go type name in upper snake case. A word starts at an upper-case letter that
// follows a lower-case letter or a digit, or that starts a capitalised word after an acronym:
// HTTPClient -> HTTP_CLIENT, AdminPermission -> ADMIN_PERMISSION, UserV2Token -> USER_V2_TOKEN.
func CamelToSnake(name string) string {
	r := []rune(name)
	var sb strings.Builder
	for i, c := range r {
		if i > 0 && unicode.IsUpper(c) {
			prev := r[i-1]
			nextLower := i+1 < len(r) && unicode.IsLower(r[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				sb.WriteByte('_')
			}
		}
		sb.WriteRune(unicode.ToUpper(c))
	}
	return sb.String()
}

// SeedHeader opens the seed. The seed is repeatable: every migrator up applies it, so it inserts only
// the missing codes. A plain INSERT ... ON CONFLICT DO NOTHING would still draw an id from the sequence
// for every existing code on every run; the NOT EXISTS filter keeps a repeat run from changing anything,
// and ORDER BY v.ord gives new codes their ids in the list's order. A code removed from the models stays
// in the table.
const SeedHeader = "-- Generated by permgen (go run ./cmd/tools/permgen); DO NOT EDIT. Repeatable: every migrator up\n" +
	"-- applies it, and it inserts only the missing codes (existing rows and the id sequence stay untouched).\n"

// sqlString is s as a SQL string literal.
func sqlString(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// RenderSQL renders the seed of codes. With no code the file is a valid statement that changes
// nothing.
func RenderSQL(codes []Code) string {
	var sb strings.Builder
	sb.WriteString(SeedHeader)
	if len(codes) == 0 {
		sb.WriteString("SELECT 1 WHERE false;\n")
		return sb.String()
	}
	sb.WriteString("INSERT INTO permissions (code, description)\nSELECT v.code, v.description::jsonb FROM (VALUES\n")
	for i, c := range codes {
		desc, err := json.Marshal(map[string]string{"en": c.Description})
		if err != nil { // a map of strings always encodes
			panic(err)
		}
		fmt.Fprintf(&sb, "\t(%s, %s, %d)", sqlString(c.Code), sqlString(string(desc)), i+1)
		if i < len(codes)-1 {
			sb.WriteString(",\n")
		}
	}
	sb.WriteString("\n) AS v (code, description, ord)\n" +
		"WHERE NOT EXISTS (SELECT 1 FROM permissions p WHERE p.code = v.code)\n" +
		"ORDER BY v.ord\n" +
		"ON CONFLICT (code) DO NOTHING;\n")
	return sb.String()
}

// ConstantName is the Go identifier of a permission code: Perm plus the CamelCase of the code
// (ADMIN_PERMISSION_READ -> PermAdminPermissionRead).
func ConstantName(code string) string {
	var sb strings.Builder
	sb.WriteString("Perm")
	for _, word := range strings.Split(code, "_") {
		if word == "" {
			continue
		}
		sb.WriteString(word[:1])
		sb.WriteString(strings.ToLower(word[1:]))
	}
	return sb.String()
}

// RenderConstants renders the typed constants file: one const per code, sorted, gofmt'ed. Two codes
// that map to one identifier are an error naming both.
func RenderConstants(codes []Code) ([]byte, error) {
	sorted := make([]string, 0, len(codes))
	for _, c := range codes {
		sorted = append(sorted, c.Code)
	}
	sort.Strings(sorted)
	names := map[string]string{}
	var sb strings.Builder
	sb.WriteString("// Code generated by permgen; DO NOT EDIT.\n\n")
	sb.WriteString("package access\n\n")
	sb.WriteString("// One typed constant per seeded permission code. Run `go run ./cmd/tools/permgen` after adding or\n")
	sb.WriteString("// changing a model.\n")
	sb.WriteString("const (\n")
	for _, code := range sorted {
		name := ConstantName(code)
		if other, dup := names[name]; dup {
			return nil, fmt.Errorf("permission codes %s and %s map to the same constant %s", other, code, name)
		}
		names[name] = code
		fmt.Fprintf(&sb, "\t%s PermissionCode = %q\n", name, code)
	}
	sb.WriteString(")\n")
	out, err := format.Source([]byte(sb.String()))
	if err != nil {
		return nil, fmt.Errorf("format the constants: %w", err)
	}
	return out, nil
}
