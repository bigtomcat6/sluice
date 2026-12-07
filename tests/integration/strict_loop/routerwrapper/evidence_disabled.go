//go:build !sluice_f2b_rust_response

package main

import (
	"context"
	"os"
)

// f2bPrepareEvidence leaves the ordinary strict-loop wrapper unchanged. The
// Rust response trial and its evidence channel do not exist in this build.
func f2bPrepareEvidence(ctx context.Context, _ []string, _ *os.Root) (context.Context, func() error, error) {
	return ctx, func() error { return nil }, nil
}
