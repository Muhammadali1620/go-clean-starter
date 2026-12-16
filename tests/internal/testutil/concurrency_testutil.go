package testutil

import "sync"

// RunConcurrently starts n goroutines, parks them on a barrier until all of them are running, releases them
// at the same moment and waits for all to finish. errs[i] is the error returned by fn(i).
func RunConcurrently(n int, fn func(i int) error) []error {
	return runConcurrently(n, fn, nil)
}

// runConcurrently is RunConcurrently with a hook called after every goroutine is parked and before release.
func runConcurrently(n int, fn func(i int) error, beforeRelease func()) []error {
	errs := make([]error, n)
	start := make(chan struct{})

	var ready, done sync.WaitGroup
	ready.Add(n)
	done.Add(n)

	for i := 0; i < n; i++ {
		go func(i int) {
			defer done.Done()
			ready.Done()
			<-start
			errs[i] = fn(i)
		}(i)
	}

	ready.Wait()
	if beforeRelease != nil {
		beforeRelease()
	}
	close(start)
	done.Wait()

	return errs
}
