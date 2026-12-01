// Command testhost runs the production CLI with a private synthetic container.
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
	// The test-instance path resolution resolves existing symlinks, so state
	// paths arrive in their resolved spelling. Open the borrowed container at
	// the same spelling: on macOS /var and /private/var are one directory, and
	// mixing the two names would make the container relation refuse the state.
	home := os.Getenv("HOME")
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		os.Exit(3)
	}
	defer root.Close()
	code := app.RunWithPrivacyContainer(ctx, os.Args[1:], os.Stdout, os.Stderr, root)
	root.Close()
	os.Exit(code)
}
