package schema_test

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	// >>> module: access
	"new_project/internal/modules/access"
	// <<< module: access
	// >>> module: auth
	"new_project/internal/modules/auth"
	// <<< module: auth
	"new_project/tests/internal/testutil"
)

// allModels must list every struct in internal/models and internal/modules/* that embeds
// bun.BaseModel. TestModelRegistryIsComplete fails when a model is added without being listed here.
var allModels = []any{
	// The core's own models first (none yet), then each module's in its block.
	// >>> module: auth
	(*auth.User)(nil),
	(*auth.UserSession)(nil),
	// <<< module: auth
	// >>> module: access
	(*access.Permission)(nil),
	(*access.AdminPermission)(nil),
	// <<< module: access
}

// modelName is "package.Type".
func modelName(m any) string {
	t := reflect.TypeOf(m).Elem()
	return t.PkgPath()[strings.LastIndex(t.PkgPath(), "/")+1:] + "." + t.Name()
}

// TestModelsMatchSchema selects every mapped column of every bun model against the migrated schema, so a
// typo in a column name or a forgotten ALTER in the init migration fails here instead of in production.
// Relations and scanonly fields are not columns and are skipped (bun's Table.Fields excludes them).
func TestModelsMatchSchema(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	ctx := context.Background()

	for _, model := range allModels {
		model := model
		t.Run(modelName(model), func(t *testing.T) {
			table := tdb.DB.Table(reflect.TypeOf(model).Elem())
			tableName := strings.Trim(string(table.SQLNameForSelects), `"`)

			var existing []string
			require.NoError(t, tdb.DB.NewRaw(
				"SELECT column_name FROM information_schema.columns WHERE table_schema = 'public' AND table_name = ?",
				tableName,
			).Scan(ctx, &existing))
			require.NotEmpty(t, existing, "table %q for model %s does not exist in the schema", tableName, modelName(model))

			have := make(map[string]bool, len(existing))
			for _, c := range existing {
				have[c] = true
			}
			var missing []string
			for _, f := range table.Fields {
				if !have[f.Name] {
					missing = append(missing, f.Name)
				}
			}
			sort.Strings(missing)
			assert.Empty(t, missing, "model %s maps columns that table %q does not have", modelName(model), tableName)

			// The same SELECT shape production code issues for this model.
			_, err := tdb.DB.NewSelect().Model(model).Limit(0).Exec(ctx)
			assert.NoError(t, err, "SELECT of all mapped columns of %s failed", modelName(model))
		})
	}
}

// TestModelRegistryIsComplete discovers the bun models with go/ast and requires each to be in allModels.
func TestModelRegistryIsComplete(t *testing.T) {
	t.Parallel()
	root, err := testutil.RepoRoot()
	require.NoError(t, err)

	discovered := discoverBunModels(t, filepath.Join(root, "internal", "models"))
	moduleDirs, err := filepath.Glob(filepath.Join(root, "internal", "modules", "*"))
	require.NoError(t, err)
	for _, dir := range moduleDirs {
		for name := range discoverBunModels(t, dir) {
			discovered[name] = true
		}
	}
	// No floor on len(discovered): a tree without the auth and access modules has no model. A void scan
	// still fails below while allModels lists any model (each listed model must be discovered).

	listed := make(map[string]bool, len(allModels))
	for _, m := range allModels {
		name := modelName(m)
		assert.False(t, listed[name], "model %s is listed twice in allModels", name)
		listed[name] = true
	}

	for name := range discovered {
		assert.True(t, listed[name],
			"model %s embeds bun.BaseModel but is not in allModels (tests/schema/model_schema_test.go): add it", name)
	}
	for name := range listed {
		assert.True(t, discovered[name], "allModels lists %s, which is not a bun model in internal/models or internal/modules", name)
	}
}

// discoverBunModels returns the "package.Type" names of struct types that embed bun.BaseModel.
func discoverBunModels(t *testing.T, dir string) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	require.NoError(t, err)

	found := make(map[string]bool)
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err)

		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			st, ok := spec.Type.(*ast.StructType)
			if !ok || st.Fields == nil {
				return true
			}
			for _, field := range st.Fields.List {
				sel, ok := field.Type.(*ast.SelectorExpr)
				if !ok || len(field.Names) != 0 || sel.Sel.Name != "BaseModel" {
					continue
				}
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "bun" {
					found[file.Name.Name+"."+spec.Name.Name] = true
				}
			}
			return true
		})
	}
	return found
}

// Every time column of the schema is TIMESTAMPTZ: times are UTC instants, never local wall clock.
func TestEveryTimeColumnIsTimestamptz(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	var bad []string
	require.NoError(t, tdb.DB.NewRaw(`SELECT table_name || '.' || column_name FROM information_schema.columns
		WHERE table_schema = 'public' AND data_type IN ('timestamp without time zone', 'time without time zone')
		ORDER BY 1`).Scan(context.Background(), &bad))
	assert.Empty(t, bad, "time columns without a time zone (use TIMESTAMPTZ)")
	var zoned int
	require.NoError(t, tdb.DB.NewRaw(`SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND data_type = 'timestamp with time zone'`).Scan(context.Background(), &zoned))
	assert.Positive(t, zoned, "the check must see the time columns")
}
