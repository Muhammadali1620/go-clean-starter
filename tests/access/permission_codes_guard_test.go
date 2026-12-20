package access_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/tools/migsum"
	"new_project/internal/tools/permgen"
	"new_project/tests/internal/testutil"
)

// permissionCalls are the calls that take a permission code, with the index of the code argument.
var permissionCalls = map[string]int{"CheckAccess": 2, "RequirePermission": 0, "HasActivePermission": 2, "FindPermission": 1}

// accessPkg is the access module's import path suffix; its own files define the calls (their code
// arguments are parameters) and are not scanned.
const accessPkg = "/internal/modules/access"

var (
	seedCodeRe  = regexp.MustCompile(`\(\s*'([A-Z0-9_]+)'\s*,`)
	constLineRe = regexp.MustCompile(`(?m)^\s*(Perm[A-Za-z0-9]+)\s+PermissionCode\s*=\s*"([A-Z0-9_]+)"`)
)

type permUse struct {
	pos  string
	code string
}

// scanPermissionUses resolves the code argument of every permission call in files: it must be a
// generated constant (access.PermX); a literal, a conversion or a variable is a problem (a typo'd code
// would deny every ADMIN silently).
func scanPermissionUses(fset *token.FileSet, files map[string]*ast.File, consts map[string]string) ([]permUse, []string) {
	var uses []permUse
	var problems []string
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, path := range paths {
		f := files[path]
		accessName := ""
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err == nil && strings.HasSuffix(p, accessPkg) {
				accessName = "access"
				if imp.Name != nil {
					accessName = imp.Name.Name
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			idx, ok := permissionCalls[sel.Sel.Name]
			if !ok || idx >= len(call.Args) {
				return true
			}
			pos := fmt.Sprintf("%s:%d", path, fset.Position(call.Pos()).Line)
			arg := call.Args[idx]
			if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				problems = append(problems, fmt.Sprintf("%s: a string literal as the permission code of %s: use a generated access.Perm* constant", pos, sel.Sel.Name))
				return true
			}
			argSel, ok := arg.(*ast.SelectorExpr)
			pkg, pkgOK := func() (*ast.Ident, bool) {
				if !ok {
					return nil, false
				}
				id, ok := argSel.X.(*ast.Ident)
				return id, ok
			}()
			if !ok || !pkgOK || accessName == "" || pkg.Name != accessName {
				problems = append(problems, fmt.Sprintf("%s: cannot resolve the permission code of %s: pass a generated access.Perm* constant", pos, sel.Sel.Name))
				return true
			}
			code, known := consts[argSel.Sel.Name]
			if !known {
				problems = append(problems, fmt.Sprintf("%s: access.%s is not a generated permission constant", pos, argSel.Sel.Name))
				return true
			}
			uses = append(uses, permUse{pos: pos, code: code})
			return true
		})
	}
	return uses, problems
}

func checkPermissionUses(uses []permUse, seed map[string]bool) []string {
	var problems []string
	for _, u := range uses {
		if !seed[u.code] {
			problems = append(problems, fmt.Sprintf("%s: permission code %q is not in the permissions seed: run go run ./cmd/tools/permgen", u.pos, u.code))
		}
	}
	return problems
}

// TestPermissionCodes_UsedCodesExistInSeed: every permission call in internal/ and cmd/ passes a
// generated constant whose code is in the seed.
func TestPermissionCodes_UsedCodesExistInSeed(t *testing.T) {
	t.Parallel()
	root, err := testutil.RepoRoot()
	require.NoError(t, err)
	rawSeed, err := os.ReadFile(migsum.SeedPath(filepath.Join(root, "migrations")))
	require.NoError(t, err)
	seed := map[string]bool{}
	for _, m := range seedCodeRe.FindAllStringSubmatch(string(rawSeed), -1) {
		seed[m[1]] = true
	}
	rawConsts, err := os.ReadFile(filepath.Join(root, permgen.ConstantsFile))
	require.NoError(t, err)
	consts := map[string]string{}
	for _, m := range constLineRe.FindAllStringSubmatch(string(rawConsts), -1) {
		consts[m[1]] = m[2]
	}
	require.NotEmpty(t, consts, "no generated constants found: the scanner is broken")
	require.Len(t, seed, len(consts), "the seed and the constants list the same codes")

	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	for _, dir := range []string{"internal", "cmd"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if strings.HasPrefix("/"+rel, accessPkg) {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			files[rel] = f
			return nil
		}))
	}
	uses, problems := scanPermissionUses(fset, files, consts)
	require.GreaterOrEqual(t, len(uses), 2, "the admin routes check codes: fewer uses means the scanner is broken")
	problems = append(problems, checkPermissionUses(uses, seed)...)
	assert.Empty(t, problems)
}

// TestPermissionCodes_ScannerReportsProblems feeds the scanner a synthetic file with a literal, a
// conversion, a parameter, an unknown constant and a constant whose code is missing from the seed.
func TestPermissionCodes_ScannerReportsProblems(t *testing.T) {
	t.Parallel()
	const src = `package orders

import acc "new_project/internal/modules/access"

func (s *svc) A(ctx context.Context, u *auth.User) error {
	return s.access.CheckAccess(ctx, u, "ORDR_READ")
}

func (s *svc) B(ctx context.Context, u *auth.User, code acc.PermissionCode) error {
	return s.access.CheckAccess(ctx, u, code)
}

func (s *svc) C(ctx context.Context, u *auth.User) error {
	return s.access.CheckAccess(ctx, u, acc.PermissionCode("X"))
}

func (s *svc) D(ctx context.Context, u *auth.User) error {
	return s.access.CheckAccess(ctx, u, acc.PermNoSuch)
}

func (s *svc) E(ctx context.Context, u *auth.User) error {
	return s.access.CheckAccess(ctx, u, acc.PermOrderRead)
}

func (s *svc) F() echo.MiddlewareFunc { return s.access.RequirePermission(acc.PermOrderList) }
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "internal/services/orders/fake.go", src, 0)
	require.NoError(t, err)
	uses, problems := scanPermissionUses(fset, map[string]*ast.File{"internal/services/orders/fake.go": f},
		map[string]string{"PermOrderRead": "ORDER_READ", "PermOrderList": "ORDER_LIST"})
	problems = append(problems, checkPermissionUses(uses, map[string]bool{"ORDER_LIST": true})...)
	want := []string{
		"internal/services/orders/fake.go:6: a string literal as the permission code of CheckAccess",
		"internal/services/orders/fake.go:10: cannot resolve the permission code of CheckAccess",
		"internal/services/orders/fake.go:14: cannot resolve the permission code of CheckAccess",
		"internal/services/orders/fake.go:18: access.PermNoSuch is not a generated permission constant",
		`internal/services/orders/fake.go:22: permission code "ORDER_READ" is not in the permissions seed`,
	}
	require.Len(t, problems, len(want), "%q", problems)
	for i, w := range want {
		assert.True(t, strings.HasPrefix(problems[i], w), "problem %d: want %q, got %q", i, w, problems[i])
	}
	assert.Len(t, uses, 2, "E and F resolve")
}
