// Package section is the concurrent-section harness (CONTRIBUTING.md "Tests", the goroutine
// rule): a goroutine that test code starts never calls require.*, t.FailNow, t.Fatal* or t.Skip* on the
// test's t. It gets a T instead: every failure is recorded, a FailNow / Fatal / Skip ends only the
// goroutine that called it (after recording), and the test goroutine reports what was recorded
// once every goroutine has ended. Nothing acts after the test ended.
package section

import (
	"fmt"
	"runtime"
	"sync"
	"testing"
)

// T is the testing.TB of a concurrent section's goroutines. Every other method (Helper, Logf, Name,
// TempDir, Cleanup) is the test's own, which is safe while the test runs.
type T struct {
	testing.TB
	mu       sync.Mutex
	msgs     []string
	reported int // how many of msgs were handed to the test
}

// New returns a section T over the test's tb.
func New(tb testing.TB) *T { return &T{TB: tb} }

func (s *T) add(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, msg)
}

func (s *T) Errorf(format string, args ...any) { s.add(fmt.Sprintf(format, args...)) }
func (s *T) Error(args ...any)                 { s.add(fmt.Sprint(args...)) }
func (s *T) Fail()                             { s.add("Fail") }
func (s *T) FailNow()                          { s.add("FailNow"); runtime.Goexit() }
func (s *T) Fatal(args ...any)                 { s.add(fmt.Sprint(args...)); runtime.Goexit() }
func (s *T) Fatalf(format string, args ...any) {
	s.add(fmt.Sprintf(format, args...))
	runtime.Goexit()
}
func (s *T) Skip(args ...any) {
	s.add("Skip in a concurrent section: " + fmt.Sprint(args...))
	runtime.Goexit()
}
func (s *T) Skipf(format string, args ...any) {
	s.add("Skip in a concurrent section: " + fmt.Sprintf(format, args...))
	runtime.Goexit()
}
func (s *T) SkipNow() { s.add("SkipNow in a concurrent section"); runtime.Goexit() }

func (s *T) Failed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.msgs) > 0 || s.TB.Failed()
}

// Report hands the recorded failures to the test (on the test goroutine) and stops it if any.
func (s *T) Report(t testing.TB) {
	t.Helper()
	if s.Flush(t) {
		t.FailNow()
	}
}

// Flush hands the failures recorded since its last call to the test (on the test goroutine; also
// from a t.Cleanup), so a failure recorded after an earlier report is never lost, and reports
// whether there were any new ones.
func (s *T) Flush(t testing.TB) bool {
	t.Helper()
	s.mu.Lock()
	fresh := append([]string(nil), s.msgs[s.reported:]...)
	s.reported = len(s.msgs)
	s.mu.Unlock()
	for _, m := range fresh {
		t.Errorf("in a goroutine of the test: %s", m)
	}
	return len(fresh) > 0
}

// Background starts fns on goroutines that run beside the test goroutine (not a barrier section):
// they report to the returned T, never to t. stop (idempotent) closes the channel the fns watch and
// waits for them; a t.Cleanup also calls it and reports, so no goroutine acts after the test ended
// even when the test failed first.
func Background(t testing.TB, fns ...func(rt testing.TB, stop <-chan struct{})) (rt *T, stop func()) {
	rt = New(t)
	quit := make(chan struct{})
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Add(1)
		go func() { // ends when fn returns (fn watches quit)
			defer wg.Done()
			fn(rt, quit)
		}()
	}
	stop = sync.OnceFunc(func() { close(quit); wg.Wait() })
	t.Cleanup(func() { stop(); rt.Flush(t) })
	return rt, stop
}

// RunAtOnce runs fns on goroutines at once (a barrier start) and waits for every one of them, also
// one that ended with runtime.Goexit.
func RunAtOnce(fns []func()) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, fn := range fns {
		wg.Add(1)
		go func() { // waited for below
			defer wg.Done()
			<-start
			fn()
		}()
	}
	close(start)
	wg.Wait()
}

// Run runs fns at once (a barrier start), each with its own view of a fresh T over t, waits for
// them and reports their failures on the test goroutine (called there only).
func Run(t testing.TB, fns ...func(rt testing.TB)) {
	t.Helper()
	sec := New(t)
	wrapped := make([]func(), len(fns))
	for i, fn := range fns {
		wrapped[i] = func() { fn(sec) }
	}
	RunAtOnce(wrapped)
	sec.Report(t)
}
