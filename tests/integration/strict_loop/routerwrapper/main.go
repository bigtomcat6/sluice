// Command routerwrapper is the offline strict-loop Core entry point. It supplies
// the explicit synthetic privacy container the harness owns; the router binary
// itself keeps production behavior and receives no test-only flags.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"sluice/internal/app"
)

func main() {
	// os.Exit skips every pending defer, so all cleanup runs in run() before
	// main exits with its code.
	os.Exit(run())
}

func run() (code int) {
	container, err := os.OpenRoot(os.Getenv("STRICT_LOOP_CONTAINER"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "routerwrapper: open privacy container: %v\n", err)
		return app.ExitUnavailable
	}
	defer container.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	args := os.Args[1:]
	ctx, finishEvidence, err := f2bPrepareEvidence(ctx, args, container)
	if err != nil {
		fmt.Fprintf(os.Stderr, "routerwrapper: %v\n", err)
		return app.ExitUnavailable
	}
	defer func() {
		if err := finishEvidence(); err != nil {
			fmt.Fprintf(os.Stderr, "routerwrapper: %v\n", err)
			if code == app.ExitSuccess {
				code = app.ExitUnavailable
			}
		}
	}()
	return app.RunWithPrivacyContainer(ctx, args, os.Stdout, os.Stderr, container)
}
