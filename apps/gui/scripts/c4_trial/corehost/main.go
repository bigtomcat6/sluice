// Command corehost runs the production CLI for one owned native trial. Core only
// admits privacy state inside a durable container, which the real account's
// directory would be; the trial's container is its owned run root instead.
// It is a test fixture and is never included in a release App.
package main

import (
	"context"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"sluice/internal/app"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// trial.py fixes HOME to <run root>/home and the state to <run root>/core/state.
	root, err := os.OpenRoot(filepath.Dir(os.Getenv("HOME")))
	if err != nil {
		os.Exit(3)
	}
	defer root.Close()
	code := app.RunWithPrivacyContainer(ctx, os.Args[1:], os.Stdout, os.Stderr, root)
	root.Close()
	os.Exit(code)
}
