// Command routerwrapper is the offline strict-loop Core entry point. It supplies
// the explicit synthetic privacy container the harness owns; the router binary
// itself keeps production behavior and receives no test-only flags.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"sluice/internal/app"
)

func main() {
	container, err := os.OpenRoot(os.Getenv("STRICT_LOOP_CONTAINER"))
	if err != nil {
		os.Exit(app.ExitUnavailable)
	}
	defer container.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(app.RunWithPrivacyContainer(ctx, os.Args[1:], os.Stdout, os.Stderr, container))
}
