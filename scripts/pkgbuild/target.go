// Package pkgbuild is the T17 release packaging kernel. It is a stdlib-only
// library used by the build/package commands and by the package contract tests.
// It deliberately lives outside internal/ so no release logic leaks into Core.
//
// The package validates three things: a supported target tuple, the package
// file set and manifest, and the deterministic archive bytes. Nothing here
// contacts the network, installs tooling, reads user configuration or writes a
// credential.
package pkgbuild

import (
	"fmt"
)

// Stable package identity and layout names.
const (
	ProductName = "sluice"
	// legacyProductName is the pre-rename schema-1 package identity. It is
	// accepted only when reading an existing package; new packages always
	// carry ProductName.
	legacyProductName = "local-llm-router"
	SchemaVersion     = 1

	ManifestFile  = "manifest.json"
	ChecksumsFile = "SHA256SUMS"
	LicenseFile   = "LICENSE"

	// MaxLicenseBytes bounds any single bundled license/attribution file. A
	// larger "license" is not a license and must not be copied into a package.
	MaxLicenseBytes = 1 << 20
)

// Target is one supported release tuple. Only the three reviewed tuples are
// valid: macOS arm64 (primary), Linux amd64 glibc and Windows amd64 (preview).
// musl is never a supported libc.
type Target struct {
	OS   string
	Arch string
	Libc string
}

// ParseTarget accepts exactly "darwin/arm64", "linux/amd64" or
// "windows/amd64". The comparison is exact so a trailing space or a
// "linux/amd64/musl" variant is rejected rather than silently normalised.
func ParseTarget(text string) (Target, error) {
	switch text {
	case "darwin/arm64":
		return Target{OS: "darwin", Arch: "arm64"}, nil
	case "linux/amd64":
		return Target{OS: "linux", Arch: "amd64", Libc: "glibc"}, nil
	case "windows/amd64":
		return Target{OS: "windows", Arch: "amd64"}, nil
	default:
		return Target{}, fmt.Errorf("unsupported target %q: expected darwin/arm64, linux/amd64 or windows/amd64", text)
	}
}

// MustTarget is ParseTarget for tests and callers that already validated the
// tuple. It panics on an unsupported value.
func MustTarget(text string) Target {
	target, err := ParseTarget(text)
	if err != nil {
		panic(err)
	}
	return target
}

func (t Target) String() string {
	if t.Libc != "" {
		return t.OS + "/" + t.Arch + " (" + t.Libc + ")"
	}
	return t.OS + "/" + t.Arch
}

// ExeSuffix is the executable suffix for the target OS.
func (t Target) ExeSuffix() string {
	if t.OS == "windows" {
		return ".exe"
	}
	return ""
}

// CoreBinaryName is the Core executable name inside a current package.
func (t Target) CoreBinaryName() string { return "sluice" + t.ExeSuffix() }

// legacyCoreBinaryName is the pre-rename Core executable name. It is accepted
// only for a package whose manifest still carries legacyProductName.
func (t Target) legacyCoreBinaryName() string { return "router" + t.ExeSuffix() }

// TUIBinaryName is the standalone TUI executable name inside the package.
func (t Target) TUIBinaryName() string { return "router-tui" + t.ExeSuffix() }

// ArchiveFormat selects the documented deterministic container: zip for
// Windows and tar.gz for every Unix target.
func (t Target) ArchiveFormat() string {
	if t.OS == "windows" {
		return "zip"
	}
	return "tar.gz"
}

// BunCompileTarget is the exact Bun --compile target string.
func (t Target) BunCompileTarget() string {
	return "bun-" + t.OS + "-" + bunArch(t.Arch)
}

// NativePackageSuffix is the @opentui/core-<suffix> platform package suffix.
func (t Target) NativePackageSuffix() string {
	return bunOS(t.OS) + "-" + bunArch(t.Arch)
}

// NativeLibraryName is the embedded native library filename for the target.
func (t Target) NativeLibraryName() string {
	switch t.OS {
	case "darwin":
		return "libopentui.dylib"
	case "windows":
		return "opentui.dll"
	default:
		return "libopentui.so"
	}
}

// ArchiveBaseName is the versioned top-level directory and archive stem.
func (t Target) ArchiveBaseName(version string) string {
	return fmt.Sprintf("%s-%s-%s-%s", ProductName, version, t.OS, t.Arch)
}

func bunOS(os string) string {
	if os == "windows" {
		return "win32"
	}
	return os
}

func bunArch(arch string) string {
	if arch == "amd64" {
		return "x64"
	}
	return arch
}

// RequireHostTarget fails closed when a full TUI build/package would run on a
// host other than its target. Cross-compiling the Go Core alone is diagnostics,
// not a package: a package's native library and smoke evidence only exist on the
// matching native host.
func RequireHostTarget(t Target, goos, goarch string) error {
	if goos != t.OS || goarch != t.Arch {
		return fmt.Errorf("refusing to build %s on host %s/%s: a full TUI package requires the native target host", t, goos, goarch)
	}
	return nil
}

// SupportedTargets is the frozen, ordered release matrix.
func SupportedTargets() []Target {
	return []Target{
		{OS: "darwin", Arch: "arm64"},
		{OS: "linux", Arch: "amd64", Libc: "glibc"},
		{OS: "windows", Arch: "amd64"},
	}
}
