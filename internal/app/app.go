// Package app starts the process in one run mode, or (local development only) several serving modes
// in one process under one supervisor. The process validates the configuration and every selected
// mode first, then opens the database (refusing a session that is not UTC), builds the optional
// infrastructure of the modules that are present and the container once, and runs until its context
// ends. Optional modules plug in through their own files here (deps_*.go, *_runner.go),
// registered in init, so removing a module removes its files and nothing else.
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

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

// stopMargin is added to a mode's own graceful timeout to make its stop bound in the supervisor.
const stopMargin = 5 * time.Second

// RunFunc runs a mode until ctx ends; it calls ready once the mode serves (addr: the HTTP address or
// empty).
type RunFunc func(ctx context.Context, a *App, ready func(addr string)) error

// Options are test seams; production passes the zero value.
type Options struct {
	// HTTPAddr replaces ":"+PORT (tests listen on "127.0.0.1:0").
	HTTPAddr string
	// OnReady is called once per mode when it serves (the HTTP listener is open, the worker or
	// scheduler started, the bot polling); addr is the HTTP address or empty.
	OnReady func(mode Mode, addr string)
	// RunnersForTests replaces the run of the listed modes (fake runners under the real supervisor).
	RunnersForTests map[Mode]RunFunc
	// StopBoundForTests replaces every mode's stop bound (a short bound for the overrun test).
	StopBoundForTests time.Duration
}

// App is one running process: one configuration, one database pool, one container, and the modes it
// runs.
type App struct {
	// Modes are the modes this process runs, in start order.
	Modes []Mode
	// Skipped are the modes -mode all left out because their own check refused.
	Skipped   []SkippedMode
	Config    *config.Config
	DB        *bun.DB
	Container *container.Container
	opts      Options
	closers   []func() error
}

// runner runs a mode until ctx ends.
type runner struct {
	run RunFunc
	// check refuses the mode before anything is opened (a missing setting).
	check func(cfg *config.Config) error
	// dbOnly: the mode needs only PostgreSQL (a one-shot command): no optional infrastructure and no
	// container are built, and App.Container stays nil.
	dbOnly bool
	// stopRank orders the shutdown of several modes: lower stops first (http 1: no new request enqueues
	// work; task-worker last: it drains). Every serving mode has its own rank.
	stopRank int
	// stopBound bounds the mode's stop once its context ends: its own graceful timeout plus stopMargin.
	stopBound time.Duration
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

// registerMode adds a mode. A serving mode must declare its stop: a rank no other serving mode holds
// and a bound; a mode without them panics at init (the guard test fails at once).
func registerMode(m Mode, r runner) {
	if _, dup := runners[m]; dup {
		panic(fmt.Sprintf("run mode %s registered twice", m))
	}
	if !r.dbOnly {
		if r.stopRank <= 0 || r.stopBound <= 0 {
			panic(fmt.Sprintf("run mode %s: a serving mode declares its stopRank (> 0) and stopBound (> 0)", m))
		}
		for other, o := range runners {
			if !o.dbOnly && o.stopRank == r.stopRank {
				panic(fmt.Sprintf("run modes %s and %s have the same stopRank %d", other, m, r.stopRank))
			}
		}
	}
	runners[m] = r
}

// Modes returns every -mode name: the registered modes and the aliases, sorted.
func Modes() []Mode {
	modes := make([]Mode, 0, len(runners)+len(aliases))
	for m := range runners {
		modes = append(modes, m)
	}
	for m := range aliases {
		modes = append(modes, m)
	}
	slices.Sort(modes)
	return modes
}

// OneShot reports a mode that is a one-shot command on the database (create-super-admin): it never
// serves, and New builds no container for it.
func (m Mode) OneShot() bool { return runners[m].dbOnly }

// Main is the whole start of cmd/app: load the configuration, then Start.
func Main(ctx context.Context, value string) error {
	return Start(ctx, config.Load(), value, Options{})
}

// Start parses the -mode value, builds the app, runs it until ctx ends and closes it. When a mode did
// not stop within its bound the app is not closed (the database is never closed under a live runner):
// the error says so and the process exits.
func Start(ctx context.Context, cfg *config.Config, value string, opts Options) error {
	sel, err := ParseModes(value)
	if err != nil {
		return err
	}
	a, err := New(ctx, cfg, sel, opts)
	if err != nil {
		return err
	}
	runErr := a.Run(ctx)
	var overrun *StopOverrunError
	if errors.As(runErr, &overrun) {
		log.Printf("close skipped: %s may still run; the process exits", joinModes(overrun.Modes))
		return runErr
	}
	return errors.Join(runErr, a.Close())
}

// New validates cfg and the selection, opens the database (UTC checked), builds the optional
// infrastructure and the container once for every selected mode. Nothing is opened when the
// configuration or a mode is refused. Several modes are refused in a production-like environment
// (servers run one mode per container). Under -mode all a mode whose own check refuses is skipped
// with one log line; a mode named in the value is refused instead.
func New(ctx context.Context, cfg *config.Config, sel Selection, opts Options) (*App, error) {
	if err := sel.validate(); err != nil {
		return nil, err
	}
	if sel.List && config.IsProductionLike(cfg.AppEnv) {
		return nil, fmt.Errorf("-mode %q runs several modes in one process, which is for local development only: "+
			"APP_ENV is production-like (unset or not development / testing). Run one mode per container", sel.Value)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	for _, check := range configChecks {
		if err := check(cfg); err != nil {
			return nil, fmt.Errorf("invalid configuration: %w", err)
		}
	}
	var modes []Mode
	var skipped []SkippedMode
	for _, m := range sel.Modes {
		if check := runners[m].check; check != nil {
			if err := check(cfg); err != nil {
				if !sel.All {
					return nil, err
				}
				log.Printf("all: skipping %s: %v", m, err)
				skipped = append(skipped, SkippedMode{Mode: m, Reason: err.Error()})
				continue
			}
		}
		modes = append(modes, m)
	}
	if len(modes) == 0 {
		reasons := make([]string, len(skipped))
		for i, s := range skipped {
			reasons[i] = string(s.Mode) + ": " + s.Reason
		}
		return nil, fmt.Errorf("-mode %s: no mode can run here (%s)", sel.Value, strings.Join(reasons, "; "))
	}
	cfg.LogStartupWarnings()

	db, err := database.NewPostgresDB(cfg.Database)
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	log.Println("connected to PostgreSQL (session time zone UTC)")
	a := &App{Modes: modes, Skipped: skipped, Config: cfg, DB: db, opts: opts}
	a.addCloser(db.Close)
	if a.oneShot() {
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

func (a *App) oneShot() bool { return len(a.Modes) == 1 && runners[a.Modes[0]].dbOnly }

func (a *App) runOf(m Mode) RunFunc {
	if fake := a.opts.RunnersForTests[m]; fake != nil {
		return fake
	}
	return runners[m].run
}

// Run runs the modes until ctx ends: a one-shot command directly, serving modes (one or several)
// under the supervisor, which stops them in order and joins every one before Run returns.
func (a *App) Run(ctx context.Context) error {
	if a.oneShot() {
		return a.runOf(a.Modes[0])(ctx, a, func(string) {})
	}
	units := make([]Unit, 0, len(a.Modes))
	for _, m := range a.Modes {
		run := a.runOf(m)
		units = append(units, Unit{Mode: m, Run: func(ctx context.Context, ready func(string)) error {
			return run(ctx, a, ready)
		}})
	}
	return supervise(ctx, units, SuperviseOptions{Log: log.Default(), OnReady: a.opts.OnReady, Skipped: a.Skipped}, a.opts.StopBoundForTests)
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
