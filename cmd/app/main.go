// Command app is the backend process. -mode chooses what it runs (one mode; locally a list or all);
// see MODULARITY.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	_ "new_project/docs"
	"new_project/internal/app"
)

// @title						NewProject API
// @version					1.0
// @description				The HTTP API. Every time is UTC, written as RFC3339 with Z. Errors use the ErrorResponse body.
// @BasePath					/
// @securityDefinitions.apikey	BearerAuth
// @in							header
// @name						Authorization
// @description				An access token: "Bearer <token>"
// @securityDefinitions.basic	BasicAuth
func main() {
	mode := flag.String("mode", string(app.ModeHTTP), fmt.Sprintf(
		"run mode: one of %s; or, for local development only, a comma list of serving modes (http,task-worker) or %s",
		strings.Join(modeNames(), ", "), app.ModesAll))
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// The first signal starts the ordered stop; the signals go back to their default then, so a second Ctrl-C
	// ends the process at once instead of waiting out the stop bounds.
	context.AfterFunc(ctx, stop)
	err := app.Main(ctx, *mode)
	stop()
	if err != nil {
		log.Fatalf("-mode %s: %v", *mode, err)
	}
}

func modeNames() []string {
	var names []string
	for _, m := range app.Modes() {
		names = append(names, string(m))
	}
	return names
}
