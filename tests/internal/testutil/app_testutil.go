package testutil

import (
	"testing"

	"new_project/internal/core/config"
	"new_project/internal/core/container"
)

// AppOption adjusts this test's private config copy before the DI container is built (NewTestDB
// hands every test its own *config.Config).
type AppOption func(cfg *config.Config)

// WithAppEnv overrides APP_ENV for this app (production-like behaviour, for example).
func WithAppEnv(env config.AppEnv) AppOption {
	return func(cfg *config.Config) { cfg.AppEnv = env }
}

// WithDevEndpoints sets the ENABLE_DEV_ENDPOINTS opt-in.
func WithDevEndpoints(enabled bool) AppOption {
	return func(cfg *config.Config) { cfg.EnableDevEndpoints = enabled }
}

// WithConfig adjusts any setting of this app's config copy.
func WithConfig(adjust func(cfg *config.Config)) AppOption {
	return func(cfg *config.Config) { adjust(cfg) }
}

// App is the production DI container wired against a test database and fake external boundaries.
type App struct {
	*TestDB

	Container *container.Container
	// fakes holds each optional module's fakes (see the deps_*_testutil.go files and their accessors).
	fakes map[string]any
	// first is the app NewInstance was called on (nil for an app of NewApp): a hook may share that
	// app's fake (one miniredis for two processes).
	first *App
}

// appDepsHooks fill the optional infrastructure of the container with fakes, one hook per module
// (deps_<module>_testutil.go): removing a module removes its hook file and nothing else.
var appDepsHooks []func(t testing.TB, app *App, deps *container.Deps)

// NewApp builds the real wire container (container.InitializeContainer) on a fresh test database.
// Repositories, services and handlers are real; only external boundaries are fakes (Redis is a
// miniredis per app, the task queue a FakeDistributor, push a FakePushSender).
func NewApp(t testing.TB, opts ...AppOption) *App {
	t.Helper()
	tdb := NewTestDB(t)
	for _, opt := range opts {
		opt(tdb.Config)
	}
	app := &App{TestDB: tdb, fakes: map[string]any{}}
	var deps container.Deps
	for _, hook := range appDepsHooks {
		hook(t, app, &deps)
	}
	c, err := container.InitializeContainer(tdb.DB, tdb.Config, deps)
	if err != nil {
		t.Fatalf("testutil: failed to initialise the DI container: %v", err)
	}
	app.Container = c
	return app
}

// NewInstance builds a second container on the same test database and configuration: another
// process of one deployment. Fakes that stand for shared infrastructure are shared (one miniredis);
// the others are new.
func (a *App) NewInstance(t testing.TB) *App {
	t.Helper()
	first := a
	if a.first != nil {
		first = a.first
	}
	inst := &App{TestDB: a.TestDB, fakes: map[string]any{}, first: first}
	var deps container.Deps
	for _, hook := range appDepsHooks {
		hook(t, inst, &deps)
	}
	c, err := container.InitializeContainer(a.DB, a.Config, deps)
	if err != nil {
		t.Fatalf("testutil: failed to initialise the second DI container: %v", err)
	}
	inst.Container = c
	return inst
}
