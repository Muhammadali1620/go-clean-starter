package server_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/core/container"
	"new_project/internal/core/server"
	"new_project/tests/internal/testutil"
)

// Swagger is the API contract: the frontend reads only docs/swagger.json. Every route the router
// mounts has a swagger operation, every swagger operation is a mounted route, and every handler's
// godoc is complete (TestSwaggerGodoc_EveryHandlerIsComplete).

// routeExempt are mounted routes that are not API operations, each with its reason.
var routeExempt = map[string]string{
	"GET /swagger/*": "the swagger UI itself",
	// >>> module: media
	"GET /uploads/*": "static uploaded files (the media module), served by path",
	// <<< module: media
	// The bot module's webhook (a comment line keeps gofmt's alignment stable when a module block is stripped).
	"POST /api/v1/tg/webhook": "Telegram's webhook (the bot module), authenticated by its secret token header: not a client API",
}

// echoPathParam turns /x/:id into /x/{id}.
var echoPathParam = regexp.MustCompile(`:(\w+)`)

// mountedRoutes builds the production router (every module's routes, dev routes on, the bot in
// webhook mode and the WebSocket module on so their routes are mounted too) without a database: route registration never queries.
func mountedRoutes(t *testing.T) map[string]bool {
	t.Helper()
	cfg, err := testutil.LoadTestConfig()
	require.NoError(t, err)
	cfg.Bot = config.BotConfig{Token: "1:test", UpdateMode: config.BotModeWebhook,
		WebhookURL: "https://bot.example.com/api/v1/tg/webhook", WebhookSecretToken: "0123456789abcdef"}
	// >>> module: ws
	cfg.WS.Enabled = true // off by default: mounted here so its routes are checked against the contract
	// <<< module: ws
	c, err := container.InitializeContainer(nil, cfg, container.Deps{})
	require.NoError(t, err)
	e := server.NewRouter(c, server.ProductionRouterOptions())
	routes := map[string]bool{}
	for _, r := range e.Routes() {
		if r.Method == "echo_route_any" || strings.HasPrefix(r.Method, "echo_") || r.Name == "" && r.Path == "" {
			continue
		}
		if strings.HasSuffix(r.Name, "RouteNotFound") || r.Method == "RouteNotFound" {
			continue
		}
		routes[r.Method+" "+echoPathParam.ReplaceAllString(r.Path, "{$1}")] = true
	}
	return routes
}

func swaggerOperations(t *testing.T) map[string]bool {
	t.Helper()
	root, err := testutil.RepoRoot()
	require.NoError(t, err)
	raw, err := os.ReadFile(filepath.Join(root, "docs", "swagger.json"))
	require.NoError(t, err)
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	ops := map[string]bool{}
	for path, methods := range doc.Paths {
		for method := range methods {
			ops[strings.ToUpper(method)+" "+path] = true
		}
	}
	return ops
}

// routeCoverage compares mounted routes and swagger operations.
func routeCoverage(routes, ops map[string]bool, exempt map[string]string) (undocumented, unmounted, stale []string) {
	used := map[string]bool{}
	for r := range routes {
		if _, ok := exempt[r]; ok {
			used[r] = true
			continue
		}
		if !ops[r] {
			undocumented = append(undocumented, r)
		}
	}
	for op := range ops {
		if !routes[op] {
			unmounted = append(unmounted, op)
		}
	}
	for r, reason := range exempt {
		if !used[r] || strings.TrimSpace(reason) == "" {
			stale = append(stale, r)
		}
	}
	sort.Strings(undocumented)
	sort.Strings(unmounted)
	sort.Strings(stale)
	return undocumented, unmounted, stale
}

func TestSwagger_EveryRouteIsDocumented(t *testing.T) {
	t.Parallel()
	routes := mountedRoutes(t)
	require.NotEmpty(t, routes, "the router must mount routes (at least /health): the scanner is broken")
	undocumented, unmounted, stale := routeCoverage(routes, swaggerOperations(t), routeExempt)
	assert.Empty(t, undocumented, "routes without a swagger operation (add the godoc and run scripts/swagger.sh)")
	assert.Empty(t, unmounted, "swagger operations no route serves (regenerate docs/)")
	assert.Empty(t, stale, "stale or unexplained routeExempt entries")
}

func TestSwagger_CoverageCheckFindsPlantedGaps(t *testing.T) {
	t.Parallel()
	routes := map[string]bool{"GET /a": true, "POST /b/{id}": true, "GET /swagger/*": true}
	ops := map[string]bool{"GET /a": true, "DELETE /gone": true}
	undocumented, unmounted, stale := routeCoverage(routes, ops, map[string]string{"GET /swagger/*": "ui", "GET /old": "x"})
	assert.Equal(t, []string{"POST /b/{id}"}, undocumented)
	assert.Equal(t, []string{"DELETE /gone"}, unmounted)
	assert.Equal(t, []string{"GET /old"}, stale)
}

// requiredAnnotations every handler godoc carries.
var requiredAnnotations = []string{"@Summary", "@Description", "@Tags", "@Produce", "@Success", "@Router"}

// godocProblems checks the handler functions of one file: an exported method or function with the
// signature (echo.Context) error, or a function returning echo.HandlerFunc, that has @Router.
func godocProblems(fset *token.FileSet, f *ast.File) []string {
	var out []string
	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || !fd.Name.IsExported() || !isHandlerFunc(fd) {
			continue
		}
		where := fset.Position(fd.Pos()).String() + " " + fd.Name.Name
		doc := ""
		if fd.Doc != nil {
			doc = fd.Doc.Text()
		}
		if !strings.Contains(doc, "@Router") {
			out = append(out, where+": no @Router (every handler is a documented route)")
			continue
		}
		for _, a := range requiredAnnotations {
			if !strings.Contains(doc, a) {
				out = append(out, where+": missing "+a)
			}
		}
		failures := regexp.MustCompile(`@Failure\s+(\d{3})\s+\{object\}\s+(\S+)`).FindAllStringSubmatch(doc, -1)
		codes := map[string]bool{}
		for _, m := range failures {
			codes[m[1]] = true
			if !strings.HasSuffix(m[2], "ErrorResponse") && !strings.HasSuffix(m[2], "HealthStatus") {
				out = append(out, where+": @Failure "+m[1]+" must use dto.ErrorResponse")
			}
		}
		need := []string{"500"}
		if strings.Contains(doc, "@Security") {
			need = append(need, "401")
		}
		// A write that takes input (a body, a path or a query parameter) can be refused with 400; one
		// without any (log out) cannot, and its doc must not claim it.
		if regexp.MustCompile(`@Router\s+\S+\s+\[(post|put|patch)\]`).MatchString(doc) && strings.Contains(doc, "@Param") {
			need = append(need, "400")
		}
		if strings.Contains(doc, "/health") {
			need = []string{"503"}
		}
		for _, c := range need {
			if !codes[c] {
				out = append(out, where+": missing @Failure "+c)
			}
		}
	}
	return out
}

func isHandlerFunc(fd *ast.FuncDecl) bool {
	t := fd.Type
	if t.Results != nil && len(t.Results.List) == 1 {
		if sel, ok := t.Results.List[0].Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "HandlerFunc" {
			return true
		}
	}
	if t.Params == nil || len(t.Params.List) != 1 || t.Results == nil || len(t.Results.List) != 1 {
		return false
	}
	sel, ok := t.Params.List[0].Type.(*ast.SelectorExpr)
	res, ok2 := t.Results.List[0].Type.(*ast.Ident)
	return ok && ok2 && sel.Sel.Name == "Context" && res.Name == "error"
}

// handlerFiles are the files that hold handlers: internal/handlers, every module's *handler*.go and
// the health handler.
func handlerFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	// A module's routes file may hold a small handler of its own (routes_worker.go: the dev worker ping).
	for _, pattern := range []string{"internal/handlers/*.go", "internal/modules/*/*handler*.go", "internal/core/middleware/health.go",
		"internal/core/server/routes_*.go"} {
		m, err := filepath.Glob(filepath.Join(root, pattern))
		require.NoError(t, err)
		files = append(files, m...)
	}
	return files
}

// routerAnnotations counts the @Router lines of internal/ (non-test Go files) as plain text: a floor for
// the AST scan that follows the tree (fewer handlers once a module is removed), independent of that scan.
func routerAnnotations(t *testing.T, root string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") && strings.Contains(line, "@Router") {
				n++
			}
		}
		return nil
	})
	require.NoError(t, err)
	return n
}

func TestSwaggerGodoc_EveryHandlerIsComplete(t *testing.T) {
	t.Parallel()
	root, err := testutil.RepoRoot()
	require.NoError(t, err)
	fset := token.NewFileSet()
	var problems []string
	handlers := 0
	for _, p := range handlerFiles(t, root) {
		f, err := parser.ParseFile(fset, p, nil, parser.ParseComments)
		require.NoError(t, err)
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.IsExported() && isHandlerFunc(fd) {
				handlers++
			}
		}
		problems = append(problems, godocProblems(fset, f)...)
	}
	routers := routerAnnotations(t, root)
	require.Positive(t, routers, "internal/ has no @Router line (the core's health handler has one)")
	require.GreaterOrEqual(t, handlers, routers, "the scan must see every handler that has a @Router line")
	assert.Empty(t, problems, "incomplete handler godoc (swagger is the frontend's only contract)")
}

func TestSwaggerGodoc_FindsPlantedGaps(t *testing.T) {
	t.Parallel()
	src := `package h

import "github.com/labstack/echo/v4"

type H struct{}

// Good does it.
//
//	@Summary		Good
//	@Description	Good.
//	@Tags			X
//	@Produce		json
//	@Success		200	{object}	dto.BaseResponse[int]
//	@Failure		400	{object}	dto.ErrorResponse
//	@Failure		401	{object}	dto.ErrorResponse
//	@Failure		500	{object}	dto.ErrorResponse
//	@Router			/a [post]
//	@Security		BearerAuth
func (h *H) Good(c echo.Context) error { return nil }

// NoSummary.
//
//	@Tags			X
//	@Description	x
//	@Produce		json
//	@Success		200	{object}	dto.BaseResponse[int]
//	@Failure		500	{object}	models.AppError
//	@Router			/b [get]
func (h *H) NoSummary(c echo.Context) error { return nil }

// Undocumented has no godoc.
func (h *H) Undocumented(c echo.Context) error { return nil }

func (h *H) helper(c echo.Context) error { return nil }
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "h.go", src, parser.ParseComments)
	require.NoError(t, err)
	got := strings.Join(godocProblems(fset, f), "\n")
	assert.NotContains(t, got, " Good:")
	assert.Contains(t, got, "NoSummary: missing @Summary")
	assert.Contains(t, got, "NoSummary: @Failure 500 must use dto.ErrorResponse")
	assert.Contains(t, got, "Undocumented: no @Router")
	assert.NotContains(t, got, "helper")
}

// Every exported field of a response or request type of the API carries an example tag, so the
// swagger examples are complete. Nested structs, slices of structs and type parameters carry
// their examples in their own fields.
func TestSwaggerGodoc_EveryDTOFieldHasAnExample(t *testing.T) {
	t.Parallel()
	root, err := testutil.RepoRoot()
	require.NoError(t, err)
	var files []string
	for _, pattern := range []string{"internal/dto/*.go", "internal/modules/*/*_dto.go", "internal/core/middleware/health.go"} {
		m, err := filepath.Glob(filepath.Join(root, pattern))
		require.NoError(t, err)
		files = append(files, m...)
	}
	fset := token.NewFileSet()
	var parsed []*ast.File
	structs := map[string]bool{} // the struct types the scan checks: a field of one is exempt
	for _, p := range files {
		f, err := parser.ParseFile(fset, p, nil, 0)
		require.NoError(t, err)
		parsed = append(parsed, f)
		ast.Inspect(f, func(n ast.Node) bool {
			if ts, ok := n.(*ast.TypeSpec); ok {
				if _, isStruct := ts.Type.(*ast.StructType); isStruct {
					structs[ts.Name.Name] = true
				}
			}
			return true
		})
	}
	var missing []string
	fields := 0
	for _, f := range parsed {
		ast.Inspect(f, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok || !ts.Name.IsExported() {
				return true
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				return true
			}
			typeParams := map[string]bool{}
			for name := range structs {
				typeParams[name] = true // checked as a type of its own
			}
			if ts.TypeParams != nil {
				for _, tp := range ts.TypeParams.List {
					for _, n := range tp.Names {
						typeParams[n.Name] = true
					}
				}
			}
			for _, fld := range st.Fields.List {
				if len(fld.Names) == 0 || !fld.Names[0].IsExported() || exampleExempt(fld.Type, typeParams) {
					continue
				}
				// Only API fields (a json name) carry examples; internal option types have none.
				if fld.Tag == nil || !strings.Contains(fld.Tag.Value, `json:"`) || strings.Contains(fld.Tag.Value, `json:"-"`) {
					continue
				}
				fields++
				if fld.Tag == nil || !strings.Contains(fld.Tag.Value, `example:"`) {
					missing = append(missing, fset.Position(fld.Pos()).String()+" "+ts.Name.Name+"."+fld.Names[0].Name)
				}
			}
			return true
		})
	}
	require.GreaterOrEqual(t, fields, 5, "the scan must see the DTO fields")
	assert.Empty(t, missing, "DTO fields without an example tag")
}

// exampleExempt: a type parameter, a struct (inline, or one of the scanned struct types, passed in
// typeParams), a slice or map of non-basic values, or an any.
func exampleExempt(e ast.Expr, typeParams map[string]bool) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return typeParams[x.Name] || x.Name == "any"
	case *ast.ArrayType:
		return exampleExempt(x.Elt, typeParams) || !isBasicIdent(x.Elt)
	case *ast.MapType:
		return true
	case *ast.StarExpr:
		return exampleExempt(x.X, typeParams)
	case *ast.InterfaceType, *ast.StructType:
		return true
	}
	return false
}

func isBasicIdent(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Obj == nil && strings.ToLower(id.Name[:1]) == id.Name[:1]
}
