// Package app starts the process in one run mode. Every mode validates the configuration first,
// then opens the database (refusing a session that is not UTC), builds the optional
// infrastructure of the modules that are present, builds the container and runs until its
// context ends. Optional modules plug in through their own files here (deps_*.go, *_runner.go),
// registered in init, so removing a module removes its files and nothing else.
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"

	"github.com/uptrace/bun"

	"new_project/internal/core/config"
	"new_project/internal/core/container"
	"new_project/internal/core/database"
)

// Mode is a run mode (the -mode flag).
type Mode string

// The run modes. Each is available only when its module's runner file is present.
const (
	ModeHTTP       Mode = "http"
	ModeBot        Mode = "bot"
	ModeHybrid     Mode = "hybrid"
	ModeTaskWorker Mode = "task-worker"
	ModeScheduler  Mode = "scheduler"
)

// Options are test seams; production passes the zero value.
type Options struct {
	// HTTPAddr replaces ":"+PORT (tests listen on "127.0.0.1:0").
	HTTPAddr string
	// OnReady is called once the mode is serving (the HTTP listener is open, the worker or
	// scheduler started, the bot polling); addr is the HTTP address or empty.
	OnReady func(mode Mode, addr string)
}

// App is one running process.
type App struct {
	Mode      Mode
	Config    *config.Config
	DB        *bun.DB
	Container *container.Container
	opts      Options
	closers   []func() error
}

// runner runs a mode until ctx ends.
type runner struct {
	run func(ctx context.Context, a *App) error
	// check refuses the mode before anything is opened (a missing setting).
	check func(cfg *config.Config) error
	// dbOnly: the mode needs only PostgreSQL (a one-shot command): no optional infrastructure and no
	// container are built, and App.Container stays nil.
	dbOnly bool
}

var (
	runners = map[Mode]runner{}
	// depsHooks build the optional infrastructure (deps_*.go); a hook may add a closer.
	depsHooks []func(ctx context.Context, a *App, deps *container.Deps) error
	// readyHooks run after the container is built (for example the bot handler registration).
	readyHooks []func(a *App) error
	// configChecks refuse a start whose settings a present module cannot run with (a configuration
	// mistake caught at deploy), in every mode, after Validate and before anything is opened.
	configChecks []func(cfg *config.Config) error
)

func registerMode(m Mode, r runner) { runners[m] = r }

// Modes returns the available run modes, sorted.
func Modes() []Mode {
	modes := make([]Mode, 0, len(runners))
	for m := range runners {
		modes = append(modes, m)
	}
	slices.Sort(modes)
	return modes
}

// OneShot reports a mode that is a one-shot command on the database (create-super-admin): it never
// serves, and New builds no container for it.
func (m Mode) OneShot() bool { return runners[m].dbOnly }

// Main is the whole start of cmd/app: load the configuration, build the app, run it until ctx
// ends, close it.
func Main(ctx context.Context, mode Mode) error {
	a, err := New(ctx, config.Load(), mode, Options{})
	if err != nil {
		return err
	}
	runErr := a.Run(ctx)
	return errors.Join(runErr, a.Close())
}

// New validates cfg, opens the database (UTC checked), builds the optional infrastructure and the
// container. Nothing is opened when the configuration or the mode is refused.
func New(ctx context.Context, cfg *config.Config, mode Mode, opts Options) (*App, error) {
	r, ok := runners[mode]
	if !ok {
		return nil, fmt.Errorf("unknown run mode %q (available: %v)", mode, Modes())
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	for _, check := range configChecks {
		if err := check(cfg); err != nil {
			return nil, fmt.Errorf("invalid configuration: %w", err)
		}
	}
	if r.check != nil {
		if err := r.check(cfg); err != nil {
			return nil, err
		}
	}
	cfg.LogStartupWarnings()

	db, err := database.NewPostgresDB(cfg.Database)
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	log.Println("connected to PostgreSQL (session time zone UTC)")
	a := &App{Mode: mode, Config: cfg, DB: db, opts: opts}
	a.addCloser(db.Close)
	if r.dbOnly {
		return a, nil
	}

	var deps container.Deps
	for _, hook := range depsHooks {
		if err := hook(ctx, a, &deps); err != nil {
			return nil, errors.Join(err, a.Close())
		}
	}
	c, err := container.InitializeContainer(db, cfg, deps)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("container: %w", err), a.Close())
	}
	a.Container = c
	for _, hook := range readyHooks {
		if err := hook(a); err != nil {
			return nil, errors.Join(err, a.Close())
		}
	}
	return a, nil
}

// Run runs the mode until ctx ends.
func (a *App) Run(ctx context.Context) error {
	return runners[a.Mode].run(ctx, a)
}

// addCloser registers a release, run in reverse order by Close.
func (a *App) addCloser(fn func() error) { a.closers = append(a.closers, fn) }

// Close releases everything New opened, last opened first.
func (a *App) Close() error {
	var errs []error
	for i := len(a.closers) - 1; i >= 0; i-- {
		errs = append(errs, a.closers[i]())
	}
	a.closers = nil
	return errors.Join(errs...)
}

func (a *App) ready(addr string) {
	if a.opts.OnReady != nil {
		a.opts.OnReady(a.Mode, addr)
	}
}
