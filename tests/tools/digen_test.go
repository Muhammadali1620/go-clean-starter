package tools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/tools/digen"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, parent, dir)
		dir = parent
	}
}

// The committed container is exactly what digen generates from the tree now: no hand edit, no
// stale generation, and the output is deterministic (two renders are byte-identical).
func TestDigen_CommittedContainerMatchesTheTree(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	data, err := digen.Scan(root)
	require.NoError(t, err)
	containerSrc, wireSrc, err := digen.Render(data)
	require.NoError(t, err)
	again, wireAgain, err := digen.Render(data)
	require.NoError(t, err)
	assert.Equal(t, containerSrc, again, "deterministic")
	assert.Equal(t, wireSrc, wireAgain, "deterministic")

	committed, err := os.ReadFile(filepath.Join(root, "internal", "core", "container", "container_gen.go"))
	require.NoError(t, err)
	assert.Equal(t, string(containerSrc), string(committed), "run `go run ./cmd/tools/digen`")
	committedWire, err := os.ReadFile(filepath.Join(root, "internal", "core", "container", "wire.go"))
	require.NoError(t, err)
	assert.Equal(t, string(wireSrc), string(committedWire), "run `go run ./cmd/tools/digen`")
}

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, src := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(src), 0o644))
	}
	return root
}

func TestDigen_ScanRules(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod": "module example.com/demo\n\ngo 1.25\n",
		"internal/services/b_service.go": `package services

// NewOrderService builds it.
//
// @inject
func NewOrderService() OrderService { return nil }

type OrderService interface{}
`,
		"internal/services/a_service.go": `package services

//	@inject
func NewAuditService() *AuditService { return nil }

type AuditService struct{}

// @injector is not the directive.
func NewIgnored() *AuditService { return nil }
`,
		"internal/services/x_test.go":         "package services\n\n// @inject\nfunc NewFromTest() int { return 0 }\n",
		"internal/modules/billing/repo.go":    "package billing\n\n// @inject\nfunc NewInvoiceRepository() InvoiceRepository { return nil }\n\ntype InvoiceRepository interface{}\n",
		"internal/modules/billing/handler.go": "package billing\n\n// @inject\nfunc NewHandler() *Handler { return nil }\n\ntype Handler struct{}\n",
		"internal/core/database/redis.go":     "package database\n",
		"internal/providers/firebase/push.go": "package firebase\n",
	})
	data, err := digen.Scan(root)
	require.NoError(t, err)
	assert.Equal(t, "example.com/demo", data.ModuleName)
	require.Len(t, data.Services, 2, "sorted, the test file and a non-directive comment ignored")
	assert.Equal(t, "Audit", data.Services[0].FieldName)
	assert.Equal(t, "*services.AuditService", data.Services[0].FieldType)
	assert.Equal(t, "Order", data.Services[1].FieldName)
	require.Len(t, data.Modules, 1)
	assert.Equal(t, "BillingModule", data.Modules[0].StructName)
	assert.Equal(t, []string{"Handler", "Invoice"}, []string{data.Modules[0].Targets[0].FieldName, data.Modules[0].Targets[1].FieldName})
	assert.True(t, data.HasRedis)
	assert.True(t, data.HasFirebase)
	assert.False(t, data.HasWorker)
	assert.False(t, data.HasBot)

	containerSrc, _, err := digen.Render(data)
	require.NoError(t, err)
	src := string(containerSrc)
	assert.Regexp(t, `Redis\s+\*redis\.Client`, src)
	assert.NotContains(t, src, "Distributor", "no worker module, no distributor field")
	assert.Regexp(t, `Billing\s+BillingModule`, src)
}

func TestDigen_RefusesBrokenInput(t *testing.T) {
	t.Parallel()
	broken := writeTree(t, map[string]string{
		"go.mod":                 "module example.com/demo\n",
		"internal/services/a.go": "package services\n\nfunc broken( {\n",
	})
	_, err := digen.Scan(broken)
	require.Error(t, err, "a parse error never silently drops a layer")
	assert.Contains(t, err.Error(), "parse")

	clash := writeTree(t, map[string]string{
		"go.mod":                 "module example.com/demo\n",
		"internal/services/a.go": "package services\n\n// @inject\nfunc NewUserService() *A { return nil }\n\n// @inject\nfunc NewUserRepository() *A { return nil }\n\ntype A struct{}\n",
	})
	_, err = digen.Scan(clash)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "both map to the field User")

	generic := writeTree(t, map[string]string{
		"go.mod":                 "module example.com/demo\n",
		"internal/services/a.go": "package services\n\n// @inject\nfunc NewThings() []string { return nil }\n",
	})
	_, err = digen.Scan(generic)
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "unsupported result type"), err.Error())
}

// When wire fails, the previous generated files are restored.
func TestDigen_RestoresTheFilesWhenWireFails(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod": "module example.com/demo\n",
		"internal/core/container/container_gen.go": "package container // old\n",
		"internal/core/container/wire.go":          "package container // old wire\n",
	})
	err := digen.Run(digen.Options{Root: root, RunWire: func(string) error { return os.ErrPermission }})
	require.Error(t, err)
	got, readErr := os.ReadFile(filepath.Join(root, "internal", "core", "container", "container_gen.go"))
	require.NoError(t, readErr)
	assert.Equal(t, "package container // old\n", string(got))
}
