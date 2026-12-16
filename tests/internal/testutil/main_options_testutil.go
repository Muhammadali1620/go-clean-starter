package testutil

// Options of Main.

// MainOption adjusts Main.
type MainOption func(*mainOptions)

type mainOptions struct {
	atExit []func()
}

// AtExit runs fn once after the tests and the harness's own cleanup, right before the process exits
// (Main ends in os.Exit, so a deferred call in TestMain never runs). For best-effort cleanup of
// process-level files (for example built helper binaries); fn must not fail the run.
func AtExit(fn func()) MainOption {
	return func(o *mainOptions) { o.atExit = append(o.atExit, fn) }
}

func applyMainOptions(opts []MainOption) mainOptions {
	var o mainOptions
	for _, f := range opts {
		f(&o)
	}
	return o
}
