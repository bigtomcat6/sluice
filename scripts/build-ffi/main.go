// Command build-ffi builds the sluice-ffi Rust static library for one target.
// It is the one entry used by the Core build scripts and CI.
//
// Usage:
//
//	go run ./scripts/build-ffi --target darwin/arm64
//	go run ./scripts/build-ffi --target linux/amd64 --features alloc-counter
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"sluice/scripts/rustlib"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "build-ffi: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	targetText := flag.String("target", "", "Go target: darwin/arm64, darwin/amd64, linux/amd64 or windows/amd64")
	repoFlag := flag.String("repo", "", "repository root (default: discover from the working directory)")
	cargoFlag := flag.String("cargo", "", "pinned cargo binary (default: cargo on PATH)")
	rustcFlag := flag.String("rustc", "", "pinned rustc binary (default: rustc on PATH)")
	features := flag.String("features", "", "Cargo features (tests may use alloc-counter)")
	allowUnpinned := flag.Bool("allow-unpinned-rust", false, "accept a development toolchain instead of the release pin (never used by CI/release)")
	flag.Parse()

	target, err := rustlib.ParseTarget(*targetText)
	if err != nil {
		return err
	}
	repoRoot := *repoFlag
	if repoRoot == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		repoRoot, err = findRepoRoot(cwd)
		if err != nil {
			return err
		}
	}
	path, err := rustlib.Build(rustlib.Options{
		RepoRoot:      repoRoot,
		Target:        target,
		Cargo:         *cargoFlag,
		Rustc:         *rustcFlag,
		Features:      *features,
		AllowUnpinned: *allowUnpinned,
		Stdout:        os.Stdout,
		Stderr:        os.Stderr,
	})
	if err != nil {
		return err
	}
	fmt.Println(path)
	return nil
}

func findRepoRoot(start string) (string, error) {
	dir := start
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no go.mod found above %s", start)
		}
		dir = parent
	}
}
