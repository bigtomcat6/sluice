// Command sluice is the Sluice core entry point. It only forwards the
// process arguments to the app CLI and installs signal-aware cancellation; all
// behaviour lives in internal/app.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"sluice/internal/app"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(app.Run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}
