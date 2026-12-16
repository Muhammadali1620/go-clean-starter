package testutil

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"new_project/internal/core/config"
)

// Lanes: the machine-wide bound on running tests.
//
// A lane is a session-level advisory lock (class laneClass, key 1..N) on the test server's maintenance
// database. Every test process that uses Main takes a fixed share of lanes, all or nothing, BEFORE m.Run and
// runs at most that many tests at once (-test.parallel is set to the share). Because a process waits only
// here, while it holds nothing, and a lane holder never waits for another process, no wait can form a cycle.
// The locks belong to one dedicated connection, so a crashed process frees its lanes when its connection dies.
//
// Key 0 is the gate: a waiter holds it while it waits for a whole share, so two waiters never split one.
//
// Waiters go in order: every waiter holds a shared lock on laneQueueKey while it waits, and only the oldest
// of them (its lane connection's backend_start, then pid; the connection opens when the binary starts, the same
// moment cmd/go's kill clock starts) tries the gate and its share. A newer waiter never passes an older one, so
// no waiter starves behind a stream of newcomers; a waiter only waits for the holders and the older waiters.
//
// The wait fails only when the queue makes no progress, or at an absolute cap. Progress is a change seen by
// the waiter in one snapshot of the class: (1) the lanes held by other backends, leaving out every gate holder
// (a gate holder is a waiter whose tryShare takes lanes only for a moment), and (2) the app_test_* databases of
// those holders (a holder that uses the test server creates and drops them as its tests run; a stuck one does
// neither; a holder without databases shows only its take and release). The waiter's own lock attempts never
// count: its own backend is left out. A holder that released and retook the same keys on
// the same connection between two polls would go unseen; no code does that (a share is released only when its
// process ends). The cap exists because the binary's own -test.timeout alarm starts only in m.Run, after this wait;
// cmd/go kills the binary at -timeout + 1 min from its start, wait included. So the cap comes from cmd/go's
// -timeout (goTimeout): scripts/test.sh gives cmd/go a longer one than the binary's alarm, so a package that
// waits behind the long packages still has its whole alarm to run.

const (
	// defaultLaneClass is the first key of every lane lock (pg_locks.classid). Harness self-tests use their
	// own class (APP_TEST_LANES_CLASS) so their helper processes do not compete with the real run.
	defaultLaneClass = 742021
	laneGateKey      = 0
	// laneQueueKey is the queue: every waiter holds a shared lock on it while it waits (never a lane: lanes are
	// 1..N, far below it).
	laneQueueKey = math.MaxInt32
	// laneStallBound: a waiter fails after this long without any lane change (see above) and names the holders.
	laneStallBound = 10 * time.Minute
	// laneCapMargin is what the cap leaves of -test.timeout; laneCapNoTimeout is the cap without a timeout.
	laneCapMargin    = 5 * time.Minute
	laneCapNoTimeout = 25 * time.Minute
	// longLaneWait: a share taken after a wait at least this long is logged on stderr.
	longLaneWait    = time.Minute
	lanePollInitial = 20 * time.Millisecond
	lanePollMax     = 500 * time.Millisecond
	laneStatementTO = harnessStatementTimeout
	parallelFlag    = "test.parallel"
	timeoutFlag     = "test.timeout"
)

// laneConfig is what a process asks for.
type laneConfig struct {
	class   int
	total   int           // N: lanes on the machine
	share   int           // lanes this process takes, all or nothing
	bound   time.Duration // the stall bound: the longest wait without any lane change
	cap     time.Duration // the absolute bound on the whole wait; 0 = none (only internal tests leave it out)
	appName string        // application_name of the lane connection, shown to waiters
}

// laneHold is a held share. Release frees it.
type laneHold struct {
	db     *bun.DB
	conn   bun.Conn
	keys   []int
	waited time.Duration
}

// laneConfigFromEnv derives the lane configuration: N from APP_TEST_LANES (default 2 × CPUs), the share from
// APP_TEST_LANES_SHARE (default GOMAXPROCS), capped by N and by an explicit -test.parallel; the stall bound from
// APP_TEST_LANES_STALL (default 10 min) and the cap from APP_TEST_LANES_CAP (default laneCapFor(goTimeout())).
func laneConfigFromEnv(pkg string) (laneConfig, error) {
	total, err := positiveEnvInt(envTestLanes, 2*runtime.NumCPU())
	if err != nil {
		return laneConfig{}, err
	}
	share, err := positiveEnvInt(envTestLanesShare, runtime.GOMAXPROCS(0))
	if err != nil {
		return laneConfig{}, err
	}
	class, err := positiveEnvInt(envTestLanesClass, defaultLaneClass)
	if err != nil {
		return laneConfig{}, err
	}
	stall, err := positiveEnvDuration(envTestLanesStall, laneStallBound)
	if err != nil {
		return laneConfig{}, err
	}
	capBound, err := positiveEnvDuration(envTestLanesCap, laneCapFor(goTimeout()))
	if err != nil {
		return laneConfig{}, err
	}
	share = min(share, total)
	if p, explicit := explicitParallel(); explicit {
		share = min(share, max(p, 1))
	}
	return laneConfig{
		class:   class,
		total:   total,
		share:   share,
		bound:   stall,
		cap:     capBound,
		appName: fmt.Sprintf("app_test lanes pid=%d pkg=%s", os.Getpid(), pkg),
	}, nil
}

func positiveEnvInt(key string, fallback int) (int, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return n, nil
}

func positiveEnvDuration(key string, fallback time.Duration) (time.Duration, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration (e.g. 90s, 10m)", key)
	}
	return d, nil
}

// laneCapFor is the absolute bound on the lane wait for a -test.timeout: the timeout minus laneCapMargin, at least
// half the timeout, so the package still has time to run before cmd/go kills it at timeout + 1 min; without a
// timeout, laneCapNoTimeout.
func laneCapFor(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return laneCapNoTimeout
	}
	return max(timeout-laneCapMargin, timeout/2)
}

// testTimeout returns this binary's -test.timeout (0 when unknown or off).
func testTimeout() time.Duration {
	f := flag.Lookup(timeoutFlag)
	if f == nil {
		return 0
	}
	g, ok := f.Value.(flag.Getter)
	if !ok {
		return 0
	}
	d, _ := g.Get().(time.Duration)
	return d
}

// goTimeout returns the -timeout of the go command that started this binary: the first -test.timeout=
// argument, which is the one cmd/go forwards (an explicit -args -test.timeout=, which scripts/test.sh appends for
// the binary's own alarm, comes after it and is the value the flag keeps). Without one, -test.timeout.
func goTimeout() time.Duration {
	return goTimeoutFrom(os.Args[1:], testTimeout())
}

// goTimeoutFrom is goTimeout over the given arguments, with fallback when none is a valid -test.timeout=.
func goTimeoutFrom(args []string, fallback time.Duration) time.Duration {
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "-"+timeoutFlag+"="); ok {
			if d, err := time.ParseDuration(v); err == nil {
				return d
			}
			return fallback
		}
	}
	return fallback
}

// explicitParallel returns -test.parallel when it was given on the command line.
func explicitParallel() (int, bool) {
	explicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == parallelFlag {
			explicit = true
		}
	})
	if !explicit {
		return 0, false
	}
	n, err := strconv.Atoi(flag.Lookup(parallelFlag).Value.String())
	if err != nil {
		return 0, false
	}
	return n, true
}

// processPackage names this test process for the lane holders' list: its directory relative to the
// repository root (tests/services, ...), or the binary name.
func processPackage() string {
	if root, err := RepoRoot(); err == nil {
		if wd, err := os.Getwd(); err == nil {
			if rel, err := filepath.Rel(root, wd); err == nil {
				return filepath.ToSlash(rel)
			}
		}
	}
	return filepath.Base(os.Args[0])
}

// acquireLanes takes cfg.share lanes, all or nothing. It waits while the lanes move (see the top of this file),
// at most cfg.bound without any lane change and at most cfg.cap in all. The returned hold keeps one connection
// open until Release.
func acquireLanes(dbCfg config.DatabaseConfig, cfg laneConfig) (*laneHold, error) {
	start := time.Now()
	opts := append(adminConnectorOptions(dbCfg), pgdriver.WithApplicationName(cfg.appName))
	sqldb := sql.OpenDB(pgdriver.NewConnector(opts...))
	sqldb.SetMaxOpenConns(1)
	db := bun.NewDB(sqldb, pgdialect.New())

	ctx, cancel := context.WithTimeout(context.Background(), laneStatementTO)
	conn, err := db.Conn(ctx)
	cancel()
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("lanes: cannot open the lane connection: %w", err)
	}
	hold := &laneHold{db: db, conn: conn}

	keys, err := hold.takeShare(cfg, start)
	if err != nil {
		holders := hold.holders(cfg.class)
		_ = hold.Release()
		return nil, fmt.Errorf("%w; holders: %s", err, holders)
	}
	hold.keys = keys
	hold.waited = time.Since(start)
	return hold, nil
}

// laneWatch tracks a waiter's view of the queue: when it started and when it last saw a lane change.
type laneWatch struct {
	cfg        laneConfig
	start      time.Time
	lastChange time.Time
	last       laneSnapshot
}

// laneSnapshot is what a waiter compares between polls (see the top of this file).
type laneSnapshot struct {
	lanes string // "key:pid,..." of other backends' lanes, gate holders left out
	dbs   string // md5 of those holders' app_test_* database names
}

// laneDeadline tells which bound ended a wait.
type laneDeadline int

const (
	laneNoDeadline laneDeadline = iota
	laneStalled
	laneCapped
)

// due reports which bound has passed, and how long until the nearer one.
func (w *laneWatch) due(now time.Time) (laneDeadline, time.Duration) {
	stallAt := w.lastChange.Add(w.cfg.bound)
	if !now.Before(stallAt) {
		return laneStalled, 0
	}
	next := stallAt.Sub(now)
	if w.cfg.cap > 0 {
		capAt := w.start.Add(w.cfg.cap)
		if !now.Before(capAt) {
			return laneCapped, 0
		}
		next = min(next, capAt.Sub(now))
	}
	return laneNoDeadline, next
}

// observe takes a snapshot and moves lastChange when it differs from the previous one.
func (w *laneWatch) observe(l *laneHold) error {
	snap, err := l.snapshot(w.cfg.class)
	if err != nil {
		return err
	}
	if snap != w.last {
		w.last = snap
		w.lastChange = time.Now()
	}
	return nil
}

// failure is the error of a wait that hit a bound, before the holders are appended.
func (w *laneWatch) failure(phase string, d laneDeadline) error {
	waited := time.Since(w.start).Round(time.Millisecond)
	capText := "none"
	if w.cfg.cap > 0 {
		capText = w.cfg.cap.String()
	}
	what := fmt.Sprintf("no %d free lanes of %d", w.cfg.share, w.cfg.total)
	detail := ""
	if phase == "gate" {
		what = "no gate"
		detail = fmt.Sprintf("share %d of %d lanes, ", w.cfg.share, w.cfg.total)
	}
	if d == laneCapped {
		last := "no lane change since the wait began"
		if w.lastChange.After(w.start) {
			last = fmt.Sprintf("last lane change %s ago", time.Since(w.lastChange).Round(time.Millisecond))
		}
		return fmt.Errorf("lanes: %s within the cap %s (%s%s)", what, capText, detail, last)
	}
	return fmt.Errorf("lanes: %s within %s without a lane change (%swaited %s in all, cap %s)", what, w.cfg.bound, detail,
		waited, capText)
}

func (l *laneHold) takeShare(cfg laneConfig, start time.Time) ([]int, error) {
	if err := l.joinQueue(cfg.class); err != nil {
		return nil, err
	}
	w := &laneWatch{cfg: cfg, start: start}
	if err := w.observe(l); err != nil {
		return nil, err
	}
	w.lastChange = start // the first snapshot is the baseline, not a change
	poll := lanePollInitial
	// wait observes the queue after a failed try and sleeps; an error means a bound has passed (or SQL failed).
	wait := func(phase string) error {
		if err := w.observe(l); err != nil {
			return err
		}
		d, next := w.due(time.Now())
		if d != laneNoDeadline {
			return w.failure(phase, d)
		}
		time.Sleep(min(poll, next))
		poll = min(poll*2, lanePollMax)
		return nil
	}

	for {
		head, err := l.queueHead(cfg.class)
		if err != nil {
			return nil, err
		}
		if head {
			ok, err := l.tryLock(cfg.class, laneGateKey)
			if err != nil {
				return nil, err
			}
			if ok {
				break
			}
		}
		if err := wait("gate"); err != nil {
			return nil, err
		}
	}

	poll = lanePollInitial
	for {
		keys, err := l.tryShare(cfg)
		if err != nil {
			return nil, err
		}
		if keys != nil {
			if _, err := l.unlock(cfg.class, laneGateKey); err != nil {
				return nil, err
			}
			if err := l.leaveQueue(cfg.class); err != nil {
				return nil, err
			}
			return keys, nil
		}
		if err := wait("share"); err != nil {
			return nil, err
		}
	}
}

// joinQueue puts this waiter in the class's queue: a shared lock on laneQueueKey, which no one ever takes
// exclusively, so it is granted at once. leaveQueue takes it out once the share is held; a crash drops it with the
// connection.
func (l *laneHold) joinQueue(class int) error {
	ctx, cancel := context.WithTimeout(context.Background(), laneStatementTO)
	defer cancel()
	var ok bool
	if err := l.conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock_shared(?, ?)", class, laneQueueKey).
		Scan(&ok); err != nil {
		return fmt.Errorf("lanes: join the queue of class %d: %w", class, err)
	}
	if !ok {
		return fmt.Errorf("lanes: the queue of class %d is locked exclusively", class)
	}
	return nil
}

func (l *laneHold) leaveQueue(class int) error {
	ctx, cancel := context.WithTimeout(context.Background(), laneStatementTO)
	defer cancel()
	var ok bool
	if err := l.conn.QueryRowContext(ctx, "SELECT pg_advisory_unlock_shared(?, ?)", class, laneQueueKey).
		Scan(&ok); err != nil {
		return fmt.Errorf("lanes: leave the queue of class %d: %w", class, err)
	}
	return nil
}

// queueHead reports whether no other waiter of the class is older than this one: an older waiter is a backend
// in the queue whose lane connection started earlier (ties by pid).
func (l *laneHold) queueHead(class int) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), laneStatementTO)
	defer cancel()
	var head bool
	if err := l.conn.QueryRowContext(ctx, `SELECT NOT EXISTS (
			SELECT 1 FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
			WHERE l.locktype = 'advisory' AND l.classid = ?::oid AND l.objid = ?::oid AND l.objsubid = 2
				AND l.granted AND l.pid <> pg_backend_pid()
				AND (a.backend_start, a.pid) <
					(SELECT s.backend_start, s.pid FROM pg_stat_activity s WHERE s.pid = pg_backend_pid()))`,
		class, laneQueueKey).Scan(&head); err != nil {
		return false, fmt.Errorf("lanes: queue of class %d: %w", class, err)
	}
	return head, nil
}

// laneSnapshotSQL reads both parts of a waiter's snapshot in one statement. Database names are
// app_test_<pid>_<start>_<seq> and app_test_tpl_<pid>_<start>; their pid is the holder's process id, which the lane
// connection carries in its application_name ("app_test lanes pid=<pid> pkg=..."). It contains no "?" (bun
// placeholders) apart from the class. 2147483647 is laneQueueKey: a waiter in the queue holds no lane.
const laneSnapshotSQL = `WITH held AS (
		SELECT l.pid, l.objid::int AS key FROM pg_locks l
		WHERE l.locktype = 'advisory' AND l.classid = ?::oid AND l.objsubid = 2 AND l.granted
			AND l.pid <> pg_backend_pid()
	), lanes AS (
		SELECT pid, key FROM held WHERE key <> 0 AND key <> 2147483647 AND pid NOT IN (SELECT pid FROM held WHERE key = 0)
	), owners AS (
		SELECT substring(a.application_name from 'pid=([0-9]+)') AS ospid FROM pg_stat_activity a
		WHERE a.pid IN (SELECT pid FROM lanes)
	)
	SELECT
		coalesce((SELECT string_agg(key || ':' || pid, ',' ORDER BY key, pid) FROM lanes), ''),
		coalesce((SELECT md5(string_agg(d.datname, ',' ORDER BY d.datname)) FROM pg_database d
			WHERE d.datname LIKE 'app\_test\_%'
				AND substring(replace(d.datname, 'app_test_tpl_', 'app_test_') from '^app_test_([0-9]+)_')
					IN (SELECT ospid FROM owners WHERE ospid IS NOT NULL)), '')`

// snapshot reads the waiter's view of the queue (see the top of this file).
func (l *laneHold) snapshot(class int) (laneSnapshot, error) {
	ctx, cancel := context.WithTimeout(context.Background(), laneStatementTO)
	defer cancel()
	var s laneSnapshot
	if err := l.conn.QueryRowContext(ctx, laneSnapshotSQL, class).Scan(&s.lanes, &s.dbs); err != nil {
		return laneSnapshot{}, fmt.Errorf("lanes: snapshot of class %d: %w", class, err)
	}
	return s, nil
}

func (l *laneHold) tryLock(class, key int) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), laneStatementTO)
	defer cancel()
	var ok bool
	if err := l.conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(?, ?)", class, key).Scan(&ok); err != nil {
		return false, fmt.Errorf("lanes: lock %d/%d: %w", class, key, err)
	}
	return ok, nil
}

func (l *laneHold) unlock(class, key int) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), laneStatementTO)
	defer cancel()
	var ok bool
	if err := l.conn.QueryRowContext(ctx, "SELECT pg_advisory_unlock(?, ?)", class, key).Scan(&ok); err != nil {
		return false, fmt.Errorf("lanes: unlock %d/%d: %w", class, key, err)
	}
	return ok, nil
}

// tryShare locks free lanes one by one until it has the share; with fewer it gives them back and returns nil.
func (l *laneHold) tryShare(cfg laneConfig) ([]int, error) {
	var keys []int
	for k := 1; k <= cfg.total && len(keys) < cfg.share; k++ {
		ok, err := l.tryLock(cfg.class, k)
		if err != nil {
			return nil, err
		}
		if ok {
			keys = append(keys, k)
		}
	}
	if len(keys) == cfg.share {
		return keys, nil
	}
	for _, k := range keys {
		if _, err := l.unlock(cfg.class, k); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// holders lists who else holds the gate and the lanes of class, and who else waits in its queue (for a waiter's
// failure).
func (l *laneHold) holders(class int) string {
	ctx, cancel := context.WithTimeout(context.Background(), laneStatementTO)
	defer cancel()
	rows, err := l.conn.QueryContext(ctx, `SELECT l.objid::int, a.pid, a.application_name, a.backend_start
		FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
		WHERE l.locktype = 'advisory' AND l.classid = ?::oid AND l.objsubid = 2 AND l.granted
			AND l.pid <> pg_backend_pid()
		ORDER BY l.objid`, class)
	if err != nil {
		return fmt.Sprintf("(cannot list the holders: %v)", err)
	}
	defer rows.Close()
	var parts []string
	for rows.Next() {
		var key, pid int
		var app string
		var since time.Time
		if err := rows.Scan(&key, &pid, &app, &since); err != nil {
			return fmt.Sprintf("(cannot list the holders: %v)", err)
		}
		what := "lane " + strconv.Itoa(key)
		switch key {
		case laneGateKey:
			what = "gate"
		case laneQueueKey:
			what = "waiter"
		}
		parts = append(parts, fmt.Sprintf("%s: pid %d (%s) connected since %s", what, pid, app,
			since.Format(time.RFC3339)))
	}
	if err := rows.Err(); err != nil {
		return fmt.Sprintf("(cannot list the holders: %v)", err)
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, "; ")
}

// Release frees every lane of this process (closing the connection would too).
func (l *laneHold) Release() error {
	ctx, cancel := context.WithTimeout(context.Background(), laneStatementTO)
	defer cancel()
	_, unlockErr := l.conn.ExecContext(ctx, "SELECT pg_advisory_unlock_all()")
	return errors.Join(unlockErr, l.conn.Close(), l.db.Close())
}
