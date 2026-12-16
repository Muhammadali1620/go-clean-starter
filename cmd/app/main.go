// Command app is the backend process. -mode chooses what it runs; see MODULARITY.md.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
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
	mode := flag.String("mode", string(app.ModeHTTP), "run mode: http | bot | hybrid | task-worker | scheduler")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := app.Main(ctx, app.Mode(*mode))
	stop()
	if err != nil {
		log.Fatalf("%s mode: %v", *mode, err)
	}
}
