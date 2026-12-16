package testutil

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
)

// privateLaneClass returns an advisory-lock class no other test process uses, so a self-test never competes
// with the real lanes of the run.
func privateLaneClass() int { return 10_000_000 + rand.IntN(2_000_000_000) }

// A process that cannot get its share within the bound fails and names who holds the lanes.
func TestLanes_WaiterNamesTheHolders(t *testing.T) {
	t.Parallel()
	h := currentHarness(t)
	class := privateLaneClass()

	holder, err := acquireLanes(h.cfg.Database, laneConfig{class: class, total: 2, share: 2, bound: 10 * time.Second,
		appName: "app_test lanes holder-under-test"})
	require.NoError(t, err)
	assert.Equal(t, []int{1, 2}, holder.keys)

	start := time.Now()
	_, err = acquireLanes(h.cfg.Database, laneConfig{class: class, total: 2, share: 1, bound: time.Second,
		appName: "app_test lanes waiter-under-test"})
	require.Error(t, err)
	assert.Less(t, time.Since(start), 10*time.Second, "the wait is bounded")
	assert.ErrorContains(t, err, "no 1 free lanes of 2 within 1s")
	assert.ErrorContains(t, err, "lane 1: pid ")
	assert.ErrorContains(t, err, "lane 2: pid ")
	assert.ErrorContains(t, err, "(app_test lanes holder-under-test)")
	assert.NotContains(t, err.Error(), "waiter-under-test", "the waiter released the gate and holds nothing")

	require.NoError(t, holder.Release())
	again, err := acquireLanes(h.cfg.Database, laneConfig{class: class, total: 2, share: 2, bound: 10 * time.Second,
		appName: "app_test lanes again"})
	require.NoError(t, err, "released lanes are free again")
	require.NoError(t, again.Release())
}

// A waiter takes a whole share or nothing: with 1 of 2 lanes free it keeps none.
func TestLanes_PartialShareIsGivenBack(t *testing.T) {
	t.Parallel()
	h := currentHarness(t)
	class := privateLaneClass()

	holder, err := acquireLanes(h.cfg.Database, laneConfig{class: class, total: 3, share: 1, bound: 10 * time.Second,
		appName: "app_test lanes one"})
	require.NoError(t, err)
	defer func() { require.NoError(t, holder.Release()) }()

	_, err = acquireLanes(h.cfg.Database, laneConfig{class: class, total: 3, share: 3, bound: 500 * time.Millisecond,
		appName: "app_test lanes three"})
	require.Error(t, err)

	// The two free lanes are still free: a share of 2 gets them at once.
	two, err := acquireLanes(h.cfg.Database, laneConfig{class: class, total: 3, share: 2, bound: time.Second,
		appName: "app_test lanes two"})
	require.NoError(t, err)
	assert.Equal(t, []int{2, 3}, two.keys)
	require.NoError(t, two.Release())
}

func TestDevServerRefusal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		port       string
		holdsAppDB bool
		allow      bool
		want       string
	}{
		{"test server", "5445", false, false, ""},
		{"CI server without the application database", "5432", false, false, ""},
		{"dev port", "5443", false, false, "refusing to run tests against the dev server (port 5443)"},
		{"holds the application database", "5440", true, false, `it holds the application database "app_db"`},
		{"dev port allowed", "5443", true, true, ""},
	}
	for _, c := range cases {
		err := devServerRefusal("localhost", c.port, c.holdsAppDB, "app_db", c.allow)
		if c.want == "" {
			assert.NoError(t, err, c.name)
			continue
		}
		assert.ErrorContains(t, err, c.want, c.name)
		assert.ErrorContains(t, err, envTestAllowDevServer+"=1", c.name)
	}
}

// The cap leaves the package time to run before cmd/go kills it at -timeout + 1 min.
func TestLanes_CapForTimeout(t *testing.T) {
	t.Parallel()
	for timeout, want := range map[time.Duration]time.Duration{
		30 * time.Minute: 25 * time.Minute,
		45 * time.Minute: 40 * time.Minute,
		10 * time.Minute: 5 * time.Minute,
		6 * time.Minute:  3 * time.Minute,
		0:                25 * time.Minute,
	} {
		assert.Equal(t, want, laneCapFor(timeout), "timeout %s", timeout)
	}
}

// The cap's timeout is cmd/go's: the first -test.timeout= argument, the one cmd/go forwards; a later one
// (scripts/test.sh's -args -test.timeout=45m) is the binary's own alarm and does not count. Without a valid
// one, the flag's value.
func TestLanes_GoTimeoutFromArgs(t *testing.T) {
	t.Parallel()
	const fallback = 7 * time.Minute
	for _, c := range []struct {
		args []string
		want time.Duration
	}{
		{[]string{"-test.paniconexit0", "-test.timeout=1h30m0s", "-test.count=1", "-test.timeout=30m"}, 90 * time.Minute},
		{[]string{"-test.timeout=30m0s"}, 30 * time.Minute},
		{[]string{"-test.timeout=10m", "-test.timeout=20s"}, 10 * time.Minute},
		{[]string{"-test.count=1"}, fallback},
		{nil, fallback},
		{[]string{"-test.timeout=abc", "-test.timeout=30m"}, fallback},
		{[]string{"-test.timeoutx=5m", "-test.timeout=4m"}, 4 * time.Minute},
	} {
		assert.Equal(t, c.want, goTimeoutFrom(c.args, fallback), "%q", c.args)
	}
	assert.Equal(t, 100*time.Minute, laneCapFor(goTimeoutFrom([]string{"-test.timeout=1h45m0s", "-test.timeout=45m"}, 0)),
		"the gate's cap: a backstop far beyond the longest lane wait")
}

// APP_TEST_LANES_STALL and APP_TEST_LANES_CAP override the bounds; anything but a positive duration is an error
// naming the variable. Not parallel: it sets the process environment.
func TestLanes_StallAndCapEnv(t *testing.T) {
	t.Setenv(envTestLanesStall, "")
	t.Setenv(envTestLanesCap, "")
	cfg, err := laneConfigFromEnv("pkg")
	require.NoError(t, err)
	assert.Equal(t, 10*time.Minute, cfg.bound, "the default stall bound")
	assert.Equal(t, laneCapFor(goTimeout()), cfg.cap, "the default cap comes from cmd/go's -timeout")
	assert.Positive(t, testTimeout(), "go test passes -test.timeout")

	t.Setenv(envTestLanesStall, "90s")
	t.Setenv(envTestLanesCap, "7m")
	cfg, err = laneConfigFromEnv("pkg")
	require.NoError(t, err)
	assert.Equal(t, 90*time.Second, cfg.bound)
	assert.Equal(t, 7*time.Minute, cfg.cap)

	for _, key := range []string{envTestLanesStall, envTestLanesCap} {
		for _, bad := range []string{"abc", "0s", "-1m", "10"} {
			t.Setenv(envTestLanesStall, "90s")
			t.Setenv(envTestLanesCap, "7m")
			t.Setenv(key, bad)
			_, err := laneConfigFromEnv("pkg")
			assert.EqualError(t, err, key+" must be a positive duration (e.g. 90s, 10m)", "%s=%q", key, bad)
		}
	}
}

// backendPid is the server pid of a lane hold's connection.
func backendPid(t *testing.T, l *laneHold) int {
	t.Helper()
	var pid int
	require.NoError(t, l.conn.QueryRowContext(context.Background(), "SELECT pg_backend_pid()").Scan(&pid))
	return pid
}

// The waiter's snapshot leaves out its own backend and every gate holder (a waiter whose tries hold lanes
// only for a moment), and its database part counts only the app_test_* databases of the lane holders it lists.
func TestLanes_SnapshotLeavesOutSelfAndGateHolders(t *testing.T) {
	t.Parallel()
	h := currentHarness(t)
	class := privateLaneClass()
	var released []*laneHold
	take := func(app string) *laneHold {
		l, err := acquireLanes(h.cfg.Database, laneConfig{class: class, total: 4, share: 1, bound: 10 * time.Second,
			appName: app})
		require.NoError(t, err)
		t.Cleanup(func() {
			for _, r := range released {
				if r == l {
					return
				}
			}
			assert.NoError(t, l.Release())
		})
		return l
	}
	NewTestDB(t) // this process owns at least one app_test_* database while the snapshots are taken

	owner := take(fmt.Sprintf("app_test lanes pid=%d pkg=snapshot-owner", os.Getpid())) // lane 1, owns databases
	gate := take("app_test lanes snapshot-gate-holder")                                 // lane 2, then the gate too
	self := take("app_test lanes snapshot-observer")                                    // lane 3, the observer
	none := take("app_test lanes pid=1 pkg=snapshot-no-databases")                      // lane 4, owns no database
	require.Equal(t, []int{1}, owner.keys)
	require.Equal(t, []int{2}, gate.keys)
	require.Equal(t, []int{3}, self.keys)
	require.Equal(t, []int{4}, none.keys)
	ok, err := gate.tryLock(class, laneGateKey)
	require.NoError(t, err)
	require.True(t, ok)

	snap, err := self.snapshot(class)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("1:%d,4:%d", backendPid(t, owner), backendPid(t, none)), snap.lanes,
		"neither the gate holder's lane 2 nor the observer's own lane 3")
	assert.NotEmpty(t, snap.dbs, "the databases of the holder named by this process's pid count")

	require.NoError(t, owner.Release())
	released = append(released, owner)
	snap, err = self.snapshot(class)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("4:%d", backendPid(t, none)), snap.lanes)
	assert.Empty(t, snap.dbs, "this process's databases no longer count: no listed holder owns them")
}

// queueMarker is a lane connection that sits in the class's queue (the shared lock on laneQueueKey) like a
// waiter that started before every later one, without polling. Close leaves the queue.
type queueMarker struct {
	db   *bun.DB
	conn bun.Conn
	pid  int
}

func takeQueueMarker(t *testing.T, h *harness, class int, app string) *queueMarker {
	t.Helper()
	sqldb := sql.OpenDB(pgdriver.NewConnector(append(adminConnectorOptions(h.cfg.Database),
		pgdriver.WithApplicationName(app))...))
	sqldb.SetMaxOpenConns(1)
	db := bun.NewDB(sqldb, pgdialect.New())
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	m := &queueMarker{db: db, conn: conn}
	t.Cleanup(m.Close)
	var ok bool
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT pg_backend_pid(), pg_try_advisory_lock_shared(?, ?)", class,
		testQueueKey).Scan(&m.pid, &ok))
	require.True(t, ok)
	return m
}

func (m *queueMarker) Close() {
	_ = m.conn.Close()
	_ = m.db.Close()
}

// testQueueKey is the queue key of the lane protocol, written out: the snapshot SQL names it as a literal.
const testQueueKey = math.MaxInt32

func TestLanes_QueueKeyIsNoLane(t *testing.T) {
	t.Parallel()
	assert.Equal(t, testQueueKey, laneQueueKey)
	assert.Contains(t, laneSnapshotSQL, "key <> "+strconv.Itoa(laneQueueKey), "a waiter in the queue holds no lane")
}

// FIFO: a waiter never passes an older one. With free lanes and an older waiter in the queue, the newer
// waiter takes nothing; it fails on the stall bound (nothing moves) and names the older waiter. Once the older
// one has left the queue, the same share is taken at once.
func TestLanes_NewerWaiterNeverPassesAnOlderOne(t *testing.T) {
	t.Parallel()
	h := currentHarness(t)
	class := privateLaneClass()
	older := takeQueueMarker(t, h, class, "app_test lanes older-waiter")

	_, err := acquireLanes(h.cfg.Database, laneConfig{class: class, total: 2, share: 1, bound: 2 * time.Second,
		appName: "app_test lanes newer-waiter"})
	require.Error(t, err, "the newer waiter must not take the free lanes while an older one waits")
	assert.ErrorContains(t, err, "lanes: no gate within 2s without a lane change (share 1 of 2 lanes")
	assert.ErrorContains(t, err, fmt.Sprintf("waiter: pid %d (app_test lanes older-waiter)", older.pid))

	older.Close()
	l, err := acquireLanes(h.cfg.Database, laneConfig{class: class, total: 2, share: 1, bound: 10 * time.Second,
		appName: "app_test lanes newer-waiter"})
	require.NoError(t, err, "the older waiter left: the share is free")
	assert.Equal(t, []int{1}, l.keys)
	require.NoError(t, l.Release())
}
