package tools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/tools/migsum"
	"new_project/internal/tools/permgen"
)

func codesOf(t *testing.T, root string) []string {
	t.Helper()
	codes, err := permgen.Collect(root)
	require.NoError(t, err)
	var out []string
	for _, c := range codes {
		out = append(out, c.Code)
	}
	return out
}

func crud(base string) []string {
	return []string{base + "_CREATE", base + "_READ", base + "_UPDATE", base + "_DELETE"}
}

// The struct rules: only tables (bun.BaseModel) get codes; @no-permissions opts out; custom codes in
// both spellings, from the struct doc and field docs and comments; a grouped declaration's spec doc
// wins over the group's; acronyms make one word.
func TestPermgen_StructRules(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod": "module example.com/demo\n",
		"internal/models/a_models.go": `package models

import "github.com/uptrace/bun"

// AuditModel is embedded, not a table: no codes.
type AuditModel struct{ ID int64 }

// AppError is not a table.
type AppError struct{ Message string }

// Order is a table.
// @permission: ORDER_REFUND Refund an order
//@permission: ORDER_EXPORT
type Order struct {
	bun.BaseModel ` + "`bun:\"table:orders\"`" + `
	AuditModel
	// @permission: ORDER_NOTE_EDIT
	Note string
	Total int // @permission: ORDER_TOTAL_SEE
}

// HTTPClient is a table with an acronym.
type HTTPClient struct {
	bun.BaseModel
}

// Secret has no codes.
//
// @no-permissions
// @permission: SECRET_PEEK
type Secret struct {
	bun.BaseModel
}

// The group's doc: it applies to every spec without its own.
// @no-permissions
type (
	// Visit has its own doc, so the group's opt-out does not apply.
	Visit struct{ bun.BaseModel }
	Hidden struct{ bun.BaseModel }
)

/* @permission: BLOCK_COMMENT_IGNORED */
type UserV2Token struct{ bun.BaseModel }
`,
		"internal/models/b_aliased.go": `package models

import orm "github.com/uptrace/bun"

type Aliased struct{ orm.BaseModel }

type NotBun struct{ BaseModel struct{} }
`,
	})
	got := codesOf(t, root)
	want := append(append([]string{}, crud("ORDER")...), "ORDER_REFUND", "ORDER_EXPORT", "ORDER_NOTE_EDIT", "ORDER_TOTAL_SEE")
	want = append(want, crud("HTTP_CLIENT")...)
	want = append(want, crud("VISIT")...)
	want = append(want, crud("USER_V2_TOKEN")...)
	want = append(want, crud("ALIASED")...)
	assert.Equal(t, want, got)
	assert.NotContains(t, strings.Join(got, " "), "AUDIT_MODEL")
	assert.NotContains(t, strings.Join(got, " "), "APP_ERROR")
	assert.NotContains(t, strings.Join(got, " "), "SECRET")
	assert.NotContains(t, strings.Join(got, " "), "HIDDEN")

	codes, err := permgen.Collect(root)
	require.NoError(t, err)
	for _, c := range codes {
		if c.Code == "ORDER_REFUND" {
			assert.Equal(t, "Refund an order", c.Description)
		}
	}
	for in, want := range map[string]string{"HTTPClient": "HTTP_CLIENT", "AdminPermission": "ADMIN_PERMISSION",
		"UserV2Token": "USER_V2_TOKEN", "ID": "ID", "OAuthApp": "O_AUTH_APP", "User": "USER"} {
		assert.Equal(t, want, permgen.CamelToSnake(in), in)
	}
}

// Every folder below internal/modules is scanned (and testdata, _* folders skipped); a code appears
// once.
func TestPermgen_ScansModules(t *testing.T) {
	t.Parallel()
	model := func(pkg, name string) string {
		return "package " + pkg + "\n\nimport \"github.com/uptrace/bun\"\n\ntype " + name + " struct{ bun.BaseModel }\n"
	}
	root := writeTree(t, map[string]string{
		"go.mod":                               "module example.com/demo\n",
		"internal/modules/billing/invoice.go":  model("billing", "Invoice"),
		"internal/modules/billing/sub/item.go": model("sub", "Item"),
		"internal/modules/billing/item_dup.go": model("billing", "Item"),
		"internal/modules/x/testdata/t.go":     model("testdata", "Ignored"),
		"internal/modules/_draft/d.go":         model("draft", "Draft"),
		"internal/modules/billing/x_test.go":   model("billing", "FromTest"),
	})
	got := codesOf(t, root)
	assert.Equal(t, append(crud("INVOICE"), crud("ITEM")...), got)
}

// Invalid input: a custom code outside the format (a quote included) is an error naming its file and
// line; a file that does not parse is an error; nothing is written in either case.
func TestPermgen_RefusesBadInput(t *testing.T) {
	t.Parallel()
	for name, src := range map[string]string{
		"quote in a code": "package models\n\nimport \"github.com/uptrace/bun\"\n\n// @permission: X'Y\ntype A struct{ bun.BaseModel }\n",
		"lower case":      "package models\n\nimport \"github.com/uptrace/bun\"\n\n// @permission: report_export\ntype A struct{ bun.BaseModel }\n",
		"empty code":      "package models\n\nimport \"github.com/uptrace/bun\"\n\n// @permission:\ntype A struct{ bun.BaseModel }\n",
	} {
		root := writeTree(t, map[string]string{"go.mod": "module example.com/demo\n", "internal/models/a.go": src})
		_, _, err := permgen.Run(root)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "internal/models/a.go:5: invalid permission code", name)
		_, statErr := os.Stat(migsum.SeedPath(filepath.Join(root, "migrations")))
		assert.True(t, os.IsNotExist(statErr), "%s: nothing written", name)
	}
	broken := writeTree(t, map[string]string{"go.mod": "module example.com/demo\n", "internal/models/a.go": "package models\n\ntype A struct {\n"})
	_, _, err := permgen.Run(broken)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parse")
}

// A quote in a description is escaped (the seed stays valid SQL and valid JSON); zero codes give a
// valid statement that changes nothing; the outputs are deterministic.
func TestPermgen_RenderSQL(t *testing.T) {
	t.Parallel()
	sql := permgen.RenderSQL([]permgen.Code{{Code: "A_READ", Description: `it's "quoted"`}, {Code: "B_READ", Description: "B READ"}})
	assert.Contains(t, sql, `('A_READ', '{"en":"it''s \"quoted\""}', 1),`)
	assert.Contains(t, sql, "('B_READ', '{\"en\":\"B READ\"}', 2)\n) AS v (code, description, ord)")
	assert.True(t, strings.HasSuffix(sql, "ON CONFLICT (code) DO NOTHING;\n"))
	assert.Equal(t, sql, permgen.RenderSQL([]permgen.Code{{Code: "A_READ", Description: `it's "quoted"`}, {Code: "B_READ", Description: "B READ"}}))

	empty := permgen.RenderSQL(nil)
	assert.Equal(t, permgen.SeedHeader+"SELECT 1 WHERE false;\n", empty)
	constants, err := permgen.RenderConstants(nil)
	require.NoError(t, err)
	assert.Contains(t, string(constants), "package access")

	_, err = permgen.RenderConstants([]permgen.Code{{Code: "A_B"}, {Code: "AB"}})
	assert.NoError(t, err, "A_B and AB are PermAB and PermAb")
	_, err = permgen.RenderConstants([]permgen.Code{{Code: "A_B"}, {Code: "A__B"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "A_B and A__B map to the same constant PermAB")
}

// Run writes both files; a second run gives byte-identical files.
func TestPermgen_RunTwiceIsIdempotent(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod":               "module example.com/demo\n",
		"internal/models/a.go": "package models\n\nimport \"github.com/uptrace/bun\"\n\ntype Zeta struct{ bun.BaseModel }\n\ntype Alpha struct{ bun.BaseModel }\n",
	})
	require.NoError(t, os.MkdirAll(filepath.Join(root, "internal/modules/access"), 0o755))
	_, n, err := permgen.Run(root)
	require.NoError(t, err)
	assert.Equal(t, 8, n)
	seed1, err := os.ReadFile(migsum.SeedPath(filepath.Join(root, "migrations")))
	require.NoError(t, err)
	gen1, err := os.ReadFile(filepath.Join(root, permgen.ConstantsFile))
	require.NoError(t, err)
	_, _, err = permgen.Run(root)
	require.NoError(t, err)
	seed2, err := os.ReadFile(migsum.SeedPath(filepath.Join(root, "migrations")))
	require.NoError(t, err)
	gen2, err := os.ReadFile(filepath.Join(root, permgen.ConstantsFile))
	require.NoError(t, err)
	assert.Equal(t, seed1, seed2)
	assert.Equal(t, gen1, gen2)
	assert.Less(t, strings.Index(string(gen1), "PermAlphaCreate"), strings.Index(string(gen1), "PermZetaCreate"), "constants sorted")
	assert.Less(t, strings.Index(string(seed1), "ZETA_CREATE"), strings.Index(string(seed1), "ALPHA_CREATE"), "the seed keeps declaration order")
}

// The committed seed and constants are exactly what permgen generates from the tree now.
func TestPermgen_CommittedFilesMatchTheTree(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	codes, err := permgen.Collect(root)
	require.NoError(t, err)
	constants, err := permgen.RenderConstants(codes)
	require.NoError(t, err)
	committedSeed, err := os.ReadFile(migsum.SeedPath(filepath.Join(root, "migrations")))
	require.NoError(t, err, "the access module's seed is missing: run `go run ./cmd/tools/permgen`")
	assert.Equal(t, permgen.RenderSQL(codes), string(committedSeed), "run `go run ./cmd/tools/permgen`")
	committedGen, err := os.ReadFile(filepath.Join(root, permgen.ConstantsFile))
	require.NoError(t, err)
	assert.Equal(t, string(constants), string(committedGen), "run `go run ./cmd/tools/permgen`")
}
