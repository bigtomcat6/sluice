// Command package is the T17 packager. It consumes one staged build produced by
// scripts/build, validates it, writes a deterministic archive plus a sidecar
// checksum, and can re-validate an existing archive.
//
// It never downloads, never publishes and never marks a preview package mature:
// maturity is an explicit flag that must agree with tested_native.
//
// Usage:
//
//	go run ./scripts/package/main.go --stage dist/stage --out dist/pkg.tar.gz \
//	    --channel primary --maturity PASS --tested-native --tested-os "macOS 26.3.1"
//	go run ./scripts/package/main.go --verify dist/pkg.tar.gz
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"sluice/scripts/pkgbuild"
)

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

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "package: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	stage := flag.String("stage", "", "staging directory produced by scripts/build")
	out := flag.String("out", "", "archive output path")
	channel := flag.String("channel", "", "primary or preview (default: darwin/arm64 is primary)")
	maturity := flag.String("maturity", "NOT_RUN", "PASS, FAIL or NOT_RUN")
	testedNative := flag.Bool("tested-native", false, "a native smoke actually ran on this target")
	testedOS := flag.String("tested-os", "", "exact tested OS version (required with a PASS)")
	verify := flag.String("verify", "", "validate an existing archive and exit")
	flag.Parse()

	if *verify != "" {
		return verifyArchive(*verify)
	}
	if *stage == "" {
		return errors.New("--stage is required")
	}
	inventory, staging, err := loadInventory(*stage)
	if err != nil {
		return err
	}
	target, err := pkgbuild.ParseTarget(inventory.Target)
	if err != nil {
		return err
	}
	// Fail closed: only the native host may turn staging into a package, so the
	// recorded native library and tested OS are real for this target.
	if err := pkgbuild.RequireHostTarget(target, runtime.GOOS, runtime.GOARCH); err != nil {
		return err
	}
	if inventory.BunCompileTarget != target.BunCompileTarget() {
		return fmt.Errorf("staged build bun target %q does not match %s", inventory.BunCompileTarget, target.BunCompileTarget())
	}
	if err := validateStaging(staging, target, inventory); err != nil {
		return err
	}

	effectiveChannel := *channel
	if effectiveChannel == "" {
		if target.OS == "darwin" && target.Arch == "arm64" {
			effectiveChannel = "primary"
		} else {
			effectiveChannel = "preview"
		}
	}
	if *maturity == "PASS" {
		if !*testedNative {
			return errors.New("maturity PASS requires --tested-native")
		}
		if strings.TrimSpace(*testedOS) == "" {
			return errors.New("maturity PASS requires --tested-os with the exact tested OS version")
		}
	}

	manifest := pkgbuild.Manifest{
		SchemaVersion:    pkgbuild.SchemaVersion,
		Product:          pkgbuild.ProductName,
		Channel:          effectiveChannel,
		Maturity:         *maturity,
		OS:               target.OS,
		Arch:             target.Arch,
		Libc:             target.Libc,
		Version:          inventory.Version,
		Commit:           inventory.Commit,
		BuildDate:        inventory.BuildDate,
		TestedNative:     *testedNative,
		TestedOS:         *testedOS,
		BunCompileTarget: inventory.BunCompileTarget,
		Toolchain:        inventory.Toolchain,
		Executables: []pkgbuild.Executable{
			{Name: "sluice", Path: inventory.Core.Path, Checksum: pkgbuild.Checksum{SHA256: inventory.Core.SHA256, Size: inventory.Core.Size}},
			{Name: "router-tui", Path: inventory.TUI.Path, Checksum: pkgbuild.Checksum{SHA256: inventory.TUI.SHA256, Size: inventory.TUI.Size}},
		},
		Licenses: pkgbuild.LicenseInventory{
			Project: pkgbuild.LicenseEntry{Name: pkgbuild.ProductName, Path: inventory.ProjectLicense.Path, Checksum: pkgbuild.Checksum{SHA256: inventory.ProjectLicense.SHA256, Size: inventory.ProjectLicense.Size}},
		},
		NativeResources: []pkgbuild.NativeResource{inventory.Native},
	}
	for _, entry := range inventory.Licenses {
		manifest.Licenses.ThirdParty = append(manifest.Licenses.ThirdParty, pkgbuild.LicenseEntry{
			Name: entry.Name, Version: entry.Version, Path: entry.Path,
			Checksum: pkgbuild.Checksum{SHA256: entry.SHA256, Size: entry.Size},
		})
	}
	if err := manifest.Validate(); err != nil {
		return fmt.Errorf("staged build does not satisfy the manifest contract: %w", err)
	}

	manifestBytes, err := manifest.Marshal()
	if err != nil {
		return err
	}

	// Collect archive members: executables, licenses, manifest, checksums.
	coreData, err := os.ReadFile(filepath.Join(staging, filepath.FromSlash(inventory.Core.Path)))
	if err != nil {
		return err
	}
	tuiData, err := os.ReadFile(filepath.Join(staging, filepath.FromSlash(inventory.TUI.Path)))
	if err != nil {
		return err
	}
	entries := []pkgbuild.Entry{
		{Name: inventory.Core.Path, Mode: 0o755, Data: coreData},
		{Name: inventory.TUI.Path, Mode: 0o755, Data: tuiData},
	}
	licenseEntries, err := stageLicenseEntries(staging, inventory)
	if err != nil {
		return err
	}
	entries = append(entries, licenseEntries...)
	entries = append(entries, pkgbuild.Entry{Name: pkgbuild.ManifestFile, Mode: 0o644, Data: manifestBytes})

	checksumEntries := make([]pkgbuild.ChecksumEntry, 0, len(entries))
	for _, entry := range entries {
		checksumEntries = append(checksumEntries, pkgbuild.ChecksumEntry{
			Path:     entry.Name,
			Checksum: checksumOf(entry.Data),
		})
	}
	sort.Slice(checksumEntries, func(i, j int) bool { return checksumEntries[i].Path < checksumEntries[j].Path })
	var sums strings.Builder
	for _, entry := range checksumEntries {
		sums.WriteString(entry.Checksum.SHA256)
		sums.WriteString("  ")
		sums.WriteString(entry.Path)
		sums.WriteByte('\n')
	}
	entries = append(entries, pkgbuild.Entry{Name: pkgbuild.ChecksumsFile, Mode: 0o644, Data: []byte(sums.String())})

	archivePath := *out
	if archivePath == "" {
		archivePath = filepath.Join("dist", target.ArchiveBaseName(inventory.Version)+"."+target.ArchiveFormat())
	}
	archivePath, err = filepath.Abs(archivePath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(archivePath), 0o755); err != nil {
		return err
	}
	if err := writeArchive(archivePath, target, inventory.Version, entries); err != nil {
		return err
	}
	archiveChecksum, err := pkgbuild.ChecksumFile(archivePath)
	if err != nil {
		return err
	}
	sidecar := archivePath + ".sha256"
	if err := os.WriteFile(sidecar, []byte(archiveChecksum.SHA256+"  "+filepath.Base(archivePath)+"\n"), 0o644); err != nil {
		return err
	}

	// Self-verify the bytes we just wrote before reporting success.
	if err := verifyArchive(archivePath); err != nil {
		return fmt.Errorf("self-check failed: %w", err)
	}

	summary := map[string]any{
		"archive":       archivePath,
		"sha256":        archiveChecksum.SHA256,
		"size":          archiveChecksum.Size,
		"sidecar":       sidecar,
		"target":        inventory.Target,
		"channel":       effectiveChannel,
		"maturity":      *maturity,
		"tested_native": *testedNative,
		"tested_os":     *testedOS,
		"licenses":      len(inventory.Licenses),
	}
	blob, err := json.Marshal(summary)
	if err != nil {
		return err
	}
	fmt.Println("package: " + string(blob))
	return nil
}

func loadInventory(stage string) (buildInventory, string, error) {
	staging, err := filepath.Abs(stage)
	if err != nil {
		return buildInventory{}, "", err
	}
	raw, err := os.ReadFile(filepath.Join(staging, "build-inventory.json"))
	if err != nil {
		return buildInventory{}, "", fmt.Errorf("staging is missing build-inventory.json (run scripts/build first): %w", err)
	}
	var inventory buildInventory
	if err := json.Unmarshal(raw, &inventory); err != nil {
		return buildInventory{}, "", fmt.Errorf("build-inventory.json is invalid: %w", err)
	}
	if inventory.SchemaVersion != pkgbuild.SchemaVersion {
		return buildInventory{}, "", fmt.Errorf("build-inventory schema_version must be %d", pkgbuild.SchemaVersion)
	}
	return inventory, staging, nil
}

// validateStaging confirms every staged file exists, is regular and matches the
// inventory hash before any archive byte is created.
func validateStaging(staging string, target pkgbuild.Target, inventory buildInventory) error {
	check := func(rel string, want pkgbuild.Checksum) error {
		if err := safeJoin(staging, rel); err != nil {
			return err
		}
		full := filepath.Join(staging, filepath.FromSlash(rel))
		info, err := os.Lstat(full)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("staged %q is not a regular file", rel)
		}
		got, err := pkgbuild.ChecksumFile(full)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("staged %q hash/size mismatch", rel)
		}
		return nil
	}
	if inventory.Core.Path != target.CoreBinaryName() || inventory.TUI.Path != target.TUIBinaryName() {
		return fmt.Errorf("staged binaries do not match the target %s", target)
	}
	if inventory.Native.Package != "@opentui/core-"+target.NativePackageSuffix() {
		return fmt.Errorf("staged native package %q does not match %s", inventory.Native.Package, target)
	}
	if filepath.Base(inventory.Native.Path) != target.NativeLibraryName() {
		return fmt.Errorf("staged native library %q does not match %q for %s", inventory.Native.Path, target.NativeLibraryName(), target)
	}
	if err := check(inventory.Core.Path, pkgbuild.Checksum{SHA256: inventory.Core.SHA256, Size: inventory.Core.Size}); err != nil {
		return fmt.Errorf("core: %w", err)
	}
	if err := check(inventory.TUI.Path, pkgbuild.Checksum{SHA256: inventory.TUI.SHA256, Size: inventory.TUI.Size}); err != nil {
		return fmt.Errorf("tui: %w", err)
	}
	if !inventory.Native.Embedded {
		return errors.New("native resource must be embedded in the standalone TUI")
	}
	if err := check(inventory.ProjectLicense.Path, pkgbuild.Checksum{SHA256: inventory.ProjectLicense.SHA256, Size: inventory.ProjectLicense.Size}); err != nil {
		return fmt.Errorf("project license: %w", err)
	}
	for _, entry := range inventory.Licenses {
		if err := check(entry.Path, pkgbuild.Checksum{SHA256: entry.SHA256, Size: entry.Size}); err != nil {
			return fmt.Errorf("license %q: %w", entry.Path, err)
		}
	}
	return nil
}

func stageLicenseEntries(staging string, inventory buildInventory) ([]pkgbuild.Entry, error) {
	entries := make([]pkgbuild.Entry, 0, len(inventory.Licenses)+1)
	project, err := os.ReadFile(filepath.Join(staging, filepath.FromSlash(inventory.ProjectLicense.Path)))
	if err != nil {
		return nil, err
	}
	entries = append(entries, pkgbuild.Entry{Name: inventory.ProjectLicense.Path, Mode: 0o644, Data: project})
	for _, license := range inventory.Licenses {
		data, err := os.ReadFile(filepath.Join(staging, filepath.FromSlash(license.Path)))
		if err != nil {
			return nil, err
		}
		entries = append(entries, pkgbuild.Entry{Name: license.Path, Mode: 0o644, Data: data})
	}
	return entries, nil
}

func writeArchive(archivePath string, target pkgbuild.Target, version string, entries []pkgbuild.Entry) error {
	f, err := os.Create(archivePath)
	if err != nil {
		return err
	}
	prefix := target.ArchiveBaseName(version)
	// A fixed mtime keeps the archive reproducible across builds.
	modTime := time.Unix(0, 0).UTC()
	if target.ArchiveFormat() == "zip" {
		err = pkgbuild.WriteZip(f, prefix, entries, modTime)
	} else {
		err = pkgbuild.WriteTarGz(f, prefix, entries, modTime)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// verifyArchive extracts an archive into a fresh temp directory and validates
// the extracted bytes against the manifest, checksum inventory and licenses.
func verifyArchive(archivePath string) error {
	absolute, err := filepath.Abs(archivePath)
	if err != nil {
		return err
	}
	members, err := pkgbuild.ListArchive(absolute)
	if err != nil {
		return err
	}
	prefixes := map[string]bool{}
	for _, member := range members {
		prefixes[strings.SplitN(member.Name, "/", 2)[0]] = true
	}
	if len(prefixes) != 1 {
		return fmt.Errorf("archive must contain exactly one top-level directory, got %d", len(prefixes))
	}
	dest, err := os.MkdirTemp("", "router-package-verify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dest)
	if err := pkgbuild.ExtractArchive(absolute, dest); err != nil {
		return err
	}
	root := filepath.Join(dest, strings.SplitN(members[0].Name, "/", 2)[0])
	manifest, err := pkgbuild.ReadManifest(filepath.Join(root, pkgbuild.ManifestFile))
	if err != nil {
		return err
	}
	target, err := pkgbuild.ParseTarget(manifest.OS + "/" + manifest.Arch)
	if err != nil {
		return err
	}
	if err := pkgbuild.ValidateExtracted(root, pkgbuild.RequiredLicenseNames(target)); err != nil {
		return err
	}
	checksum, err := pkgbuild.ChecksumFile(absolute)
	if err != nil {
		return err
	}
	fmt.Printf("package: OK archive=%s sha256=%s size=%d target=%s channel=%s maturity=%s\n",
		absolute, checksum.SHA256, checksum.Size, target, manifest.Channel, manifest.Maturity)
	return nil
}

func safeJoin(root, rel string) error {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") {
		return fmt.Errorf("unsafe staged path %q", rel)
	}
	cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
	if cleaned != rel || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("unsafe staged path %q", rel)
	}
	return nil
}

func checksumOf(data []byte) pkgbuild.Checksum {
	sum := sha256.Sum256(data)
	return pkgbuild.Checksum{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}
}
