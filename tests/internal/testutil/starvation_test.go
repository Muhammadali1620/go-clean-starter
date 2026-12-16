package testutil_test

import (
	"flag"
	"strconv"
	"sync"
	"testing"
	"time"

	"new_project/tests/internal/testutil"
)

// The starvation reproductions. A harness that makes a test wait for a database while that test (or a
// parent it waits for) already holds one can deadlock: every holder waits for the next database, so nobody
// releases one. These tests build exactly those shapes, sized to fill a bound of 6 databases per process,
// and must finish.
//
// The two barrier shapes are sequential top-level tests, the stated exception to "use t.Parallel()". A
// test waiting at a barrier keeps its -test.parallel slot, and the slots (the process's lane share, 6 on a
// 6-CPU machine) are shared by every running parallel test of the package. When both shapes ran in parallel
// they needed 3 + 6 = 9 slots at once: whenever the runner granted the slots interleaved (for example test2
// and parent1..5 at their barriers, test0, test1 and parent0 waiting for a slot), each barrier waited for a
// test that could not start until the bound failed it. A sequential top-level test runs before the parallel
// ones are released, so its subtests have every slot (n <= -test.parallel by runningParallel), and the only
// waits left inside a barrier are the harness's own (NewTestDB), which is what these tests prove.

// barrierBound bounds how long the tests of one shape wait for each other at a barrier. It catches a hang,
// far above the measured cost; it does not cover several clones each near the harness's one-minute
// statement deadline.
const barrierBound = 90 * time.Second

// runningParallel returns how many parallel tests this process runs at once (-test.parallel), capped at
// max, so a barrier never waits for a test the runner will not start.
func runningParallel(t *testing.T, max int) int {
	t.Helper()
	f := flag.Lookup("test.parallel")
	if f == nil {
		t.Fatal("test.parallel flag not found")
	}
	n, err := strconv.Atoi(f.Value.String())
	if err != nil {
		t.Fatalf("test.parallel = %q: %v", f.Value.String(), err)
	}
	return min(n, max)
}

// barrier is a reusable rendezvous of n tests with a bound.
type barrier struct {
	n       int
	mu      sync.Mutex
	arrived int
	done    chan struct{}
}

func newBarrier(n int) *barrier { return &barrier{n: n, done: make(chan struct{})} }

func (b *barrier) wait(t *testing.T, what string) {
	t.Helper()
	b.mu.Lock()
	b.arrived++
	if b.arrived == b.n {
		close(b.done)
	}
	b.mu.Unlock()
	start := time.Now()
	select {
	case <-b.done:
		t.Logf("barrier %q: waited %s", what, time.Since(start))
	case <-time.After(barrierBound):
		b.mu.Lock()
		arrived := b.arrived
		b.mu.Unlock()
		t.Fatalf("starvation: only %d of %d tests reached %q within %s", arrived, b.n, what, barrierBound)
	}
}

// TestStarvation_OneTestSeveralDatabases: the shape that starved an earlier run. Three tests each take three
// databases one after another and keep them; after the second they wait for each other, so together they
// hold six databases while each asks for its third. Sequential on purpose (see the top of this file).
func TestStarvation_OneTestSeveralDatabases(t *testing.T) {
	n := runningParallel(t, 3)
	second := newBarrier(n)
	third := newBarrier(n)
	t.Run("group", func(t *testing.T) {
		for i := range n {
			t.Run("test"+strconv.Itoa(i), func(t *testing.T) {
				t.Parallel()
				testutil.NewTestDB(t)
				testutil.NewTestDB(t)
				second.wait(t, "their second database")
				testutil.NewTestDB(t)
				third.wait(t, "their third database")
			})
		}
	})
}

// TestStarvation_ParentHoldsSlotWhileParallelSubtestsWait: a suspected shape (not used by
// any test today). Six parents each hold a database and then run a parallel subtest that takes its own.
// Sequential on purpose (see the top of this file).
func TestStarvation_ParentHoldsSlotWhileParallelSubtestsWait(t *testing.T) {
	n := runningParallel(t, 6)
	parents := newBarrier(n)
	children := newBarrier(n)
	t.Run("group", func(t *testing.T) {
		for i := range n {
			t.Run("parent"+strconv.Itoa(i), func(t *testing.T) {
				t.Parallel()
				testutil.NewTestDB(t)
				parents.wait(t, "their parent database")
				t.Run("child", func(t *testing.T) {
					t.Parallel()
					testutil.NewTestDB(t)
					children.wait(t, "their child database")
				})
			})
		}
	})
}

// TestManyParentsWithParallelSubtests_AllFinish: many parents, each with its own database and three
// parallel subtests that each take one, all finish (no barrier: any interleaving the runner chooses).
func TestManyParentsWithParallelSubtests_AllFinish(t *testing.T) {
	t.Parallel()
	parents := 3 * runningParallel(t, 1<<10)
	t.Run("group", func(t *testing.T) {
		for i := range parents {
			t.Run("parent"+strconv.Itoa(i), func(t *testing.T) {
				t.Parallel()
				testutil.NewTestDB(t)
				for j := range 3 {
					t.Run("child"+strconv.Itoa(j), func(t *testing.T) {
						t.Parallel()
						testutil.NewTestDB(t)
					})
				}
			})
		}
	})
}
