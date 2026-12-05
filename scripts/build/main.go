// Command build is the T17 stdlib-only release orchestrator. It builds the Core
// and the standalone TUI for exactly one supported target into a staging
// directory, and records a machine-readable build/native inventory.
//
// It never downloads anything, never installs a global tool, never creates an
// archive and never claims a platform PASS: it only produces staging bytes for
// the packager and, later, the native smoke.
//
// Usage:
//
//	go run ./scripts/build --target darwin/arm64 --version 0.1.0 --output dist/stage
//
// Flags fall back to ROUTER_TARGET / ROUTER_VERSION / ROUTER_COMMIT /
// ROUTER_BUILD_DATE / ROUTER_OUTPUT / ROUTER_BUN / ROUTER_REPO.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"sluice/scripts/pkgbuild"
	"sluice/scripts/rustlib"
)

const modulePath = "sluice"

type artifact struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type licenseArtifact struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
}

type buildInventory struct {
	SchemaVersion    int                     `json:"schema_version"`
	Target           string                  `json:"target"`
	BunCompileTarget string                  `json:"bun_compile_target"`
	Version          string                  `json:"version"`
	Commit           string                  `json:"commit"`
	BuildDate        string                  `json:"build_date"`
	Toolchain        pkgbuild.Toolchain      `json:"toolchain"`
	Core             artifact                `json:"core"`
	TUI              artifact                `json:"tui"`
	Native           pkgbuild.NativeResource `json:"native"`
	ProjectLicense   artifact                `json:"project_license"`
	Licenses         []licenseArtifact       `json:"licenses"`
}

// tuiInventory mirrors the JSON emitted by scripts/build-tui.ts.
type tuiInventory struct {
	Version             string `json:"version"`
	Commit              string `json:"commit"`
	SchemaVersion       int    `json:"schema_version"`
	Target              string `json:"target"`
	BunCompileTarget    string `json:"bun_compile_target"`
	Outfile             string `json:"outfile"`
	BinarySHA256        string `json:"binary_sha256"`
	BinarySize          int64  `json:"binary_size"`
	Bun                 string `json:"bun"`
	OpenTUICore         string `json:"opentui_core"`
	OpenTUISolid        string `json:"opentui_solid"`
	SolidJS             string `json:"solid_js"`
	NativePackage       string `json:"native_package"`
	NativeVersion       string `json:"native_version"`
	NativeLibrarySource string `json:"native_library_source"`
	NativeLibrarySHA256 string `json:"native_library_sha256"`
	NativeLibrarySize   int64  `json:"native_library_size"`
	Embedded            bool   `json:"embedded"`
	Licenses            []struct {
		Package     string `json:"package"`
		Version     string `json:"version"`
		Basename    string `json:"basename"`
		Source      string `json:"source"`
		ArchivePath string `json:"archive_path"`
		SHA256      string `json:"sha256"`
		Size        int64  `json:"size"`
	} `json:"licenses"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "build: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	targetText := flag.String("target", envOr("ROUTER_TARGET", ""), "release target: darwin/arm64, linux/amd64 or windows/amd64")
	version := flag.String("version", envOr("ROUTER_VERSION", "dev"), "package version")
	commit := flag.String("commit", envOr("ROUTER_COMMIT", "none"), "build commit")
	buildDate := flag.String("build-date", envOr("ROUTER_BUILD_DATE", ""), "RFC3339 build date (default: now UTC)")
	output := flag.String("output", envOr("ROUTER_OUTPUT", ""), "staging output directory")
	bunFlag := flag.String("bun", envOr("ROUTER_BUN", ""), "Bun executable (>= "+pkgbuild.MinimumBunVersion+"; default: bun on PATH)")
	repoFlag := flag.String("repo", envOr("ROUTER_REPO", ""), "repository root containing go.mod")
	flag.Parse()

	target, err := pkgbuild.ParseTarget(*targetText)
	if err != nil {
		return err
	}
	// Fail closed: a full TUI package can only be produced on its native host,
	// where the exact native library and the native smoke actually exist.
	if err := pkgbuild.RequireHostTarget(target, runtime.GOOS, runtime.GOARCH); err != nil {
		return err
	}
	if err := validateReleaseIdentity(*version, *commit); err != nil {
		return err
	}
	if _, err := coreLDFlags(*version, *commit, "date"); err != nil {
		return err
	}
	if *buildDate == "" {
		*buildDate = time.Now().UTC().Format(time.RFC3339)
	}
	if _, err := time.Parse(time.RFC3339, *buildDate); err != nil {
		return fmt.Errorf("build-date must be RFC3339: %w", err)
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
	repoRoot, err = filepath.Abs(repoRoot)
	if err != nil {
		return err
	}
	if *output == "" {
		return errors.New("--output is required")
	}
	staging, err := filepath.Abs(*output)
	if err != nil {
		return err
	}

	bunPath, bunVersion, err := resolveBun(*bunFlag)
	if err != nil {
		return err
	}

	// A staging directory only: remove any previous contents and recreate it.
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return err
	}

	corePath := filepath.Join(staging, target.CoreBinaryName())
	rustTarget, rustErr := rustlib.ParseTarget(target.OS + "/" + target.Arch)
	if rustErr != nil {
		return rustErr
	}
	rustLib, err := rustlib.Build(rustlib.Options{RepoRoot: repoRoot, Target: rustTarget, AllowUnpinned: os.Getenv("SLUICE_RUST_ALLOW_UNPINNED") == "1", Stdout: os.Stdout, Stderr: os.Stderr})
	if err != nil {
		return err
	}
	if err := buildCore(repoRoot, target, corePath, rustLib, *version, *commit, *buildDate); err != nil {
		return err
	}
	coreChecksum, err := pkgbuild.ChecksumFile(corePath)
	if err != nil {
		return err
	}

	tuiOutfile := filepath.Join(staging, target.TUIBinaryName())
	inventoryPath := filepath.Join(staging, "tui-inventory.json")
	if err := buildTUI(repoRoot, target, bunPath, tuiOutfile, inventoryPath, *version, *commit); err != nil {
		return err
	}
	tuiRaw, err := os.ReadFile(inventoryPath)
	if err != nil {
		return err
	}
	var tui tuiInventory
	if err := json.Unmarshal(tuiRaw, &tui); err != nil {
		return fmt.Errorf("tui inventory is invalid: %w", err)
	}
	if err := tui.validateIdentity(*version, *commit); err != nil {
		return err
	}
	if tui.Target != target.OS+"/"+target.Arch {
		return fmt.Errorf("tui inventory target %q does not match %s/%s", tui.Target, target.OS, target.Arch)
	}
	if tui.BunCompileTarget != target.BunCompileTarget() {
		return fmt.Errorf("tui inventory bun target %q does not match %s", tui.BunCompileTarget, target.BunCompileTarget())
	}
	// The inventory must record the same Bun that resolveBun accepted, so the
	// manifest toolchain reports the runtime that actually compiled the TUI.
	if tui.Bun != bunVersion {
		return fmt.Errorf("tui was built with Bun %s, but the resolved Bun is %s", tui.Bun, bunVersion)
	}
	if !tui.Embedded {
		return fmt.Errorf("native resource must be embedded in the standalone TUI")
	}

	// Copy the project license and every collected upstream license into
	// staging. Only license-sized, regular files are ever copied.
	projectLicense, err := copyProjectLicense(repoRoot, staging)
	if err != nil {
		return err
	}
	licenses, err := copyLicenses(repoRoot, staging, tui)
	if err != nil {
		return err
	}

	// The raw TUI inventory is a build artefact, not a package member.
	if err := os.Remove(inventoryPath); err != nil {
		return err
	}

	inv := buildInventory{
		SchemaVersion:    pkgbuild.SchemaVersion,
		Target:           target.OS + "/" + target.Arch,
		BunCompileTarget: tui.BunCompileTarget,
		Version:          *version,
		Commit:           *commit,
		BuildDate:        *buildDate,
		Toolchain: pkgbuild.Toolchain{
			Go:            runtime.Version(),
			Bun:           tui.Bun,
			OpenTUICore:   tui.OpenTUICore,
			OpenTUISolid:  tui.OpenTUISolid,
			SolidJS:       tui.SolidJS,
			NativePackage: tui.NativeVersion,
		},
		Core: artifact{Path: target.CoreBinaryName(), SHA256: coreChecksum.SHA256, Size: coreChecksum.Size},
		TUI:  artifact{Path: target.TUIBinaryName(), SHA256: tui.BinarySHA256, Size: tui.BinarySize},
		Native: pkgbuild.NativeResource{
			Package:  tui.NativePackage,
			Version:  tui.NativeVersion,
			Path:     tui.NativeLibrarySource,
			SHA256:   tui.NativeLibrarySHA256,
			Size:     tui.NativeLibrarySize,
			Embedded: tui.Embedded,
		},
		ProjectLicense: projectLicense,
		Licenses:       licenses,
	}
	blob, err := json.MarshalIndent(inv, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(staging, "build-inventory.json"), append(blob, '\n'), 0o644); err != nil {
		return err
	}

	fmt.Printf(
		"build: target=%s version=%s bun=%s go=%s core=%s(%d) tui=%s(%d) licenses=%d staging=%s\n",
		target, *version, tui.Bun, runtime.Version(),
		inv.Core.Path, inv.Core.Size, inv.TUI.Path, inv.TUI.Size, len(inv.Licenses), staging,
	)
	fmt.Println("build: staging only; run scripts/package to archive, then run the native smoke before claiming PASS")
	return nil
}

// buildCore links the Core against the already-built Rust static library with
// CGO enabled. There is no pure-Go fallback: a missing archive is a hard build
// error from rustlib before this function runs.
func buildCore(repoRoot string, target pkgbuild.Target, outPath, rustLib, version, commit, buildDate string) error {
	_ = rustLib // the cgo directive links the per-target archive by its stable path
	if err := validateReleaseIdentity(version, commit); err != nil {
		return err
	}
	ldflags, err := coreLDFlags(version, commit, buildDate)
	if err != nil {
		return err
	}
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags="+ldflags, "-o", outPath, "./cmd/sluice")
	cmd.Dir = repoRoot
	env := []string{
		"CGO_ENABLED=1",
		"GOOS=" + target.OS,
		"GOARCH=" + target.Arch,
	}
	if target.OS == "darwin" {
		env = append(env, "MACOSX_DEPLOYMENT_TARGET=26.0")
	}
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("core build failed for %s: %w", target, err)
	}
	return nil
}

// buildTUI invokes the exact locked Bun on scripts/build-tui.ts.
func tuiBuildCommand(repoRoot string, target pkgbuild.Target, bunPath, outfile, inventoryPath, version, commit string) *exec.Cmd {
	cmd := exec.Command(bunPath, filepath.Join(repoRoot, "scripts", "build-tui.ts"))
	cmd.Dir = repoRoot
	// Remove ambient duplicates as well as appending explicit flag values.
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "ROUTER_VERSION=") && !strings.HasPrefix(entry, "ROUTER_COMMIT=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env,
		"ROUTER_REPO_ROOT="+repoRoot,
		"ROUTER_TUI_TARGET="+target.BunCompileTarget(),
		"ROUTER_TUI_TUPLE="+target.OS+"/"+target.Arch,
		"ROUTER_TUI_NATIVE_PACKAGE=@opentui/core-"+target.NativePackageSuffix(),
		"ROUTER_TUI_NATIVE_LIBRARY="+target.NativeLibraryName(),
		"ROUTER_TUI_ENTRY=apps/tui/src/main.ts",
		"ROUTER_TUI_OUTFILE="+outfile,
		"ROUTER_TUI_INVENTORY="+inventoryPath,
		"ROUTER_VERSION="+version,
		"ROUTER_COMMIT="+commit,
	)
	if err := validateReleaseIdentity(version, commit); err != nil {
		cmd.Err = err
	}
	return cmd
}

func buildTUI(repoRoot string, target pkgbuild.Target, bunPath, outfile, inventoryPath, version, commit string) error {
	cmd := tuiBuildCommand(repoRoot, target, bunPath, outfile, inventoryPath, version, commit)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("standalone TUI build failed for %s: %w", target, err)
	}
	return nil
}

func validateReleaseIdentity(version, commit string) error {
	for _, value := range []string{version, commit} {
		if value == "" || len(value) > 256 || !utf8.ValidString(value) || value == "dev" || value == "none" || value == "unknown" {
			return errors.New("release_identity_required")
		}
		for _, r := range value {
			if unicode.IsControl(r) {
				return errors.New("release_identity_required")
			}
		}
	}
	return nil
}

func (tui tuiInventory) validateIdentity(version, commit string) error {
	if tui.Version != version || tui.Commit != commit || validateReleaseIdentity(tui.Version, tui.Commit) != nil {
		return errors.New("tui inventory identity mismatch")
	}
	return nil
}

// cmd/go's ldflags parser supports quoted words, not shell escapes. Quote the
// entire -X operand so identity whitespace cannot inject linker options.
func coreLDFlags(version, commit, buildDate string) (string, error) {
	args := []string{"-s", "-w"}
	for _, pair := range [][2]string{{"Version", version}, {"Commit", commit}, {"BuildDate", buildDate}} {
		value := modulePath + "/internal/app." + pair[0] + "=" + pair[1]
		if strings.ContainsAny(value, " \t\r\n") {
			if !strings.Contains(value, "'") {
				value = "'" + value + "'"
			} else if !strings.Contains(value, "\"") {
				value = "\"" + value + "\""
			} else {
				return "", errors.New("release_identity_not_linker_encodable")
			}
		}
		args = append(args, "-X", value)
	}
	return strings.Join(args, " "), nil
}

// resolveBun returns the explicit Bun or the PATH Bun together with its
// version, and requires at least pkgbuild.MinimumBunVersion. An older or
// unparseable Bun fails closed.
func resolveBun(explicit string) (string, string, error) {
	bunPath := explicit
	if bunPath == "" {
		found, err := exec.LookPath("bun")
		if err != nil {
			return "", "", fmt.Errorf("no Bun executable found (set --bun or ROUTER_BUN to Bun >= %s)", pkgbuild.MinimumBunVersion)
		}
		bunPath = found
	}
	out, err := exec.Command(bunPath, "--version").Output()
	if err != nil {
		return "", "", fmt.Errorf("could not execute %s --version: %w", bunPath, err)
	}
	got := strings.TrimSpace(string(out))
	if !pkgbuild.BunVersionSupported(got) {
		return "", "", fmt.Errorf("Bun at %s is %s, older than the minimum %s; refusing to build", bunPath, got, pkgbuild.MinimumBunVersion)
	}
	return bunPath, got, nil
}

// copyProjectLicense copies the repository root LICENSE into staging.
func copyProjectLicense(repoRoot, output string) (artifact, error) {
	source := filepath.Join(repoRoot, pkgbuild.LicenseFile)
	data, err := os.ReadFile(source)
	if err != nil {
		return artifact{}, fmt.Errorf("project LICENSE is required: %w", err)
	}
	if len(data) > pkgbuild.MaxLicenseBytes {
		return artifact{}, fmt.Errorf("project LICENSE exceeds %d bytes", pkgbuild.MaxLicenseBytes)
	}
	dest := filepath.Join(output, pkgbuild.LicenseFile)
	if err := os.WriteFile(dest, data, 0o644); err != nil {
		return artifact{}, err
	}
	checksum, err := pkgbuild.ChecksumFile(dest)
	if err != nil {
		return artifact{}, err
	}
	return artifact{Path: pkgbuild.LicenseFile, SHA256: checksum.SHA256, Size: checksum.Size}, nil
}

// copyLicenses copies each collected upstream license file into staging.
func copyLicenses(repoRoot, output string, tui tuiInventory) ([]licenseArtifact, error) {
	seen := map[string]bool{}
	out := make([]licenseArtifact, 0, len(tui.Licenses))
	for _, entry := range tui.Licenses {
		if err := validMemberPath(entry.ArchivePath); err != nil {
			return nil, err
		}
		if seen[entry.ArchivePath] {
			return nil, fmt.Errorf("duplicate license archive path %q", entry.ArchivePath)
		}
		seen[entry.ArchivePath] = true
		source := filepath.Join(repoRoot, filepath.FromSlash(entry.Source))
		info, err := os.Lstat(source)
		if err != nil {
			return nil, fmt.Errorf("license source %q: %w", entry.Source, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("license source %q is not a regular file", entry.Source)
		}
		if info.Size() > pkgbuild.MaxLicenseBytes {
			return nil, fmt.Errorf("license source %q exceeds %d bytes", entry.Source, pkgbuild.MaxLicenseBytes)
		}
		data, err := os.ReadFile(source)
		if err != nil {
			return nil, err
		}
		dest := filepath.Join(output, filepath.FromSlash(entry.ArchivePath))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dest, data, 0o644); err != nil {
			return nil, err
		}
		checksum, err := pkgbuild.ChecksumFile(dest)
		if err != nil {
			return nil, err
		}
		out = append(out, licenseArtifact{
			Name: entry.Package, Version: entry.Version, Path: entry.ArchivePath,
			SHA256: checksum.SHA256, Size: checksum.Size,
		})
	}
	return out, nil
}

// validMemberPath rejects archive members that escape the package root.
func validMemberPath(name string) error {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return fmt.Errorf("unsafe archive member %q", name)
	}
	cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(name)))
	if cleaned != name || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("unsafe archive member %q", name)
	}
	return nil
}

// findRepoRoot walks up from start until it finds a go.mod.
func findRepoRoot(start string) (string, error) {
	dir := start
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("could not find the repository root (go.mod); pass --repo")
		}
		dir = parent
	}
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
