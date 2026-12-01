package integration

import (
	"context"
	"io"
	"os"

	"sluice/internal/app"
)

// The fixture producer explicitly provisions a private synthetic container.
// Borrow it for exactly the invocation, including the entire foreground join.
func runInPrivacyContainer(ctx context.Context, args []string, stdout, stderr io.Writer, containerPath string) int {
	container, err := os.OpenRoot(containerPath)
	if err != nil {
		return app.ExitUnavailable
	}
	defer container.Close()
	return app.RunWithPrivacyContainer(ctx, args, stdout, stderr, container)
}
