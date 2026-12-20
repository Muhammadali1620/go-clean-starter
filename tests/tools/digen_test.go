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
	assert.Equal(t, "AuditService", data.Services[0].FieldName)
	assert.Equal(t, "*services.AuditService", data.Services[0].FieldType)
	assert.Equal(t, "OrderService", data.Services[1].FieldName)
	require.Len(t, data.Modules, 1)
	assert.Equal(t, "BillingModule", data.Modules[0].StructName)
	assert.Equal(t, []string{"Handler", "InvoiceRepository"}, []string{data.Modules[0].Targets[0].FieldName, data.Modules[0].Targets[1].FieldName})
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
	assert.Contains(t, err.Error(), "services.NewUserRepository and services.NewUserService both map to the field A")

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

// Every module folder gets its container struct, even before its first @inject constructor.
func TestDigen_EmptyModuleGetsStruct(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod":                          "module example.com/demo\n",
		"internal/modules/audit/doc.go":   "// Package audit is new.\npackage audit\n",
		"internal/modules/empty/.keep":    "",
		"internal/modules/_draft/x.go":    "package draft\n\n// @inject\nfunc NewX() *X { return nil }\n\ntype X struct{}\n",
		"internal/modules/testdata/x.go":  "package testdata\n",
		"internal/modules/billing/doc.go": "package billing\n",
	})
	data, err := digen.Scan(root)
	require.NoError(t, err)
	var names []string
	for _, m := range data.Modules {
		names = append(names, m.StructName)
		assert.Empty(t, m.Targets)
	}
	assert.Equal(t, []string{"AuditModule", "BillingModule", "EmptyModule"}, names, "_draft and testdata are skipped like the go tool does")
	containerSrc, wireSrc, err := digen.Render(data)
	require.NoError(t, err)
	assert.Regexp(t, `Audit\s+AuditModule`, string(containerSrc))
	assert.Contains(t, string(wireSrc), "wire.Struct(new(EmptyModule), \"*\")")
	assert.NotContains(t, string(containerSrc), "example.com/demo/internal/modules/audit", "no constructor, no import")
}

// The field is the result type's name, never a suffix rule on the constructor's name.
func TestDigen_FieldNameIsResultType(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod": "module example.com/demo\n",
		"internal/repositories/cache.go": `package repositories

import "github.com/redis/go-redis/v9"

// @inject
func NewRedisCacheRepository(c *redis.Client) CacheRepository { return nil }

type CacheRepository interface{}

// @inject
func NewXyzStorage() *XyzStorage { return nil }

type XyzStorage struct{}

// @inject
func NewClient() *redis.Client { return nil }
`,
	})
	data, err := digen.Scan(root)
	require.NoError(t, err)
	got := map[string]string{}
	for _, tg := range data.Repositories {
		got[tg.Func] = tg.FieldName + " " + tg.FieldType
	}
	assert.Equal(t, map[string]string{
		"NewRedisCacheRepository": "CacheRepository repositories.CacheRepository",
		"NewXyzStorage":           "XyzStorage *repositories.XyzStorage",
		"NewClient":               "Client *redis.Client",
	}, got)

	unexported := writeTree(t, map[string]string{
		"go.mod":                 "module example.com/demo\n",
		"internal/services/a.go": "package services\n\n// @inject\nfunc NewA() *a { return nil }\n\ntype a struct{}\n",
	})
	_, err = digen.Scan(unexported)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "internal/services/a.go: @inject constructor NewA: result type a is not exported")
}

// Two constructors of one struct with the same result type name are an error naming both, also
// across packages below one layer.
func TestDigen_FieldNameCollisionNamesBoth(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod":                           "module example.com/demo\n",
		"internal/services/orders/svc.go":  "package orders\n\n// @inject\nfunc NewService() *Service { return nil }\n\ntype Service struct{}\n",
		"internal/services/billing/svc.go": "package billing\n\n// @inject\nfunc NewBillingService() *Service { return nil }\n\ntype Service struct{}\n",
	})
	_, err := digen.Scan(root)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Services: constructors services_billing.NewBillingService and services_orders.NewService both map to the field Service")
}

// A generic result gets a field named after the type and its arguments, and the container imports
// the arguments' packages; a type-parameterised constructor and unnamed results are refused.
func TestDigen_GenericResultTypes(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod":                  "module example.com/demo\n",
		"internal/models/user.go": "package models\n\ntype User struct{}\n",
		"internal/repositories/repo.go": `package repositories

import "example.com/demo/internal/models"

type Repo[T any] struct{}

type Pair[A, B any] struct{}

type Note struct{}

// @inject
func NewUserRepo() *Repo[models.User] { return nil }

// @inject
func NewPairRepo() Repo[Pair[Note, int]] { return Repo[Pair[Note, int]]{} }
`,
	})
	data, err := digen.Scan(root)
	require.NoError(t, err)
	got := map[string]string{}
	for _, tg := range data.Repositories {
		got[tg.FieldName] = tg.FieldType
	}
	assert.Equal(t, map[string]string{
		"RepoUser":        "*repositories.Repo[models.User]",
		"RepoPairNoteInt": "repositories.Repo[repositories.Pair[repositories.Note, int]]",
	}, got)
	containerSrc, _, err := digen.Render(data)
	require.NoError(t, err)
	assert.Contains(t, string(containerSrc), `"example.com/demo/internal/models"`, "a type argument's package is imported")

	for name, src := range map[string]string{
		"type parameters": "package services\n\n// @inject\nfunc NewAny[T any]() *T { return nil }\n",
		"slice":           "package services\n\n// @inject\nfunc NewThings() []string { return nil }\n",
		"map":             "package services\n\n// @inject\nfunc NewIndex() map[string]int { return nil }\n",
		"func":            "package services\n\n// @inject\nfunc NewHook() func() { return nil }\n",
		"channel":         "package services\n\n// @inject\nfunc NewQueue() chan int { return nil }\n",
	} {
		tree := writeTree(t, map[string]string{"go.mod": "module example.com/demo\n", "internal/services/a.go": src})
		_, err := digen.Scan(tree)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "internal/services/a.go: @inject constructor New", name)
	}
}

// digen walks below a layer folder and below a module folder; each package below gets its own
// import name.
func TestDigen_RecursesBelowLayers(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod":                                  "module example.com/demo\n",
		"internal/services/root.go":               "package services\n\n// @inject\nfunc NewRootService() *RootService { return nil }\n\ntype RootService struct{}\n",
		"internal/services/orders/svc.go":         "package orders\n\n// @inject\nfunc NewOrderService() *OrderService { return nil }\n\ntype OrderService struct{}\n",
		"internal/services/orders/refunds/svc.go": "package refunds\n\n// @inject\nfunc NewRefundService() *RefundService { return nil }\n\ntype RefundService struct{}\n",
		"internal/services/orders/testdata/x.go":  "package x\n\n// @inject\nfunc NewX() *X { return nil }\n\ntype X struct{}\n",
		"internal/modules/access/admin/tool.go":   "package admin\n\n// @inject\nfunc NewTool() *Tool { return nil }\n\ntype Tool struct{}\n",
		"internal/modules/access/doc.go":          "package access\n",
		"internal/worker/handlers/mail/h.go":      "package mail\n\n// @inject\nfunc NewMailHandler() *MailHandler { return nil }\n\ntype MailHandler struct{}\n",
	})
	data, err := digen.Scan(root)
	require.NoError(t, err)
	var services []string
	for _, tg := range data.Services {
		services = append(services, tg.FieldName+" "+tg.FieldType)
	}
	assert.Equal(t, []string{
		"RootService *services.RootService",
		"OrderService *services_orders.OrderService",
		"RefundService *services_orders_refunds.RefundService",
	}, services)
	require.Len(t, data.Modules, 1)
	require.Len(t, data.Modules[0].Targets, 1)
	assert.Equal(t, "*access_admin.Tool", data.Modules[0].Targets[0].FieldType)
	require.Len(t, data.WorkerHandlers, 1)
	assert.Equal(t, "*worker_handlers_mail.MailHandler", data.WorkerHandlers[0].FieldType)

	containerSrc, _, err := digen.Render(data)
	require.NoError(t, err)
	src := string(containerSrc)
	for _, imp := range []string{
		`services_orders "example.com/demo/internal/services/orders"`,
		`services_orders_refunds "example.com/demo/internal/services/orders/refunds"`,
		`access_admin "example.com/demo/internal/modules/access/admin"`,
		`worker_handlers_mail "example.com/demo/internal/worker/handlers/mail"`,
	} {
		assert.Contains(t, src, imp)
	}
	assert.NotContains(t, src, "testdata")
}

// The directive's spellings: "// @inject", "//@inject" and the swag fmt one ("//<tab>@inject")
// mark a constructor; a block comment, a trailing word or a longer word do not.
func TestDigen_InjectSpellings(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod": "module example.com/demo\n",
		"internal/services/a.go": "package services\n\n" +
			"// @inject\nfunc NewA() *A { return nil }\n\n" +
			"//@inject\nfunc NewB() *B { return nil }\n\n" +
			"//\t@inject\nfunc NewC() *C { return nil }\n\n" +
			"/* @inject */\nfunc NewD() *D { return nil }\n\n" +
			"// @inject x\nfunc NewE() *E { return nil }\n\n" +
			"// @injector\nfunc NewF() *F { return nil }\n\n" +
			"type (\n\tA struct{}\n\tB struct{}\n\tC struct{}\n\tD struct{}\n\tE struct{}\n\tF struct{}\n)\n",
	})
	data, err := digen.Scan(root)
	require.NoError(t, err)
	var funcs []string
	for _, tg := range data.Services {
		funcs = append(funcs, tg.Func)
	}
	assert.Equal(t, []string{"NewA", "NewB", "NewC"}, funcs)
}
