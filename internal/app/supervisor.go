package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"
)

// Unit is one serving mode under the supervisor.
type Unit struct {
	Mode Mode
	// Run serves until ctx ends and calls ready once it serves (addr: the HTTP address or empty).
	Run func(ctx context.Context, ready func(addr string)) error
	// StopBoundForTests replaces the mode's registered stop bound (a short bound for the overrun test).
	StopBoundForTests time.Duration
}

// SuperviseOptions are the supervisor's outlets.
type SuperviseOptions struct {
	// Log receives the start, stop, ready and overrun lines (nil: log.Default()).
	Log *log.Logger
	// OnReady is called once per mode when it serves.
	OnReady func(mode Mode, addr string)
	// Skipped are the modes -mode all left out; the ready line names them.
	Skipped []SkippedMode
}

// StopOverrunError reports modes that did not stop within their bound: their runners may still run, so
// the app is not closed under them (Start skips Close) and the process exits.
type StopOverrunError struct{ Modes []Mode }

func (e *StopOverrunError) Error() string {
	return fmt.Sprintf("did not stop within the shutdown bound: %s", joinModes(e.Modes))
}

type unitExit struct {
	i   int
	err error
}

// Supervise runs every unit until ctx ends or one unit returns, then stops the others one by one in
// stop order (http first, task-worker last), each within its bound, and returns once every unit is
// joined. A unit that returns before ctx ends (an error, or nil) is a failure that stops the rest; its
// mode is named in the error. A unit that overruns its bound is logged with its mode and reported as a
// *StopOverrunError; the others are still stopped. Every unit gets its own context, detached from ctx's
// cancellation, so the end of ctx (a signal) stops the units in order, never all at once.
func Supervise(ctx context.Context, units []Unit, opts SuperviseOptions) error {
	return supervise(ctx, units, opts, 0)
}

// supervise is Supervise with a stop bound for every unit that sets none (the app's Options seam; 0: the
// registered bounds).
func supervise(ctx context.Context, units []Unit, opts SuperviseOptions, boundForTests time.Duration) error {
	lg := opts.Log
	if lg == nil {
		lg = log.Default()
	}
	if len(units) == 0 {
		return errors.New("no mode to run")
	}
	seen := map[Mode]bool{}
	for _, u := range units {
		if r, ok := runners[u.Mode]; !ok || r.dbOnly {
			return fmt.Errorf("mode %q is not a serving mode", u.Mode)
		}
		if seen[u.Mode] {
			return fmt.Errorf("mode %s is listed twice", u.Mode)
		}
		seen[u.Mode] = true
	}
	byRank := make([]int, len(units))
	for i := range byRank {
		byRank[i] = i
	}
	slices.SortFunc(byRank, func(a, b int) int { return runners[units[a].Mode].stopRank - runners[units[b].Mode].stopRank })

	base := context.WithoutCancel(ctx)
	exits := make(chan unitExit, len(units)) // buffered: a unit that returns late never blocks
	cancels := make([]context.CancelFunc, len(units))
	defer func() {
		for _, cancel := range cancels {
			if cancel != nil {
				cancel()
			}
		}
	}()
	var mu sync.Mutex
	readied := make([]bool, len(units))
	readyCount := 0
	stopping := false                       // set once the stop begins: no ready line after it
	for k := len(byRank) - 1; k >= 0; k-- { // start order: the reverse of the stop order
		i := byRank[k]
		u := units[i]
		uctx, cancel := context.WithCancel(base)
		cancels[i] = cancel
		ready := func(addr string) {
			mu.Lock()
			if readied[i] {
				mu.Unlock()
				return
			}
			readied[i] = true
			readyCount++
			all := readyCount == len(units) && !stopping
			mu.Unlock()
			if opts.OnReady != nil {
				opts.OnReady(u.Mode, addr)
			}
			if all {
				lg.Print(readyLine(units, byRank, opts.Skipped))
			}
		}
		lg.Printf("mode %s: starting", u.Mode)
		go func() { exits <- unitExit{i: i, err: u.Run(uctx, ready)} }()
	}

	done := make([]bool, len(units))
	var errs []error
	record := func(e unitExit) {
		done[e.i] = true
		m := units[e.i].Mode
		if e.err != nil {
			lg.Printf("mode %s: stopped: %v", m, e.err)
			errs = append(errs, fmt.Errorf("mode %s: %w", m, e.err))
		} else {
			lg.Printf("mode %s: stopped", m)
		}
	}
	select {
	case <-ctx.Done():
	case e := <-exits:
		m := units[e.i].Mode
		switch {
		case e.err != nil:
			done[e.i] = true
			lg.Printf("mode %s: stopped: %v", m, e.err)
			errs = append(errs, fmt.Errorf("mode %s stopped: %w", m, e.err))
		case ctx.Err() != nil:
			record(e) // a clean stop racing the end of ctx
		default:
			done[e.i] = true
			lg.Printf("mode %s: stopped on its own", m)
			errs = append(errs, fmt.Errorf("mode %s returned before the process was stopped", m))
		}
	}

	mu.Lock()
	stopping = true
	mu.Unlock()
	var overrun []Mode
	for _, i := range byRank {
		if done[i] {
			continue
		}
		u := units[i]
		bound := runners[u.Mode].stopBound
		switch {
		case u.StopBoundForTests > 0:
			bound = u.StopBoundForTests
		case boundForTests > 0:
			bound = boundForTests
		}
		cancels[i]()
		timer := time.NewTimer(bound)
	wait:
		for !done[i] {
			select {
			case e := <-exits:
				record(e)
			case <-timer.C:
				lg.Printf("shutdown: mode %s did not stop within %s", u.Mode, bound)
				overrun = append(overrun, u.Mode)
				break wait
			}
		}
		timer.Stop()
	}
	if len(overrun) > 0 {
		errs = append(errs, &StopOverrunError{Modes: overrun})
	}
	return errors.Join(errs...)
}

// readyLine is the one line logged when every unit serves: the modes in stop order and the skipped ones.
func readyLine(units []Unit, byRank []int, skipped []SkippedMode) string {
	names := make([]string, len(byRank))
	for k, i := range byRank {
		names[k] = string(units[i].Mode)
	}
	line := "ready: " + strings.Join(names, ", ")
	if len(skipped) > 0 {
		parts := make([]string, len(skipped))
		for k, s := range skipped {
			parts[k] = string(s.Mode) + ": " + s.Reason
		}
		line += " (skipped: " + strings.Join(parts, "; ") + ")"
	}
	return line
}
