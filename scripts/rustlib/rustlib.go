// Package rustlib builds and locates the sluice-ffi Rust static library for one
// Go target. Both the default Core build and CI call it so the pinned Rust
// toolchain and output path have one definition.
package rustlib

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// PinnedVersion is the release Rust version from scripts/release/toolchains.json.
const PinnedVersion = "1.94.0"

// LibraryName is the archive name on every supported target.
const LibraryName = "libsluice_ffi.a"

// Target is one Go OS/architecture pair.
type Target struct {
	OS   string
	Arch string
}

// ParseTarget accepts the supported Core tuples.
func ParseTarget(text string) (Target, error) {
	switch text {
	case "darwin/arm64":
		return Target{OS: "darwin", Arch: "arm64"}, nil
	case "darwin/amd64":
		return Target{OS: "darwin", Arch: "amd64"}, nil
	case "linux/amd64":
		return Target{OS: "linux", Arch: "amd64"}, nil
	case "windows/amd64":
		return Target{OS: "windows", Arch: "amd64"}, nil
	default:
		return Target{}, fmt.Errorf("rust static library: unsupported target %q", text)
	}
}

func (t Target) String() string { return t.OS + "/" + t.Arch }

// Triple is the exact Rust target triple for one Go tuple.
func (t Target) Triple() (string, error) {
	switch t.String() {
	case "darwin/arm64":
		return "aarch64-apple-darwin", nil
	case "darwin/amd64":
		return "x86_64-apple-darwin", nil
	case "linux/amd64":
		return "x86_64-unknown-linux-gnu", nil
	case "windows/amd64":
		return "x86_64-pc-windows-gnu", nil
	}
	return "", fmt.Errorf("rust static library: unsupported target %q", t.String())
}

// Dir is the repository-relative output directory used by the cgo directives.
func Dir(repoRoot string, target Target) string {
	return filepath.Join(repoRoot, "build", "rust-lib", target.OS+"-"+target.Arch)
}

// Path is the archive the cgo wrapper links.
func Path(repoRoot string, target Target) string {
	return filepath.Join(Dir(repoRoot, target), LibraryName)
}

// Options controls one library build.
type Options struct {
	RepoRoot string
	Target   Target
	// Cargo is the pinned cargo binary. Empty resolves cargo on PATH.
	Cargo string
	// Rustc is the pinned rustc binary. Empty resolves rustc on PATH.
	Rustc string
	// Features selects the test-only alloc-counter variant, or empty for production.
	Features string
	// AllowUnpinned accepts a dev toolchain instead of the release pin. It is
	// never set by release or CI callers.
	AllowUnpinned bool
	// Stdout and Stderr receive tool output. Nil discards it.
	Stdout, Stderr *os.File
}

// Build compiles the static library and returns its absolute path. A missing
// cargo/rustc or an unpinned release toolchain fails with the command to run.
func Build(opts Options) (string, error) {
	if opts.RepoRoot == "" {
		return "", errors.New("rust static library: repository root is required")
	}
	repoRoot, err := filepath.Abs(opts.RepoRoot)
	if err != nil {
		return "", err
	}
	triple, err := opts.Target.Triple()
	if err != nil {
		return "", err
	}
	outDir := Dir(repoRoot, opts.Target)
	variant, constraint := "default", "!sluice_ffi_alloc_counter"
	switch opts.Features {
	case "":
	case "alloc-counter":
		outDir = filepath.Join(outDir, opts.Features)
		variant, constraint = "test", "sluice_ffi_alloc_counter"
	default:
		return "", fmt.Errorf("rust static library: unsupported feature %q", opts.Features)
	}
	cargo, err := tool(opts.Cargo, "cargo")
	if err != nil {
		return "", err
	}
	rustc, err := tool(opts.Rustc, "rustc")
	if err != nil {
		return "", err
	}
	if !opts.AllowUnpinned {
		out, err := exec.Command(rustc, "--version").CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("rust static library: cannot run %s: %w", rustc, err)
		}
		if !strings.Contains(string(out), " "+PinnedVersion+" ") {
			return "", fmt.Errorf("rust static library: rustc at %s is %q, require %s; run scripts/build-ffi with the pinned toolchain", rustc, strings.TrimSpace(string(out)), PinnedVersion)
		}
	}

	targetDir := filepath.Join(outDir, "cargo-target")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}
	args := []string{"build", "--release", "--locked", "-p", "sluice-ffi", "--target", triple}
	if opts.Features != "" {
		args = append(args, "--features", opts.Features)
	}
	cmd := exec.Command(cargo, args...)
	cmd.Dir = repoRoot
	remap := []string{
		"--remap-path-prefix=" + repoRoot + "=/sluice",
		"--remap-path-prefix=" + targetDir + "=/sluice-target",
	}
	if home := os.Getenv("HOME"); home != "" {
		remap = append(remap, "--remap-path-prefix="+home+"/.rustup=/rust")
		remap = append(remap, "--remap-path-prefix="+home+"/.cargo=/cargo")
	}
	env := append(os.Environ(),
		"CARGO_TARGET_DIR="+targetDir,
		"CARGO_INCREMENTAL=0",
		"RUSTC="+rustc,
	)
	if previous := os.Getenv("RUSTFLAGS"); previous != "" {
		remap = append([]string{previous}, remap...)
	}
	env = append(env, "RUSTFLAGS="+strings.Join(remap, " "))
	if opts.Target.OS == "darwin" {
		env = append(env, "MACOSX_DEPLOYMENT_TARGET=26.0")
	}
	cmd.Env = env
	cmd.Stdout = opts.Stdout
	cmd.Stderr = opts.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("rust static library build failed (%s): %w", strings.Join(append([]string{cargo}, args...), " "), err)
	}
	built := filepath.Join(targetDir, triple, "release", LibraryName)
	if _, err := os.Stat(built); err != nil {
		return "", fmt.Errorf("rust static library build produced no %s: %w", LibraryName, err)
	}
	dest := filepath.Join(outDir, LibraryName)
	stamp := filepath.Join(repoRoot, "internal", "decisions", fmt.Sprintf("ffi_archive_%s_%s_%s.h", variant, opts.Target.OS, opts.Target.Arch))
	if err := publishArchive(built, dest, stamp, constraint); err != nil {
		return "", err
	}
	return dest, nil
}

// Go hashes package headers, but not archives passed to the cgo linker. Stamp
// the exact bytes copied from Cargo as a build input for this target/variant.
func publishArchive(source, dest, stamp, constraint string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	hash := sha256.New()
	if err := writeAtomic(dest, func(out io.Writer) error {
		_, err := io.Copy(io.MultiWriter(out, hash), in)
		return err
	}); err != nil {
		return err
	}
	return writeAtomic(stamp, func(out io.Writer) error {
		_, err := fmt.Fprintf(out, "//go:build %s\n\n// SHA-256 of the linked archive. Generated by scripts/build-ffi.\n#define SLUICE_FFI_ARCHIVE_SHA256 \"%x\"\n", constraint, hash.Sum(nil))
		return err
	})
}

func writeAtomic(dest string, write func(io.Writer) error) error {
	out, err := os.CreateTemp(filepath.Dir(dest), ".ffi-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	defer os.Remove(tmp)
	if err := write(out); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}

func tool(explicit, name string) (string, error) {
	if explicit != "" {
		absolute, err := filepath.Abs(explicit)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(absolute); err != nil {
			return "", fmt.Errorf("rust static library: %s not found at %s; build the pinned Rust %s toolchain", name, absolute, PinnedVersion)
		}
		return absolute, nil
	}
	found, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("rust static library: no %s on PATH; build the pinned Rust %s toolchain (see scripts/release/toolchains.json)", name, PinnedVersion)
	}
	return found, nil
}
