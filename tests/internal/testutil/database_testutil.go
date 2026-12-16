package testutil

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"new_project/internal/core/config"
	"new_project/internal/core/database"
	"new_project/internal/core/utils"
)

const (
	// testDBPrefix is the only database name prefix the harness ever creates or drops.
	testDBPrefix = "app_test_"
	// maintenanceDB is used for CREATE/DROP DATABASE; the application database is never touched.
	maintenanceDB = "postgres"
	// staleAfter is the age after which the janitor drops a leftover test database regardless of its owner.
	staleAfter = 6 * time.Hour

	sqlStateObjectInUse       = "55006" // source database is being accessed by other users
	sqlStateTooManyConns      = "53300" // too_many_connections
	retryBudget               = 15 * time.Second
	initialRetryBackoff       = 50 * time.Millisecond
	maxRetryBackoff           = time.Second
	harnessStatementTimeout   = time.Minute
	templateBuildTimeout      = 5 * harnessStatementTimeout
	harnessNotInitialisedHint = "testutil.Main was not called: add `func TestMain(m *testing.M) { testutil.Main(m) }` to this package"

	// adminPoolSize is the number of connections to the maintenance database per test process.
	adminPoolSize = 2
	// adminSocketTimeout is the admin connection's socket read/write timeout. It is at least the longest
	// harness context, so the context deadline is always the bound. pgdriver's default 10 s read timeout cut
	// DROP DATABASE while it waited for the immediate checkpoint the server runs for every drop.
	adminSocketTimeout = templateBuildTimeout
	// terminateWait bounds how long pg_terminate_backend waits for a CREATE DATABASE backend to exit.
	terminateWait = 5 * time.Second

	createDatabaseQuery = "CREATE DATABASE ? TEMPLATE ?"
	pgStateActive       = "active" // pg_stat_activity.state of a backend executing a statement
)

var testDBNamePattern = regexp.MustCompile(`^app_test_[a-z0-9_]+$`)

// harness holds the per-process state created by Main.
type harness struct {
	cfg     *config.Config
	adminDB *bun.DB
	devName string // POSTGRES_DB, which must never be created or dropped

	templateOnce sync.Once
	templateName string
	templateErr  error

	cloneMu sync.Mutex
	seq     atomic.Int64
	started int64

	// lanes is this process's share of the machine-wide bound (nil only in harnesses built by self-tests).
	lanes *laneHold

	liveMu sync.Mutex
	live   map[string]liveDB // test databases of this process that are not dropped yet

	// logCleanupTiming makes every clone's cleanup log how long its drop took (APP_TEST_CLEANUP_TIMING=1).
	logCleanupTiming bool
	// logHarnessTiming makes every clone's cleanup log where its harness time went (APP_TEST_HARNESS_TIMING=1).
	logHarnessTiming bool
}

// liveDB is an entry of the per-process registry of live test databases.
type liveDB struct {
	test  string
	since time.Time
}

// dbTiming records where one test database's harness time went (APP_TEST_HARNESS_TIMING=1).
type dbTiming struct {
	templateWait time.Duration // waiting for (or building) the process template
	mutexWait    time.Duration // waiting for the per-process clone mutex
	create       time.Duration // CREATE DATABASE, retries included
	open         time.Duration // opening the pool on the clone
	ready        time.Time     // when the database was handed to the test
}

var (
	harnessMu sync.RWMutex
	current   *harness
)

// TestDB is an isolated, migrated database for a single test. It is dropped on test cleanup.
type TestDB struct {
	// DB is opened with the production constructor database.NewPostgresDB.
	DB *bun.DB
	// Name is the generated app_test_* database name.
	Name string
	// Config is the application config pointing at this database.
	Config *config.Config
	// Queries counts every statement executed through DB, including inside transactions.
	Queries *QueryCounter
}

// Main must be called from TestMain of every package that uses the database harness:
//
//	func TestMain(m *testing.M) { testutil.Main(m) }
//
// It connects to PostgreSQL, removes stale test databases, runs the tests and drops this process's template.
// When PostgreSQL is unreachable it fails the whole package with instructions; it never skips. Options
// (main_options_testutil.go): AtExit.
func Main(m *testing.M, opts ...MainOption) {
	o := applyMainOptions(opts)
	code := runMain(m)
	// The process's upload folder (LoadTestConfig) goes with the process.
	_ = os.RemoveAll(testUploadDir())
	for _, fn := range o.atExit {
		fn()
	}
	os.Exit(code)
}

func runMain(m *testing.M) int {
	// bcrypt at MinCost: hashes still verify, tests stop paying ~50 ms per hash.
	utils.UseFastPasswordHashingForTests()

	// The lane share caps -test.parallel, so the flags are parsed here, before m.Run reads them.
	if !flag.Parsed() {
		flag.Parse()
	}

	h, err := newHarness()
	if err != nil {
		fmt.Fprintf(os.Stderr, "testutil: %v\n", err)
		return 1
	}
	if err := h.takeLanes(); err != nil {
		fmt.Fprintf(os.Stderr, "testutil: %v\n", err)
		if closeErr := h.close(); closeErr != nil {
			fmt.Fprintf(os.Stderr, "testutil: cleanup failed: %v\n", closeErr)
		}
		return 1
	}

	harnessMu.Lock()
	current = h
	harnessMu.Unlock()

	code := m.Run()

	harnessMu.Lock()
	current = nil
	harnessMu.Unlock()

	if leaked := h.liveSummary(); leaked != "" {
		fmt.Fprintf(os.Stderr, "testutil: test databases still alive after the tests: %s\n", leaked)
		if code == 0 {
			code = 1
		}
	}

	if err := h.close(); err != nil {
		fmt.Fprintf(os.Stderr, "testutil: cleanup failed: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	return code
}

func newHarness() (*harness, error) {
	cfg, err := LoadTestConfig()
	if err != nil {
		return nil, err
	}

	allowDev := os.Getenv(envTestAllowDevServer) == "1"
	// The port check runs before any connection: the dev server is never even contacted by default.
	if err := devServerRefusal(cfg.Database.Host, cfg.Database.Port, false, cfg.Database.Name, allowDev); err != nil {
		return nil, err
	}

	adminDB, err := newAdminDB(cfg.Database)
	if err != nil {
		return nil, fmt.Errorf("the test PostgreSQL at %s:%s is not reachable (%v); start it with: %s (or point the "+
			"tests elsewhere with %s / %s)", cfg.Database.Host, cfg.Database.Port, err, startDBHint, envTestDBHost, envTestDBPort)
	}

	h := &harness{
		cfg:              cfg,
		adminDB:          adminDB,
		devName:          cfg.Database.Name,
		started:          time.Now().Unix(),
		live:             map[string]liveDB{},
		logCleanupTiming: cleanupTimingFromEnv(),
		logHarnessTiming: harnessTimingFromEnv(),
	}

	ctx, cancel := context.WithTimeout(context.Background(), harnessStatementTimeout)
	defer cancel()
	holdsAppDB, err := h.holdsDatabase(ctx, cfg.Database.Name)
	if err != nil {
		_ = adminDB.Close()
		return nil, err
	}
	if err := devServerRefusal(cfg.Database.Host, cfg.Database.Port, holdsAppDB, cfg.Database.Name, allowDev); err != nil {
		_ = adminDB.Close()
		return nil, err
	}
	if err := h.cleanStale(ctx, time.Now()); err != nil {
		_ = adminDB.Close()
		return nil, fmt.Errorf("janitor failed: %w", err)
	}

	return h, nil
}

// newAdminDB opens the maintenance-database connection used for CREATE/DROP DATABASE. It mirrors
// database.NewPostgresDB (same DSN, pool lifetimes and SQL logging) except for the socket timeouts, which it
// raises to adminSocketTimeout so the context of each statement is its only bound. Test databases keep the
// production constructor.
func newAdminDB(cfg config.DatabaseConfig) (*bun.DB, error) {
	sqldb := sql.OpenDB(pgdriver.NewConnector(adminConnectorOptions(cfg)...))
	sqldb.SetMaxOpenConns(adminPoolSize)
	sqldb.SetMaxIdleConns(adminPoolSize)
	sqldb.SetConnMaxLifetime(time.Duration(cfg.ConnMaxLifetimeMinutes) * time.Minute)
	sqldb.SetConnMaxIdleTime(time.Duration(cfg.ConnMaxIdleTimeMinutes) * time.Minute)

	db := bun.NewDB(sqldb, pgdialect.New())
	if hook := database.NewSQLLogHook(cfg.SQLLog); hook != nil {
		db.AddQueryHook(hook)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to ping postgres database: %w", err)
	}
	return db, nil
}

// adminConnectorOptions builds the pgdriver options of the admin connection to the maintenance database.
func adminConnectorOptions(cfg config.DatabaseConfig) []pgdriver.Option {
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=%s",
		cfg.User, url.QueryEscape(cfg.Password), cfg.Host, cfg.Port, maintenanceDB, cfg.SSLMode)
	return []pgdriver.Option{
		pgdriver.WithDSN(dsn),
		pgdriver.WithReadTimeout(adminSocketTimeout),
		pgdriver.WithWriteTimeout(adminSocketTimeout),
	}
}

// holdsDatabase reports whether the server has a database called name. The maintenance and template
// databases exist everywhere and identify nothing.
func (h *harness) holdsDatabase(ctx context.Context, name string) (bool, error) {
	switch name {
	case "", maintenanceDB, "template0", "template1":
		return false, nil
	}
	var exists bool
	if err := h.adminDB.NewRaw("SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = ?)", name).
		Scan(ctx, &exists); err != nil {
		return false, fmt.Errorf("failed to inspect the test server: %w", err)
	}
	return exists, nil
}

// takeLanes takes this process's share of the machine-wide lanes and caps -test.parallel at it.
func (h *harness) takeLanes() error {
	cfg, err := laneConfigFromEnv(processPackage())
	if err != nil {
		return err
	}
	hold, err := acquireLanes(h.cfg.Database, cfg)
	if err != nil {
		return err
	}
	h.lanes = hold
	if err := flag.Set(parallelFlag, strconv.Itoa(len(hold.keys))); err != nil {
		return fmt.Errorf("lanes: cannot set -%s: %w", parallelFlag, err)
	}
	if h.logHarnessTiming {
		fmt.Fprintf(os.Stderr, "testutil: harness lanes pkg=%s pid=%d lanes=%d of %d waited_ms=%d\n",
			processPackage(), os.Getpid(), len(hold.keys), cfg.total, hold.waited.Milliseconds())
	}
	// A long wait shortens the time this binary has before cmd/go kills it (-timeout + 1 min from its start);
	// go test shows this line if the package fails.
	if hold.waited >= longLaneWait {
		fmt.Fprintf(os.Stderr, "testutil: lanes: pkg=%s took %d of %d lanes after %s\n",
			processPackage(), len(hold.keys), cfg.total, hold.waited.Round(time.Second))
	}
	return nil
}

// trackLive and untrackLive keep the registry of this process's live test databases.
func (h *harness) trackLive(name, test string) {
	h.liveMu.Lock()
	defer h.liveMu.Unlock()
	h.live[name] = liveDB{test: test, since: time.Now()}
}

func (h *harness) untrackLive(name string) {
	h.liveMu.Lock()
	defer h.liveMu.Unlock()
	delete(h.live, name)
}

// liveSummary lists this process's live test databases with the test that owns each, oldest first.
func (h *harness) liveSummary() string {
	h.liveMu.Lock()
	defer h.liveMu.Unlock()
	names := make([]string, 0, len(h.live))
	for name := range h.live {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool { return h.live[names[i]].since.Before(h.live[names[j]].since) })
	parts := make([]string, 0, len(names))
	for _, name := range names {
		e := h.live[name]
		parts = append(parts, fmt.Sprintf("%s (%s, for %s)", name, e.test, time.Since(e.since).Round(time.Millisecond)))
	}
	return strings.Join(parts, "; ")
}

func (h *harness) close() error {
	var errs []error
	if h.templateName != "" {
		ctx, cancel := context.WithTimeout(context.Background(), harnessStatementTimeout)
		defer cancel()
		if err := h.dropDatabase(ctx, h.templateName); err != nil {
			errs = append(errs, err)
		}
	}
	if err := h.adminDB.Close(); err != nil {
		errs = append(errs, err)
	}
	if h.lanes != nil {
		if err := h.lanes.Release(); err != nil {
			errs = append(errs, fmt.Errorf("lanes: release: %w", err))
		}
	}
	return errors.Join(errs...)
}

func currentHarness(t testing.TB) *harness {
	t.Helper()
	harnessMu.RLock()
	defer harnessMu.RUnlock()
	if current == nil {
		t.Fatal(harnessNotInitialisedHint)
	}
	return current
}

// NewTestDB returns a fresh database cloned from the migrated template (init schema + permissions seed).
// Safe for t.Parallel(). It never waits for other tests: the number of tests running at once is bounded per
// process by its lane share (-test.parallel), taken in Main before any test runs.
func NewTestDB(t testing.TB) *TestDB {
	t.Helper()
	h := currentHarness(t)

	start := time.Now()
	tpl, err := h.template()
	if err != nil {
		t.Fatalf("testutil: failed to build template database: %v", err)
	}
	return h.newDBTimed(t, tpl, time.Since(start))
}

// NewEmptyDB returns a fresh database without any migrations applied (cloned from template0).
func NewEmptyDB(t testing.TB) *TestDB {
	t.Helper()
	return currentHarness(t).newDB(t, "template0")
}

func (h *harness) newDB(t testing.TB, template string) *TestDB {
	t.Helper()
	return h.newDBTimed(t, template, 0)
}

func (h *harness) newDBTimed(t testing.TB, template string, templateWait time.Duration) *TestDB {
	t.Helper()

	timing := dbTiming{templateWait: templateWait}
	name := h.nextCloneName()
	ctx, cancel := context.WithTimeout(context.Background(), harnessStatementTimeout)
	defer cancel()

	if err := h.createDatabaseTimed(ctx, name, template, &timing); err != nil {
		t.Fatalf("testutil: %v (live test databases of this process: %s)", err, h.liveSummary())
	}
	h.trackLive(name, t.Name())

	cfg := *h.cfg
	cfg.Database.Name = name
	openStart := time.Now()
	db, err := openWithRetry(ctx, cfg.Database)
	timing.open = time.Since(openStart)
	if err != nil {
		dropErr := h.dropDatabase(ctx, name)
		if dropErr == nil {
			h.untrackLive(name)
		}
		t.Fatalf("testutil: failed to open %s: %v (drop: %v; live test databases of this process: %s)",
			name, err, dropErr, h.liveSummary())
	}

	counter := NewQueryCounter()
	db.AddQueryHook(counter)
	timing.ready = time.Now()

	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("testutil: failed to close %s: %v", name, err)
		}
		dropCtx, dropCancel := context.WithTimeout(context.Background(), harnessStatementTimeout)
		defer dropCancel()
		start := time.Now()
		err := h.dropDatabase(dropCtx, name)
		logCleanupTiming(t, h.logCleanupTiming, name, time.Since(start))
		logHarnessTiming(t, h.logHarnessTiming, name, timing, start, time.Since(start))
		if err != nil {
			t.Errorf("testutil: %v", err)
			return
		}
		h.untrackLive(name)
	})

	return &TestDB{DB: db, Name: name, Config: &cfg, Queries: counter}
}

// nextCloneName returns a fresh app_test_<pid>_<start>_<seq> name owned by this process.
func (h *harness) nextCloneName() string {
	return fmt.Sprintf("%s%d_%d_%d", testDBPrefix, os.Getpid(), h.started, h.seq.Add(1))
}

// logCleanupTiming logs how long a clone's drop took, including the wait for an admin pool connection.
func logCleanupTiming(t testing.TB, enabled bool, name string, d time.Duration) {
	if enabled {
		t.Logf("testutil: cleanup drop %s took %s", name, d)
	}
}

// logHarnessTiming logs one line per test database with every harness phase in milliseconds: the template
// wait, the clone-mutex wait, CREATE, open, the test's use of the database (ready until its
// cleanup started) and the drop (admin pool wait included).
func logHarnessTiming(t testing.TB, enabled bool, name string, d dbTiming, cleanupStart time.Time, drop time.Duration) {
	if !enabled {
		return
	}
	ms := func(d time.Duration) string {
		return strconv.FormatFloat(float64(d)/float64(time.Millisecond), 'f', 1, 64)
	}
	t.Logf("testutil: harness timing db=%s tpl_ms=%s mutex_ms=%s create_ms=%s open_ms=%s use_ms=%s drop_ms=%s",
		name, ms(d.templateWait), ms(d.mutexWait), ms(d.create), ms(d.open),
		ms(cleanupStart.Sub(d.ready)), ms(drop))
}

// template builds the per-process template database once: empty database + all migrations.
func (h *harness) template() (string, error) {
	h.templateOnce.Do(func() {
		name := fmt.Sprintf("%stpl_%d_%d", testDBPrefix, os.Getpid(), h.started)
		ctx, cancel := context.WithTimeout(context.Background(), templateBuildTimeout)
		defer cancel()

		if err := h.createDatabase(ctx, name, "template0"); err != nil {
			h.templateErr = err
			return
		}
		// Recorded immediately so close() drops it even if migrating fails.
		h.templateName = name

		cfg := h.cfg.Database
		cfg.Name = name
		db, err := openWithRetry(ctx, cfg)
		if err != nil {
			h.templateErr = err
			return
		}
		defer db.Close()

		if _, err := MigrateUp(ctx, db); err != nil {
			h.templateErr = fmt.Errorf("failed to migrate template: %w", err)
			return
		}
	})
	return h.templateName, h.templateErr
}

// assertTestDBName refuses any database name the harness does not own.
func assertTestDBName(name, devName string) error {
	if !strings.HasPrefix(name, testDBPrefix) || !testDBNamePattern.MatchString(name) {
		return fmt.Errorf("refusing to touch database %q: only %s* databases are managed by tests", name, testDBPrefix)
	}
	if name == devName {
		return fmt.Errorf("refusing to touch database %q: it is the application database", name)
	}
	return nil
}

func (h *harness) createDatabase(ctx context.Context, name, template string) error {
	return h.createDatabaseTimed(ctx, name, template, nil)
}

// createDatabaseTimed is createDatabase that records the clone-mutex wait and the CREATE time when timing is
// not nil.
func (h *harness) createDatabaseTimed(ctx context.Context, name, template string, timing *dbTiming) error {
	if err := assertTestDBName(name, h.devName); err != nil {
		return err
	}

	// The clone step is serialised: CREATE DATABASE ... TEMPLATE fails while the template has other sessions.
	mutexStart := time.Now()
	h.cloneMu.Lock()
	defer h.cloneMu.Unlock()
	createStart := time.Now()

	var pid int // backend of the latest attempt; 0 until its CREATE is sent
	err := withRetry(ctx, func() error {
		pid = 0
		return h.createOnce(ctx, name, template, &pid)
	}, sqlStateObjectInUse, sqlStateTooManyConns)
	if timing != nil {
		timing.mutexWait = createStart.Sub(mutexStart)
		timing.create = time.Since(createStart)
	}
	if err != nil {
		terminated, cleanupErr := h.cleanupFailedCreate(name, pid)
		return fmt.Errorf("failed to create database %s from %s: %w (cleanup: terminated=%t, err=%v)",
			name, template, err, terminated, cleanupErr)
	}
	return nil
}

// createOnce sends one CREATE DATABASE on a dedicated connection whose backend pid it records first, so a
// failed create can find the server-side statement again.
func (h *harness) createOnce(ctx context.Context, name, template string, pid *int) error {
	conn, err := h.adminDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	var backend int
	if err := conn.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&backend); err != nil {
		return err
	}
	*pid = backend
	_, err = conn.ExecContext(ctx, createDatabaseQuery, bun.Ident(name), bun.Ident(template))
	return err
}

// cleanupFailedCreate makes sure a CREATE DATABASE that failed on the client leaves nothing behind. The server
// may still be running it (the client gave up at its deadline; the driver sends no cancel) or may have
// committed it (the reply was lost). The backend is terminated only while it still runs exactly this
// statement, then the name is dropped. pid 0 means the statement was never sent.
func (h *harness) cleanupFailedCreate(name string, pid int) (terminated bool, err error) {
	if err := assertTestDBName(name, h.devName); err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), harnessStatementTimeout)
	defer cancel()

	var terminateErr error
	if pid != 0 {
		terminated, terminateErr = h.terminateCreate(ctx, name, pid)
	}
	return terminated, errors.Join(terminateErr, h.dropDatabase(ctx, name))
}

// terminateCreate terminates backend pid only if it is an active session of the maintenance database running
// CREATE DATABASE for name. A pid alone is never enough: it can be recycled by an unrelated session.
func (h *harness) terminateCreate(ctx context.Context, name string, pid int) (bool, error) {
	if err := assertTestDBName(name, h.devName); err != nil {
		return false, err
	}
	prefix := h.adminDB.QueryGen().FormatQuery("CREATE DATABASE ?", bun.Ident(name))

	var results []bool
	err := h.adminDB.NewRaw(`SELECT pg_terminate_backend(pid, ?) FROM pg_stat_activity
		WHERE pid = ? AND datname = ? AND usename = current_user AND state = ? AND query LIKE ? ESCAPE '\'`,
		terminateWait.Milliseconds(), pid, maintenanceDB, pgStateActive, likePrefix(prefix)).Scan(ctx, &results)
	if err != nil {
		return false, fmt.Errorf("failed to terminate backend %d creating %s: %w", pid, name, err)
	}
	if len(results) == 0 {
		return false, nil
	}
	if !results[0] {
		return false, fmt.Errorf("backend %d creating %s did not exit within %s", pid, name, terminateWait)
	}
	return true, nil
}

// likePrefix returns a LIKE pattern (escape character '\') matching strings that start with s.
func likePrefix(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s) + "%"
}

func (h *harness) dropDatabase(ctx context.Context, name string) error {
	if err := assertTestDBName(name, h.devName); err != nil {
		return err
	}
	_, err := h.adminDB.ExecContext(ctx, "DROP DATABASE IF EXISTS ? WITH (FORCE)", bun.Ident(name))
	if err != nil {
		return fmt.Errorf("failed to drop database %s: %w", name, err)
	}
	return nil
}

// cleanStale drops app_test_ databases left behind by crashed or killed test processes.
func (h *harness) cleanStale(ctx context.Context, now time.Time) error {
	var names []string
	if err := h.adminDB.NewRaw("SELECT datname FROM pg_database WHERE datname LIKE ?", `app\_test\_%`).
		Scan(ctx, &names); err != nil {
		return fmt.Errorf("failed to list test databases: %w", err)
	}

	for _, name := range names {
		if !isStaleTestDB(name, now, os.Getpid(), processAlive) {
			continue
		}
		if err := h.dropDatabase(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

// isStaleTestDB decides whether a leftover test database can be dropped. Names encode the owning pid and the
// owner's start time: app_test_<pid>_<unix>_<seq> or app_test_tpl_<pid>_<unix>. A database is stale when its
// owner process is known to be gone, or when it is older than staleAfter.
func isStaleTestDB(name string, now time.Time, selfPID int, alive func(pid int) (bool, bool)) bool {
	if !strings.HasPrefix(name, testDBPrefix) {
		return false
	}
	rest := strings.TrimPrefix(strings.TrimPrefix(name, testDBPrefix), "tpl_")
	parts := strings.Split(rest, "_")
	if len(parts) < 2 {
		return false
	}
	pid, err := strconv.Atoi(parts[0])
	if err != nil {
		return false
	}
	started, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return false
	}

	if now.Sub(time.Unix(started, 0)) > staleAfter {
		return true
	}
	if pid == selfPID {
		return false
	}
	isAlive, known := alive(pid)
	return known && !isAlive
}

func openWithRetry(ctx context.Context, cfg config.DatabaseConfig) (*bun.DB, error) {
	var db *bun.DB
	err := withRetry(ctx, func() error {
		var err error
		db, err = database.NewPostgresDB(cfg)
		return err
	}, sqlStateTooManyConns)
	return db, err
}

// withRetry runs fn, retrying with exponential backoff while it fails with one of the given SQLSTATE codes.
func withRetry(ctx context.Context, fn func() error, retryableStates ...string) error {
	deadline := time.Now().Add(retryBudget)
	backoff := initialRetryBackoff
	for {
		err := fn()
		if err == nil || !hasSQLState(err, retryableStates...) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxRetryBackoff)
	}
}

func hasSQLState(err error, states ...string) bool {
	var pgErr pgdriver.Error
	if !errors.As(err, &pgErr) {
		return false
	}
	code := pgErr.Field('C')
	for _, s := range states {
		if code == s {
			return true
		}
	}
	return false
}
