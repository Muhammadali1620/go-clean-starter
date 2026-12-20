package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"new_project/internal/core/server"
)

// httpShutdownTimeout bounds the graceful shutdown of the HTTP server.
const httpShutdownTimeout = 10 * time.Second

// httpBackground are jobs that run beside the HTTP server (the bot webhook processor).
var httpBackground []func(ctx context.Context, a *App) error

func init() {
	registerMode(ModeHTTP, runner{run: runHTTP, stopRank: 1, stopBound: httpShutdownTimeout + stopMargin})
}

// runHTTP serves the API until ctx ends, then shuts down gracefully.
func runHTTP(ctx context.Context, a *App, ready func(addr string)) error {
	e := server.NewRouter(a.Container, server.ProductionRouterOptions())
	srv := &http.Server{Handler: e}
	server.ConfigureHTTPServer(srv, a.Config.Server.HTTP)

	addr := a.opts.HTTPAddr
	if addr == "" {
		addr = ":" + a.Config.Server.Port
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errs := make(chan error, 1+len(httpBackground))
	go func() { errs <- srv.Serve(ln) }()
	var jobs sync.WaitGroup
	for _, job := range httpBackground {
		jobs.Add(1)
		go func() {
			defer jobs.Done()
			errs <- job(ctx, a)
		}()
	}
	log.Printf("HTTP server listening on %s", ln.Addr())
	ready(ln.Addr().String())

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errs:
		if errors.Is(runErr, http.ErrServerClosed) {
			runErr = nil
		}
	}
	cancel()
	shutdownCtx, stop := context.WithTimeout(context.Background(), httpShutdownTimeout)
	defer stop()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		runErr = errors.Join(runErr, fmt.Errorf("HTTP shutdown: %w", err))
	}
	// The background jobs end before the app closes the database under them (bounded).
	jobsDone := make(chan struct{})
	go func() { jobs.Wait(); close(jobsDone) }()
	select {
	case <-jobsDone:
	case <-shutdownCtx.Done():
		runErr = errors.Join(runErr, errors.New("background jobs did not stop within the shutdown timeout"))
	}
	log.Println("HTTP server stopped")
	return runErr
}
