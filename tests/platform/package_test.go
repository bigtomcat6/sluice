// Package platform_test verifies the T17 release package contract from outside
// the platform package. It exercises the same validator the packager command
// uses (scripts/pkgbuild) so a package that the tests accept is exactly a
// package the command would accept.
//
// The tests are offline and synthetic. The only non-synthetic case is the
// opt-in artifact smoke: it runs only when ROUTER_TEST_ARCHIVE points at a real
// packaged archive for the host OS/arch, and otherwise reports NOT_RUN.
package platform_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"sluice/scripts/pkgbuild"
)

// mutateManifest replaces manifest.json with a caller-mutated copy (the
// SHA256SUMS are recomputed so each case exercises the intended rule, not an
// incidental checksum mismatch).
func mutateManifest(t *testing.T, root string, mutate func(*pkgbuild.Manifest)) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, pkgbuild.ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	var manifest pkgbuild.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	mutate(&manifest)
	blob, err := manifest.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, pkgbuild.ManifestFile), blob)
	writeChecksums(t, root)
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func checksumBytes(data []byte) pkgbuild.Checksum {
	sum := sha256.Sum256(data)
	return pkgbuild.Checksum{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}
}

func checksumFile(t *testing.T, root, rel string) pkgbuild.Checksum {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return checksumBytes(data)
}

// writeChecksums recomputes SHA256SUMS from the files actually present, exactly
// as the packager does, so a manifest mutation is the only thing under test.
func writeChecksums(t *testing.T, root string) {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() == pkgbuild.ChecksumsFile {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	var b strings.Builder
	for _, rel := range files {
		sum := checksumFile(t, root, rel)
		b.WriteString(sum.SHA256)
		b.WriteString("  ")
		b.WriteString(rel)
		b.WriteByte('\n')
	}
	writeFile(t, filepath.Join(root, pkgbuild.ChecksumsFile), []byte(b.String()))
}

const (
	licenseBody   = "Apache License\nVersion 2.0, January 2004\nhttp://www.apache.org/licenses/\n"
	coreLicense   = "MIT License\n\nCopyright (c) OpenTUI Core contributors\n"
	solidLicense  = "MIT License\n\nCopyright (c) OpenTUI Solid contributors\n"
	solidJSLic    = "MIT License\n\nCopyright (c) SolidJS contributors\n"
	webTreeSitter = "MIT License\n\nCopyright (c) web-tree-sitter contributors\n"
	nativeLicense = "MIT License\n\nCopyright (c) OpenTUI native contributors\n"
	authorsBody   = "AUTHORS-LIBWEBP synthetic fixture\n"
	patentsBody   = "PATENTS-LIBWEBP synthetic fixture\n"
)

// requiredLicenses is the minimum third-party inventory the production packager
// must carry for every target: the direct OpenTUI/SolidJS licenses plus the
// native package license and its accompanying attribution files. It also
// includes the installed production peer web-tree-sitter, whose WASM asset is
// resolved by the bundled OpenTUI code.
func requiredLicenses() []string {
	return []string{
		"@opentui/core",
		"@opentui/solid",
		"solid-js",
		"web-tree-sitter",
		"@opentui/core-darwin-arm64",
	}
}

func containsName(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}

// TestRequiredLicenseNamesIncludeBundledPeers pins the production requirement:
// the packager's own required list must include the bundled web-tree-sitter
// peer, not only the declared dependencies.
func TestRequiredLicenseNamesIncludeBundledPeers(t *testing.T) {
	names := pkgbuild.RequiredLicenseNames(pkgbuild.MustTarget("darwin/arm64"))
	if !containsName(names, "web-tree-sitter") {
		t.Fatalf("required licenses must include the bundled web-tree-sitter peer: %v", names)
	}
	for _, name := range []string{"@opentui/core", "@opentui/solid", "solid-js", "@opentui/core-darwin-arm64"} {
		if !containsName(names, name) {
			t.Fatalf("required licenses must include %q: %v", name, names)
		}
	}
}

// buildFixture writes one complete, valid extracted package tree and returns
// the relative path of the top-level binary for convenience.
func buildFixture(t *testing.T, root, goos, arch, channel, maturity string, testedNative bool) {
	t.Helper()
	exe := func(name string) string {
		if goos == "windows" {
			return name + ".exe"
		}
		return name
	}
	coreName := exe("sluice")
	tuiName := exe("router-tui")
	writeFile(t, filepath.Join(root, coreName), []byte("core-binary-fixture-"+goos+"-"+arch))
	writeFile(t, filepath.Join(root, tuiName), []byte("tui-binary-fixture-"+goos+"-"+arch))
	writeFile(t, filepath.Join(root, pkgbuild.LicenseFile), []byte(licenseBody))
	writeFile(t, filepath.Join(root, "licenses", "opentui-core-LICENSE"), []byte(coreLicense))
	writeFile(t, filepath.Join(root, "licenses", "opentui-solid-LICENSE"), []byte(solidLicense))
	writeFile(t, filepath.Join(root, "licenses", "solid-js-LICENSE"), []byte(solidJSLic))
	writeFile(t, filepath.Join(root, "licenses", "web-tree-sitter-LICENSE"), []byte(webTreeSitter))
	nativeSuffix := "darwin-arm64"
	nativeLicensePath := "licenses/opentui-core-" + nativeSuffix + "-LICENSE"
	nativeAuthorsPath := "licenses/opentui-core-" + nativeSuffix + "-AUTHORS-LIBWEBP"
	nativePatentsPath := "licenses/opentui-core-" + nativeSuffix + "-PATENTS-LIBWEBP"
	writeFile(t, filepath.Join(root, filepath.FromSlash(nativeLicensePath)), []byte(nativeLicense))
	writeFile(t, filepath.Join(root, filepath.FromSlash(nativeAuthorsPath)), []byte(authorsBody))
	writeFile(t, filepath.Join(root, filepath.FromSlash(nativePatentsPath)), []byte(patentsBody))

	manifest := pkgbuild.Manifest{
		SchemaVersion:    pkgbuild.SchemaVersion,
		Product:          pkgbuild.ProductName,
		Channel:          channel,
		Maturity:         maturity,
		OS:               goos,
		Arch:             arch,
		Version:          "0.1.0-test",
		Commit:           "0123456789abcdef",
		BuildDate:        "2026-09-21T00:00:00Z",
		TestedNative:     testedNative,
		TestedOS:         "macOS 26.3.1",
		BunCompileTarget: pkgbuild.MustTarget(goos + "/" + arch).BunCompileTarget(),
		Toolchain: pkgbuild.Toolchain{
			Go:            "go1.25.0",
			Bun:           "1.3.14",
			OpenTUICore:   "0.5.11",
			OpenTUISolid:  "0.5.11",
			SolidJS:       "1.9.15",
			NativePackage: "0.5.11",
		},
		Executables: []pkgbuild.Executable{
			{Name: "sluice", Path: coreName, Checksum: checksumFile(t, root, coreName)},
			{Name: "router-tui", Path: tuiName, Checksum: checksumFile(t, root, tuiName)},
		},
		Licenses: pkgbuild.LicenseInventory{
			Project: pkgbuild.LicenseEntry{Name: pkgbuild.ProductName, Path: pkgbuild.LicenseFile, Checksum: checksumFile(t, root, pkgbuild.LicenseFile)},
			ThirdParty: []pkgbuild.LicenseEntry{
				{Name: "@opentui/core", Version: "0.5.11", Path: "licenses/opentui-core-LICENSE", Checksum: checksumFile(t, root, "licenses/opentui-core-LICENSE")},
				{Name: "@opentui/solid", Version: "0.5.11", Path: "licenses/opentui-solid-LICENSE", Checksum: checksumFile(t, root, "licenses/opentui-solid-LICENSE")},
				{Name: "solid-js", Version: "1.9.15", Path: "licenses/solid-js-LICENSE", Checksum: checksumFile(t, root, "licenses/solid-js-LICENSE")},
				{Name: "web-tree-sitter", Version: "0.25.10", Path: "licenses/web-tree-sitter-LICENSE", Checksum: checksumFile(t, root, "licenses/web-tree-sitter-LICENSE")},
				{Name: "@opentui/core-" + nativeSuffix, Version: "0.5.11", Path: nativeLicensePath, Checksum: checksumFile(t, root, nativeLicensePath)},
				{Name: "@opentui/core-" + nativeSuffix + ":AUTHORS-LIBWEBP", Version: "0.5.11", Path: nativeAuthorsPath, Checksum: checksumFile(t, root, nativeAuthorsPath)},
				{Name: "@opentui/core-" + nativeSuffix + ":PATENTS-LIBWEBP", Version: "0.5.11", Path: nativePatentsPath, Checksum: checksumFile(t, root, nativePatentsPath)},
			},
		},
		NativeResources: []pkgbuild.NativeResource{
			{
				Package:  "@opentui/core-" + nativeSuffix,
				Version:  "0.5.11",
				Path:     "node_modules/@opentui/core-" + nativeSuffix + "/libopentui.dylib",
				SHA256:   strings.Repeat("a", 64),
				Size:     5543392,
				Embedded: true,
			},
		},
	}
	blob, err := manifest.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, pkgbuild.ManifestFile), blob)
	writeChecksums(t, root)
}

// buildLegacyFixture rewrites a current fixture to the pre-rename schema-1
// package identity. It proves an extracted package built before the rename
// stays validatable while a new package never uses that Core name.
func buildLegacyFixture(t *testing.T, root string) {
	t.Helper()
	buildFixture(t, root, "darwin", "arm64", "primary", "PASS", true)
	if err := os.Rename(filepath.Join(root, "sluice"), filepath.Join(root, "router")); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, pkgbuild.ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	var manifest pkgbuild.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest.Product = "local-llm-router"
	manifest.Executables[0].Name = "router"
	manifest.Executables[0].Path = "router"
	manifest.Executables[0].Checksum = checksumFile(t, root, "router")
	blob, err := manifest.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, pkgbuild.ManifestFile), blob)
	writeChecksums(t, root)
}

func TestLegacyAndCurrentPackageIdentityNeverMix(t *testing.T) {
	legacy := t.TempDir()
	buildLegacyFixture(t, legacy)
	if err := pkgbuild.ValidateExtracted(legacy, requiredLicenses()); err != nil {
		t.Fatalf("a pre-rename extracted package must remain validatable: %v", err)
	}
	if err := pkgbuild.ValidatePackageFiles("darwin", []string{"router", "router-tui", "LICENSE", "manifest.json", "SHA256SUMS"}); err == nil {
		t.Fatal("a new package must carry the current Core name")
	}
	for _, change := range []func(*pkgbuild.Manifest){
		func(m *pkgbuild.Manifest) { m.Product = "local-llm-router" },
		func(m *pkgbuild.Manifest) { m.Executables[0].Name = "router"; m.Executables[0].Path = "router" },
	} {
		root := t.TempDir()
		buildFixture(t, root, "darwin", "arm64", "primary", "PASS", true)
		mutateManifest(t, root, change)
		if err := pkgbuild.ValidateExtracted(root, requiredLicenses()); err == nil {
			t.Fatal("a mixed legacy/current package identity must be rejected")
		}
	}
}

// TestPackageRequiresCoreAndTUI is the mandated RED: a darwin file set that
// lacks the TUI executable (and therefore any manifest native metadata) must
// not validate.
func TestPackageRequiresCoreAndTUI(t *testing.T) {
	files := []string{"sluice", "LICENSE"}
	if err := pkgbuild.ValidatePackageFiles("darwin", files); err == nil {
		t.Fatal("incomplete package must not be published")
	}
	complete := []string{"sluice", "router-tui", "LICENSE", "manifest.json", "SHA256SUMS"}
	if err := pkgbuild.ValidatePackageFiles("darwin", complete); err != nil {
		t.Fatalf("a complete darwin file set must validate: %v", err)
	}
}

func TestRequireHostTarget(t *testing.T) {
	target := pkgbuild.MustTarget("darwin/arm64")
	if err := pkgbuild.RequireHostTarget(target, "darwin", "arm64"); err != nil {
		t.Fatalf("matching host must be accepted: %v", err)
	}
	for _, host := range [][2]string{{"linux", "amd64"}, {"windows", "amd64"}, {"darwin", "amd64"}, {"linux", "arm64"}} {
		if err := pkgbuild.RequireHostTarget(target, host[0], host[1]); err == nil {
			t.Fatalf("host %s/%s must be rejected for %s", host[0], host[1], target)
		}
	}
}

func TestValidatePackageFilesRejections(t *testing.T) {
	base := []string{"sluice", "router-tui", "LICENSE", "manifest.json", "SHA256SUMS"}
	cases := []struct {
		name  string
		goos  string
		files []string
	}{
		{"missing-tui", "darwin", []string{"sluice", "LICENSE", "manifest.json", "SHA256SUMS"}},
		{"missing-core", "darwin", []string{"router-tui", "LICENSE", "manifest.json", "SHA256SUMS"}},
		{"missing-license", "darwin", []string{"sluice", "router-tui", "manifest.json", "SHA256SUMS"}},
		{"missing-manifest-metadata", "darwin", []string{"sluice", "router-tui", "LICENSE", "SHA256SUMS"}},
		{"missing-checksums", "darwin", []string{"sluice", "router-tui", "LICENSE", "manifest.json"}},
		{"wrong-suffix-darwin", "darwin", []string{"sluice.exe", "router-tui.exe", "LICENSE", "manifest.json", "SHA256SUMS"}},
		{"wrong-suffix-windows", "windows", []string{"sluice", "router-tui", "LICENSE", "manifest.json", "SHA256SUMS"}},
		{"duplicate", "darwin", append(append([]string{}, base...), "sluice")},
		{"absolute", "darwin", []string{"/etc/sluice", "router-tui", "LICENSE", "manifest.json", "SHA256SUMS"}},
		{"traversal", "darwin", []string{"../sluice", "router-tui", "LICENSE", "manifest.json", "SHA256SUMS"}},
		{"nested-traversal", "darwin", []string{"a/../../sluice", "router-tui", "LICENSE", "manifest.json", "SHA256SUMS"}},
		{"empty-member", "darwin", []string{"", "router-tui", "LICENSE", "manifest.json", "SHA256SUMS"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := pkgbuild.ValidatePackageFiles(tc.goos, tc.files); err == nil {
				t.Fatal("invalid file set must be rejected")
			}
		})
	}
	if err := pkgbuild.ValidatePackageFiles("windows", []string{"sluice.exe", "router-tui.exe", "LICENSE", "manifest.json", "SHA256SUMS"}); err != nil {
		t.Fatalf("complete windows file set must validate: %v", err)
	}
}

func TestTargetTuples(t *testing.T) {
	cases := []struct {
		text    string
		wantOS  string
		wantArc string
	}{
		{"darwin/arm64", "darwin", "arm64"},
		{"linux/amd64", "linux", "amd64"},
		{"windows/amd64", "windows", "amd64"},
	}
	for _, tc := range cases {
		target, err := pkgbuild.ParseTarget(tc.text)
		if err != nil {
			t.Fatalf("ParseTarget(%q): %v", tc.text, err)
		}
		if target.OS != tc.wantOS || target.Arch != tc.wantArc {
			t.Fatalf("ParseTarget(%q) = %s/%s", tc.text, target.OS, target.Arch)
		}
	}
	invalid := []string{"darwin/amd64", "linux/arm64", "windows/arm64", "linux/amd64/musl", "freebsd/amd64", "darwin", "///", "darwin/arm64 "}
	for _, text := range invalid {
		if _, err := pkgbuild.ParseTarget(text); err == nil {
			t.Fatalf("ParseTarget(%q) must be rejected", text)
		}
	}
	if got := pkgbuild.MustTarget("linux/amd64").ArchiveFormat(); got != "tar.gz" {
		t.Fatalf("linux archive format = %q", got)
	}
	if got := pkgbuild.MustTarget("windows/amd64").ArchiveFormat(); got != "zip" {
		t.Fatalf("windows archive format = %q", got)
	}
	if got := pkgbuild.MustTarget("darwin/arm64").NativePackageSuffix(); got != "darwin-arm64" {
		t.Fatalf("darwin native suffix = %q", got)
	}
	if got := pkgbuild.MustTarget("linux/amd64").NativePackageSuffix(); got != "linux-x64" {
		t.Fatalf("linux native suffix = %q", got)
	}
	if got := pkgbuild.MustTarget("windows/amd64").NativePackageSuffix(); got != "win32-x64" {
		t.Fatalf("windows native suffix = %q", got)
	}
}

func TestValidateExtractedHappyAndMutations(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*pkgbuild.Manifest)
		corrupt func(string)
	}{
		{"missing-tui-executable", func(m *pkgbuild.Manifest) {
			m.Executables = m.Executables[:1]
		}, nil},
		{"missing-core-executable", func(m *pkgbuild.Manifest) {
			m.Executables = m.Executables[1:]
		}, nil},
		{"core-hash-mismatch", func(m *pkgbuild.Manifest) {
			m.Executables[0].SHA256 = strings.Repeat("b", 64)
		}, nil},
		{"core-size-mismatch", func(m *pkgbuild.Manifest) {
			m.Executables[0].Size++
		}, nil},
		{"missing-project-license", func(m *pkgbuild.Manifest) {
			m.Licenses.Project.Path = ""
		}, nil},
		{"empty-third-party", func(m *pkgbuild.Manifest) {
			m.Licenses.ThirdParty = nil
		}, nil},
		{"unsafe-license-path", func(m *pkgbuild.Manifest) {
			m.Licenses.ThirdParty[0].Path = "../outside-LICENSE"
		}, nil},
		{"duplicate-license-path", func(m *pkgbuild.Manifest) {
			m.Licenses.ThirdParty[1].Path = m.Licenses.ThirdParty[0].Path
		}, nil},
		{"missing-native-metadata", func(m *pkgbuild.Manifest) {
			m.NativeResources = nil
		}, nil},
		{"native-package-wrong-target", func(m *pkgbuild.Manifest) {
			m.NativeResources[0].Package = "@opentui/core-linux-x64"
		}, nil},
		{"native-library-wrong-name", func(m *pkgbuild.Manifest) {
			m.NativeResources[0].Path = "node_modules/@opentui/core-darwin-arm64/libopentui.so"
		}, nil},
		{"bun-compile-target-wrong", func(m *pkgbuild.Manifest) {
			m.BunCompileTarget = "bun-linux-x64"
		}, nil},
		{"bun-compile-target-blank", func(m *pkgbuild.Manifest) {
			m.BunCompileTarget = ""
		}, nil},
		{"native-not-embedded", func(m *pkgbuild.Manifest) {
			m.NativeResources[0].Embedded = false
		}, nil},
		{"native-missing-hash", func(m *pkgbuild.Manifest) {
			m.NativeResources[0].SHA256 = ""
		}, nil},
		{"runtime-required", func(m *pkgbuild.Manifest) {
			m.RuntimeRequired = true
		}, nil},
		{"preview-mature-without-native-run", func(m *pkgbuild.Manifest) {
			m.Channel = "preview"
			m.Maturity = "PASS"
			m.TestedNative = false
		}, nil},
		{"pass-without-tested-os", func(m *pkgbuild.Manifest) {
			m.Maturity = "PASS"
			m.TestedNative = true
			m.TestedOS = ""
		}, nil},
		{"pass-with-blank-tested-os", func(m *pkgbuild.Manifest) {
			m.Maturity = "PASS"
			m.TestedNative = true
			m.TestedOS = "   "
		}, nil},
		{"unknown-channel", func(m *pkgbuild.Manifest) {
			m.Channel = "beta"
		}, nil},
		{"bad-maturity", func(m *pkgbuild.Manifest) {
			m.Maturity = "OK"
		}, nil},
		{"musl-libc", func(m *pkgbuild.Manifest) {
			m.Libc = "musl"
		}, nil},
		{"wrong-suffix", func(m *pkgbuild.Manifest) {
			m.OS = "windows"
			m.Arch = "amd64"
		}, nil},
		{"blank-version", func(m *pkgbuild.Manifest) {
			m.Version = ""
		}, nil},
		{"missing-toolchain-bun", func(m *pkgbuild.Manifest) {
			m.Toolchain.Bun = ""
		}, nil},
		{"license-bytes-mismatch", nil, func(root string) {
			writeFile(t, filepath.Join(root, "licenses", "opentui-core-LICENSE"), []byte("tampered"))
			writeChecksums(t, root)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			buildFixture(t, root, "darwin", "arm64", "primary", "PASS", true)
			if tc.mutate != nil {
				mutateManifest(t, root, tc.mutate)
			}
			if tc.corrupt != nil {
				tc.corrupt(root)
			}
			if err := pkgbuild.ValidateExtracted(root, requiredLicenses()); err == nil {
				t.Fatal("invalid package must be rejected")
			}
		})
	}

	root := t.TempDir()
	buildFixture(t, root, "darwin", "arm64", "primary", "PASS", true)
	if err := pkgbuild.ValidateExtracted(root, requiredLicenses()); err != nil {
		t.Fatalf("valid package must validate: %v", err)
	}

	// A provisional primary package with an explicit NOT_RUN maturity is honest
	// and must validate; only a PASS without a native run is rejected.
	provisional := t.TempDir()
	buildFixture(t, provisional, "darwin", "arm64", "primary", "NOT_RUN", false)
	if err := pkgbuild.ValidateExtracted(provisional, requiredLicenses()); err != nil {
		t.Fatalf("provisional primary NOT_RUN package must validate: %v", err)
	}

	// A preview package may be PASS only when a native run is recorded.
	previewPass := t.TempDir()
	buildFixture(t, previewPass, "darwin", "arm64", "preview", "PASS", true)
	if err := pkgbuild.ValidateExtracted(previewPass, requiredLicenses()); err != nil {
		t.Fatalf("natively tested preview PASS package must validate: %v", err)
	}
}

// writeChecksumsFiltered is writeChecksums with named members omitted, used to
// prove the checker requires every payload to be checksummed.
func writeChecksumsFiltered(t *testing.T, root string, drop func(rel string) bool) {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() == pkgbuild.ChecksumsFile {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if drop != nil && drop(rel) {
			return nil
		}
		files = append(files, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	var b strings.Builder
	for _, rel := range files {
		sum := checksumFile(t, root, rel)
		b.WriteString(sum.SHA256)
		b.WriteString("  ")
		b.WriteString(rel)
		b.WriteByte('\n')
	}
	writeFile(t, filepath.Join(root, pkgbuild.ChecksumsFile), []byte(b.String()))
}

// TestValidateExtractedTreeClosure proves the extracted tree must equal the
// checksum manifest, every non-manifest checksum must be declared by the
// manifest, and symlinks are rejected.
func TestValidateExtractedTreeClosure(t *testing.T) {
	newFixture := func(t *testing.T) string {
		t.Helper()
		root := t.TempDir()
		buildFixture(t, root, "darwin", "arm64", "primary", "PASS", true)
		return root
	}

	t.Run("unchecksummed-payload", func(t *testing.T) {
		root := newFixture(t)
		writeFile(t, filepath.Join(root, "rogue.bin"), []byte("rogue"))
		if err := pkgbuild.ValidateExtracted(root, requiredLicenses()); err == nil {
			t.Fatal("an unchecksummed payload must be rejected")
		}
	})

	t.Run("checksummed-but-unmanifested-payload", func(t *testing.T) {
		root := newFixture(t)
		writeFile(t, filepath.Join(root, "rogue.bin"), []byte("rogue"))
		writeChecksums(t, root)
		if err := pkgbuild.ValidateExtracted(root, requiredLicenses()); err == nil {
			t.Fatal("a checksummed but unmanifested payload must be rejected")
		}
	})

	t.Run("manifest-not-checksummed", func(t *testing.T) {
		root := newFixture(t)
		writeChecksumsFiltered(t, root, func(rel string) bool { return rel == pkgbuild.ManifestFile })
		if err := pkgbuild.ValidateExtracted(root, requiredLicenses()); err == nil {
			t.Fatal("an unchecksummed manifest must be rejected")
		}
	})

	t.Run("symlink-in-tree", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation needs privileges; native check is NOT_RUN on this host")
		}
		root := newFixture(t)
		if err := os.Symlink("sluice", filepath.Join(root, "router-link")); err != nil {
			t.Fatal(err)
		}
		if err := pkgbuild.ValidateExtracted(root, requiredLicenses()); err == nil {
			t.Fatal("a symlink member must be rejected")
		}
	})
}

func TestValidateExtractedChecksumTamper(t *testing.T) {
	root := t.TempDir()
	buildFixture(t, root, "darwin", "arm64", "primary", "PASS", true)
	// Tamper the SHA256SUMS file itself: the recomputed hash of router no longer
	// matches the file bytes.
	sums, err := os.ReadFile(filepath.Join(root, pkgbuild.ChecksumsFile))
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(sums), checksumFile(t, root, "sluice").SHA256, strings.Repeat("c", 64), 1)
	writeFile(t, filepath.Join(root, pkgbuild.ChecksumsFile), []byte(tampered))
	if err := pkgbuild.ValidateExtracted(root, requiredLicenses()); err == nil {
		t.Fatal("a tampered checksum manifest must be rejected")
	}
}

func TestArchiveRoundTripTarGzAndZip(t *testing.T) {
	entries := []pkgbuild.Entry{
		{Name: "sluice", Mode: 0o755, Data: []byte("core")},
		{Name: "router-tui", Mode: 0o755, Data: []byte("tui")},
		{Name: "LICENSE", Mode: 0o644, Data: []byte(licenseBody)},
		{Name: "licenses/opentui-core-LICENSE", Mode: 0o644, Data: []byte(coreLicense)},
	}
	for _, format := range []string{"tar.gz", "zip"} {
		t.Run(format, func(t *testing.T) {
			var first, second bytes.Buffer
			write := func(w io.Writer) {
				var err error
				if format == "tar.gz" {
					err = pkgbuild.WriteTarGz(w, "sluice-test", entries, time.Unix(0, 0).UTC())
				} else {
					err = pkgbuild.WriteZip(w, "sluice-test", entries, time.Unix(0, 0).UTC())
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			write(&first)
			write(&second)
			if !bytes.Equal(first.Bytes(), second.Bytes()) {
				t.Fatalf("%s archive is not deterministic", format)
			}

			archivePath := filepath.Join(t.TempDir(), "pkg."+format)
			if err := os.WriteFile(archivePath, first.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
			members, err := pkgbuild.ListArchive(archivePath)
			if err != nil {
				t.Fatal(err)
			}
			if len(members) != len(entries) {
				t.Fatalf("members = %d, want %d", len(members), len(entries))
			}
			for _, member := range members {
				if member.Symlink {
					t.Fatalf("archive member %q must not be a symlink", member.Name)
				}
				if !strings.HasPrefix(member.Name, "sluice-test/") {
					t.Fatalf("member %q is not under the top-level directory", member.Name)
				}
			}
			dest := t.TempDir()
			if err := pkgbuild.ExtractArchive(archivePath, dest); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(dest, "sluice-test", "sluice"))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != "core" {
				t.Fatalf("extracted router = %q", got)
			}
			if _, err := pkgbuild.ListArchive(filepath.Join(dest, "missing.tar.gz")); err == nil {
				t.Fatal("listing a missing archive must fail")
			}
		})
	}
}

func TestArchiveRejectsUnsafeAndDuplicateEntries(t *testing.T) {
	cases := []pkgbuild.Entry{
		{Name: "../evil", Mode: 0o644, Data: []byte("x")},
		{Name: "/etc/evil", Mode: 0o644, Data: []byte("x")},
		{Name: "a/../../evil", Mode: 0o644, Data: []byte("x")},
	}
	for _, entry := range cases {
		var buf bytes.Buffer
		if err := pkgbuild.WriteTarGz(&buf, "root", []pkgbuild.Entry{entry}, time.Unix(0, 0)); err == nil {
			t.Fatalf("unsafe entry %q must be rejected", entry.Name)
		}
	}
	duplicate := []pkgbuild.Entry{
		{Name: "sluice", Mode: 0o755, Data: []byte("a")},
		{Name: "sluice", Mode: 0o755, Data: []byte("b")},
	}
	var buf bytes.Buffer
	if err := pkgbuild.WriteTarGz(&buf, "root", duplicate, time.Unix(0, 0)); err == nil {
		t.Fatal("duplicate archive entries must be rejected")
	}
}

// TestListArchiveRejectsTraversal proves the reader rejects a hostile archive
// that the writer would never produce.
func TestListArchiveRejectsTraversal(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "../evil", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "hostile.tar.gz")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := pkgbuild.ListArchive(path); err == nil {
		t.Fatal("a traversal member must be rejected on read")
	}
	dest := t.TempDir()
	if err := pkgbuild.ExtractArchive(path, dest); err == nil {
		t.Fatal("a traversal member must be rejected on extract")
	}
}

// TestWindowsSmokeHelperUsesAllowlistedPath pins that the Windows helper uses
// an allowlisted system PATH that proves Bun/Node/Go are gone (not a substring
// filter).
func TestWindowsSmokeHelperUsesAllowlistedPath(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	ps, err := os.ReadFile(filepath.Join(root, "scripts", "smoke", "package-smoke.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	psText := string(ps)
	for _, needle := range []string{"System32", "Get-Command", "'bun', 'node', 'go'"} {
		if !strings.Contains(psText, needle) {
			t.Fatalf("windows smoke helper must contain %q", needle)
		}
	}
	if strings.Contains(psText, `go\bin`) {
		t.Fatal("windows smoke helper must not rely on a substring PATH filter")
	}
}

// TestWorkflowsPreparePrivacyOptInBeforeUnixSmoke pins the caller contract for
// the account-container write: every unix package-smoke.sh invocation must be
// preceded by the shared one-time opt-in preflight, and a workflow that could
// run on a self-hosted or unknown runner must refuse before that write. This is
// a structural guard over every workflow; no current workflow runs the smoke.
func TestWorkflowsPreparePrivacyOptInBeforeUnixSmoke(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	workflows, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(workflows) == 0 {
		t.Fatal("no workflows found")
	}
	for _, path := range workflows {
		name := filepath.Base(path)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.ReplaceAll(string(raw), "\r\n", "\n")
		smoke := "scripts/smoke/package-smoke.sh"
		first := strings.Index(text, smoke)
		if first < 0 {
			// No unix package smoke, so no account-container write and no
			// opt-in to prepare.
			continue
		}
		prep := strings.Index(text, "- name: Prepare one-time privacy opt-in (unix)")
		if prep < 0 || prep > first {
			t.Fatalf("%s must prepare the one-time privacy opt-in before the first unix smoke", name)
		}
		stepEnd := strings.Index(text[prep:], "\n      - name:")
		if stepEnd < 0 {
			t.Fatalf("%s privacy opt-in step is unbounded", name)
		}
		step := text[prep : prep+stepEnd]
		if strings.Index(text[prep+stepEnd:], smoke) < 0 {
			t.Fatalf("%s must invoke the unix smoke after the privacy opt-in step", name)
		}
		for _, needle := range []string{
			`"${RUNNER_ENVIRONMENT:-}" != "github-hosted"`,
			`"${GITHUB_ACTIONS:-}" != "true"`,
			`--preflight-optin`,
			`ROUTER_SMOKE_PRIVACY_VM_OPTIN=1`,
			`ROUTER_SMOKE_SOURCE_IDENTITY="$SOURCE_IDENTITY"`,
			`>> "$GITHUB_ENV"`,
		} {
			if !strings.Contains(step, needle) {
				t.Fatalf("%s privacy opt-in step missing %q", name, needle)
			}
		}
	}
}

// TestWindowsSmokeCleanupAndCJKPaths pins the Windows smoke's cleanup and path
// contract that cannot be executed on this host: it must run the packaged EXEs
// under a space+CJK root, bound the supervisor wait and fail explicitly if a Job
// survives, recursively remove the generated state/run root, quote Start-Process
// arguments, and emit SMOKE_PASS only after cleanup. The Unix helper must also
// exercise a space+CJK run root. This is a structural guard, not a substitute
// for a native Windows run (which stays NOT_RUN).
func TestWindowsSmokeCleanupAndCJKPaths(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "scripts", "smoke", "package-smoke.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)

	// The actual extraction/run/config/state root contains a space and CJK.
	if !strings.Contains(text, "router package 测试") {
		t.Fatal("windows smoke must extract and run under a space+CJK root")
	}
	// The bounded wait must be checked, never discarded.
	if !strings.Contains(text, "WaitForExit") {
		t.Fatal("windows smoke must bound the Core exit wait")
	}
	if strings.Contains(text, "WaitForExit(30000) | Out-Null") {
		t.Fatal("windows smoke must not discard the WaitForExit result")
	}
	if !strings.Contains(text, "if (-not $Process.WaitForExit($waitMilliseconds))") ||
		!strings.Contains(text, "$Process.ExitCode -ne 0") {
		t.Fatal("windows smoke must positively confirm the Job supervisor zero exit")
	}
	// The generated run root is removed recursively in the outer finally.
	if !strings.Contains(text, "Remove-Item -Recurse -Force -LiteralPath $run") {
		t.Fatal("windows smoke must recursively remove its generated run root")
	}
	// SMOKE_PASS is emitted only after cleanup.
	if strings.Index(text, "SMOKE_PASS") < strings.Index(text, "Remove-Item -Recurse -Force -LiteralPath $run") {
		t.Fatal("windows smoke must not emit SMOKE_PASS before cleanup")
	}
	// Start-Process arguments with paths must be quoted.
	if !strings.Contains(text, "function Quote-Arg") || !strings.Contains(text, "Quote-Arg $cfgPath") {
		t.Fatal("windows smoke must quote space-containing Start-Process arguments")
	}
	// The Unix helper exercises a space+CJK run root too.
	unixRaw, err := os.ReadFile(filepath.Join(root, "scripts", "smoke", "package-smoke.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unixRaw), "router package 测试") {
		t.Fatal("unix smoke must extract and run under a space+CJK root")
	}
}

// Ready Core is observable only after the Job supervisor assigned, armed its
// watchdog and resumed the worker. Before readiness the pre-launch clock must
// still bound failed setup; after readiness a fresh 320s wait must outlast the
// supervisor's 300s watchdog plus cleanup grace for EACH Core launch.
func TestWindowsSmokeSupervisorWaitStartsAfterEachHealthReady(t *testing.T) {
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.ps1")
	if err != nil {
		t.Fatal(err)
	}
	ps := string(raw)
	for _, tc := range []struct {
		name, clock, process, health, ready, status, stop string
	}{
		{"first", "$serveClock", "$serve", "$health.ready", `if (-not $ready) { throw "health never became ready" }`,
			`Write-Output "== packaged router status --json`, "Stop-OwnedCore -Process $serve -Attempted $serveAttempted"},
		{"reopened", "$serveReopenClock", "$serveReopen", "$reopenHealth.ready", `if (-not $reopenReady) { throw "reopened Core health never became ready" }`,
			`Write-Output "== reopened packaged router status --json`, "Stop-OwnedCore -Process $serveReopen -Attempted $serveReopenAttempted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := strings.Index(ps, tc.clock+" = [System.Diagnostics.Stopwatch]::StartNew()")
			launch := strings.Index(ps, tc.process+" = Start-Process -FilePath $consoleHelper")
			health := strings.Index(ps, tc.health)
			ready := strings.Index(ps, tc.ready)
			reset := strings.Index(ps, tc.clock+".Restart()")
			status := strings.Index(ps, tc.status)
			stop := strings.Index(ps, tc.stop)
			if start < 0 || launch <= start || health <= launch || ready <= health ||
				reset <= ready || status <= reset || stop <= status ||
				strings.Count(ps, tc.clock+".Restart()") != 1 {
				t.Fatalf("%s: start before launch, restart only after its ready guard and before checks/stop: start=%d launch=%d health=%d ready=%d reset=%d status=%d stop=%d",
					tc.name, start, launch, health, ready, reset, status, stop)
			}
		})
	}
}

// matchBraces returns the content between the brace at openIdx and its matching
// close brace, plus the index just after that close brace.
func matchBraces(text string, openIdx int) (string, int, bool) {
	if openIdx >= len(text) || text[openIdx] != '{' {
		return "", 0, false
	}
	depth := 0
	for i := openIdx; i < len(text); i++ {
		switch text[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return text[openIdx+1 : i], i + 1, true
			}
		}
	}
	return "", 0, false
}

// finallyBlockContaining finds the first PowerShell `} finally {` block whose
// brace-matched body contains needle. It returns the body and the body's end
// index (relative to text), so callers can assert ordering inside the block.
func finallyBlockContaining(text, needle string) (body string, end int, ok bool) {
	for from := 0; ; {
		idx := strings.Index(text[from:], "} finally {")
		if idx < 0 {
			return "", 0, false
		}
		idx += from
		brace := strings.Index(text[idx:], "{")
		if brace < 0 {
			return "", 0, false
		}
		block, blockEnd, matched := matchBraces(text, idx+brace)
		if !matched {
			return "", 0, false
		}
		if strings.Contains(block, needle) {
			return block, blockEnd, true
		}
		from = blockEnd
	}
}

// TestWindowsSmokeCleanupOrdering validates the enclosure and order of the
// Windows cleanup, not just token presence: the run-root removal must sit in an
// inner finally inside the Core-owning finally, no throw may precede it, and the
// primary smoke error must be preserved over a stop/wait timeout.
func TestWindowsSmokeCleanupOrdering(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "scripts", "smoke", "package-smoke.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)

	outer, _, ok := finallyBlockContaining(text, "$serve")
	if !ok {
		t.Fatal("windows smoke must have a cleanup finally that owns the Core child")
	}
	_, innerEnd, ok := finallyBlockContaining(outer, "Remove-Item -Recurse -Force -LiteralPath $run")
	if !ok {
		t.Fatal("the Core cleanup finally must contain an inner finally that removes the run root")
	}
	// A throw before the inner finally completes can skip secret cleanup.
	for i := 0; ; {
		idx := strings.Index(outer[i:], "throw ")
		if idx < 0 {
			break
		}
		idx += i
		if idx < innerEnd {
			t.Fatalf("a throw before run-root removal can skip secret cleanup: %q", outer[idx:])
		}
		i = idx + len("throw ")
	}
	// The most useful error is preserved: primary smoke failure over stop timeout.
	if !strings.Contains(outer, "$primaryError") || !strings.Contains(outer, "throw $primaryError") {
		t.Fatal("windows smoke must preserve the primary smoke error over a cleanup timeout")
	}
	if !strings.Contains(outer, "$stopError") || !strings.Contains(outer, "throw $stopError") {
		t.Fatal("windows smoke must capture the stop/wait failure and throw it only after cleanup")
	}
}

// TestWindowsSmokeRestoresProcessPath proves the Windows smoke captures the
// caller's process PATH before its first overwrite and restores it
// unconditionally in the existing outermost cleanup finally, after the
// owned-process and run-root cleanup. The restoration must not be nested in the
// owned-process guard and must not change the primary/stop/cleanup error
// precedence. This is a brace-aware structural guard, not a token-presence
// check.
func TestWindowsSmokeRestoresProcessPath(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "scripts", "smoke", "package-smoke.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)

	// The original process PATH must be captured before the artifact PATH
	// overwrite that strips the development runtimes.
	captureIdx := strings.Index(text, `$originalPath = [Environment]::GetEnvironmentVariable('PATH'`)
	if captureIdx < 0 {
		t.Fatal("windows smoke must capture the caller's original process PATH")
	}
	overwriteIdx := strings.Index(text, `$env:PATH = ($systemPath -join ';')`)
	if overwriteIdx < 0 {
		t.Fatal("windows smoke must strip PATH for the artifact run")
	}
	if captureIdx > overwriteIdx {
		t.Fatal("the original PATH capture must precede the first PATH overwrite")
	}

	// The restoration must live in the outermost cleanup finally that owns the
	// Core child and removes the run root, after that removal.
	outer, outerEnd, ok := finallyBlockContaining(text, "$serve")
	if !ok {
		t.Fatal("windows smoke must have an outermost cleanup finally that owns the Core child")
	}
	restoreNeedle := `[Environment]::SetEnvironmentVariable('PATH', $originalPath`
	restoreIdx := strings.Index(outer, restoreNeedle)
	if restoreIdx < 0 {
		t.Fatal("the outermost cleanup finally must restore the original process PATH")
	}
	removeIdx := strings.Index(outer, "Remove-Item -Recurse -Force -LiteralPath $run")
	if removeIdx < 0 || removeIdx > restoreIdx {
		t.Fatal("the original PATH must be restored after the run-root removal")
	}

	// The restoration must be unconditional, not nested in the owned-process
	// guard.
	serveStop := strings.Index(outer, "Stop-OwnedCore -Process $serve -Attempted $serveAttempted")
	if serveStop < 0 {
		t.Fatal("the cleanup finally must check attempted owned Core launches")
	}
	if restoreIdx <= serveStop {
		t.Fatal("the original PATH restore must follow observer cleanup")
	}

	// The finally must enclose all later launch and health work, and SMOKE_PASS
	// must only be emitted after it.
	healthIdx := strings.Index(text, "== health still succeeds after both TUI self-tests exit ==")
	launchIdx := strings.LastIndex(text, "Start-Process")
	if healthIdx < 0 || launchIdx < 0 || outerEnd <= healthIdx || outerEnd <= launchIdx {
		t.Fatal("the outer cleanup finally must enclose all launch and health work")
	}
	smokeIdx := strings.Index(text, "SMOKE_PASS")
	if smokeIdx < outerEnd {
		t.Fatal("SMOKE_PASS must be emitted only after the outer cleanup finally")
	}

	// Error precedence must stay primary > stop > cleanup > path restoration.
	precedence := []string{"throw $primaryError", "throw $stopError", "throw $cleanupError", "throw $pathError"}
	previous := -1
	for _, needle := range precedence {
		idx := strings.Index(outer, needle)
		if idx < 0 {
			t.Fatalf("the cleanup finally must preserve %q precedence", needle)
		}
		if idx < previous {
			t.Fatalf("cleanup error precedence is wrong at %q", needle)
		}
		previous = idx
	}
}

// TestWindowsSmokeUniqueRunDirAndIndependentObserverCleanup pins the two Windows
// safety fixes: the run root is unique per invocation (a fixed shared name was
// recursively pre-deleted, which could destroy unrelated work), it is removed
// only when this run created it, and each owned observer is stopped in its own
// try/catch so a failure stopping the first can never leave the second alive.
// This is a deterministic structural guard; the native Windows CI run executes
// the cleanup behavior via TestPowerShellSmokeIndependentObserverCleanup.
func TestWindowsSmokeUniqueRunDirAndIndependentObserverCleanup(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "scripts", "smoke", "package-smoke.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	ps := string(raw)

	// Unique run root under RUNNER_TEMP/TEMP with the space+CJK shape kept, an
	// occupied path fails closed, and the old fixed shared name is gone.
	for _, needle := range []string{
		`Join-Path $base ("router package 测试 " + [Guid]::NewGuid().ToString('N'))`,
		"package smoke run directory already exists",
		"$runCreated = $true",
	} {
		if !strings.Contains(ps, needle) {
			t.Fatalf("windows smoke unique run root missing %q", needle)
		}
	}
	if strings.Contains(ps, `$run = Join-Path $base "router package 测试"`) {
		t.Fatal("windows smoke must not use a fixed shared run directory")
	}
	// The run root is recursively removed exactly once, and only by cleanup
	// after this run created it.
	if got := strings.Count(ps, "Remove-Item -Recurse -Force -LiteralPath $run"); got != 1 {
		t.Fatalf("windows smoke must remove the run root exactly once, got %d", got)
	}
	if !strings.Contains(ps, "if ($runCreated -and (Test-Path -LiteralPath $run))") {
		t.Fatal("windows smoke must only remove a run root it created")
	}

	// Each observer has its own stop failure capture.
	for _, needle := range []string{
		"failed to stop router serve: clean Core exit unconfirmed",
		"failed to stop reopened router serve: clean Core exit unconfirmed",
	} {
		if !strings.Contains(ps, needle) {
			t.Fatalf("windows smoke cleanup missing independent observer stop %q", needle)
		}
	}
	// Clean observer AND Core-child exit must gate removal of the secret root.
	for _, needle := range []string{
		"function Stop-OwnedCore",
		"$cleanExitsConfirmed = -not ($serveStopFailed -or $serveReopenStopFailed)",
		"$cleanExitsConfirmed = $false",
		"owned process exit unconfirmed; protected run root retained",
	} {
		if !strings.Contains(ps, needle) {
			t.Fatalf("windows smoke cleanup missing bounded termination guard %q", needle)
		}
	}
	guardIdx, removeIdx := windowsSmokeRootDeletionGuard(ps)
	if guardIdx < 0 || removeIdx < 0 || guardIdx > removeIdx {
		t.Fatal("windows smoke must only remove the run root after confirming observer termination")
	}
	// The native Windows test executes this exact helper; it must be extractable
	// and brace-balanced here on any host.
	if _, err := extractPowerShellFunction(ps, "Stop-OwnedCore"); err != nil {
		t.Fatalf("bounded termination helper must be extractable: %v", err)
	}
	// The reopened-observer catch must sit after the first observer's catch, so
	// the second stop is attempted even when the first throws.
	outer, _, ok := finallyBlockContaining(ps, "$serveReopen")
	if !ok {
		t.Fatal("windows smoke cleanup finally must own the reopened observer")
	}
	firstCatch := strings.Index(outer, "failed to stop router serve: clean Core exit unconfirmed")
	reopenCatch := strings.Index(outer, "failed to stop reopened router serve: clean Core exit unconfirmed")
	if firstCatch < 0 || reopenCatch < firstCatch {
		t.Fatal("windows smoke must catch the reopened observer stop after the first")
	}
	for _, forbidden := range []string{"Invoke-OwnedTaskkill", "taskkill.exe", "Get-Process", ".Kill($true)", "'/PID'", "'/T'", "'/F'"} {
		if strings.Contains(ps, forbidden) {
			t.Fatalf("Windows smoke must not use PID-tree cleanup: %q", forbidden)
		}
	}
	if !strings.Contains(ps, "if (-not $Process.HasExited)") ||
		!strings.Contains(ps, "$controlCleanConfirmed") ||
		guardIdx < 0 {
		t.Fatal("Core/TUI Job supervisors and exact control handle must all be proven clean before run-root removal")
	}
}

// windowsSmokeRootDeletionGuard locates the multiline clean-exit predicate and
// the single root-removal statement in package-smoke.ps1. A Windows checkout
// with autocrlf rewrites the script to CRLF, and the script is not LF-pinned in
// .gitattributes, so the predicate must be matched against an LF-normalized copy.
func windowsSmokeRootDeletionGuard(ps string) (guardIdx, removeIdx int) {
	ps = strings.ReplaceAll(ps, "\r\n", "\n")
	const guard = "if ($cleanExitsConfirmed -and $controlCleanConfirmed -and -not $controlStopFailed -and -not $script:statusStopFailed -and\n" +
		"            (-not $tuiAttempted -or $tuiCleanConfirmed)) {"
	return strings.Index(ps, guard), strings.Index(ps, "Remove-Item -Recurse -Force -LiteralPath $run")
}

// TestWindowsSmokeRootDeletionGuardCRLF proves the multiline root-deletion
// predicate is located after newline normalization, so a Windows autocrlf
// checkout (CRLF) cannot silently disable the safety guard. Both newline forms
// must yield identical offsets; without the normalization the CRLF form returns
// -1 and the guard fails closed.
func TestWindowsSmokeRootDeletionGuardCRLF(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "scripts", "smoke", "package-smoke.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	lf := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lfGuard, lfRemove := windowsSmokeRootDeletionGuard(lf)
	if lfGuard < 0 || lfRemove < 0 || lfGuard > lfRemove {
		t.Fatalf("LF checkout must locate the root-deletion predicate: guard=%d remove=%d", lfGuard, lfRemove)
	}
	crlf := strings.ReplaceAll(lf, "\n", "\r\n")
	crlfGuard, crlfRemove := windowsSmokeRootDeletionGuard(crlf)
	if crlfGuard != lfGuard || crlfRemove != lfRemove {
		t.Fatalf("CRLF checkout changed the root-deletion predicate: guard=%d/%d remove=%d/%d",
			lfGuard, crlfGuard, lfRemove, crlfRemove)
	}
}

// TestPackageSmokeReopensFromSameState pins the close/reopen gate in both native
// package smokes. The previous helpers stopped Core and never started it again,
// so a package could report green while its private state, config or lock was
// unrecoverable after a restart. After the first clean stop each helper must
// start the packaged Core again from the same extracted archive, config and
// private state and prove health, status --json, an authenticated /v1/models
// with the originally generated data token, and a clean second stop before the
// terminal recovery markers and SMOKE_PASS. This is a deterministic structural
// guard; the native Mac run (and the eventual Windows CI run) execute it for
// real. A static marker alone is not claimed as native proof.
func TestPackageSmokeReopensFromSameState(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	shRaw, err := os.ReadFile(filepath.Join(root, "scripts", "smoke", "package-smoke.sh"))
	if err != nil {
		t.Fatal(err)
	}
	sh := string(shRaw)
	// The owned PID must be the interpreter itself, not a background shell
	// function whose termination could orphan its child and hold the next bind.
	for _, needle := range []string{`env -i PATH="$STRIPPED" HOME="$WORK/home" "$PYTHON" "$WORK/http_probe.py" --fake-upstreams "$WORK" >"$WORK/fake.log" 2>&1 &`, `FAKE_PID=$!`, `kill "$FAKE_PID"`, `wait "$FAKE_PID"`} {
		if !strings.Contains(sh, needle) {
			t.Fatal("synthetic upstream ownership wiring missing", needle)
		}
	}
	if strings.Contains(sh, `clean_python "$WORK/http_probe.py" --fake-upstreams "$WORK" >"$WORK/fake.log" 2>&1 &`) {
		t.Fatal("background function does not own interpreter PID")
	}
	shReopen := strings.Index(sh, "== reopen")
	if shReopen < 0 {
		t.Fatal("unix smoke must reopen the packaged Core after the first clean stop")
	}
	shTail := sh[shReopen:]
	for _, needle := range []string{
		"serve-reopen.log",
		"SERVE_REOPEN=$!",
		"stop_reopen()",
		`trap 'stop_reopen; cleanup' EXIT`,
		`env -i PATH="$STRIPPED" HOME="$WORK/home" SMOKE_A_KEY="smoke-a" SMOKE_B_KEY="smoke-b" "$ROOT/sluice"`,
		"health-reopen.json",
		"status-reopen.json",
		"models-reopen.json",
		`"$PRIVACY_STATE/data-token"`,
		"did not reuse the original data token",
		"reopened router serve did not stop cleanly",
	} {
		if !strings.Contains(shTail, needle) {
			t.Fatalf("unix reopen gate missing %q", needle)
		}
	}
	// The reopened Core must be stopped cleanly and only then may the helper
	// reach the existing terminal recovery markers and SMOKE_PASS.
	stopIdx := strings.Index(sh, "== reopened clean stop ==")
	restoreIdx := strings.Index(sh, "== terminal restore markers ==")
	passIdx := strings.Index(sh, "SMOKE_PASS")
	if stopIdx < 0 || restoreIdx <= stopIdx || passIdx < restoreIdx {
		t.Fatalf("unix reopen ordering wrong: stop=%d restore=%d pass=%d", stopIdx, restoreIdx, passIdx)
	}
	// The gate must be real: a second authenticated /v1/models 200 against the
	// same state token, and a second status --json, not only the pre-stop pair.
	if got := strings.Count(sh, `"http://127.0.0.1:18787/v1/models" 200`); got < 2 {
		t.Fatalf("unix smoke must authenticate /v1/models before and after the reopen, got %d", got)
	}
	if got := strings.Count(sh, `--state-dir "$PRIVACY_STATE" status --json`); got < 2 {
		t.Fatalf("unix smoke must check status --json before and after the reopen, got %d", got)
	}

	psRaw, err := os.ReadFile(filepath.Join(root, "scripts", "smoke", "package-smoke.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	ps := string(psRaw)
	psReopen := strings.Index(ps, "== reopen")
	if psReopen < 0 {
		t.Fatal("windows smoke must reopen the packaged Core after the first clean stop")
	}
	psTail := ps[psReopen:]
	for _, needle := range []string{
		"$serveReopen = Start-Process -FilePath $consoleHelper",
		"reopened Core health never became ready",
		"reopened packaged router status --json",
		"reopened authenticated GET /v1/models",
		"$reopenDataToken -cne $dataToken",
		"reopened Core Ctrl+Break clean shutdown",
		"Stop-OwnedCore -Process $serveReopen",
		"reopened Core supervisor clean Job exit unconfirmed",
		"-LogPath (Join-Path $run 'serve-reopen.out')",
	} {
		if !strings.Contains(psTail, needle) {
			t.Fatalf("windows reopen gate missing %q", needle)
		}
	}
	// stopFile must be cleared before the second observer starts, otherwise the
	// reopened Core would receive Ctrl+Break immediately.
	clearIdx := strings.Index(psTail, "Remove-Item -LiteralPath $stopFile")
	startIdx := strings.Index(psTail, "$serveReopen = Start-Process")
	if clearIdx < 0 || startIdx < 0 || clearIdx > startIdx {
		t.Fatalf("windows smoke must clear stopFile before the second start: clear=%d start=%d", clearIdx, startIdx)
	}
	// The existing cleanup finally must own the reopened observer as well as the
	// first one, so a failed reopen cannot leak the process or its secrets.
	if _, _, ok := finallyBlockContaining(ps, "$serveReopen"); !ok {
		t.Fatal("windows cleanup finally must own the reopened Core observer")
	}
	if !strings.Contains(psTail, "Assert-API3Status $reopenStatusRaw c 3") || !strings.Contains(ps, "$s.GetProperty('data_state').GetString() -cne 'ready'") {
		t.Fatal("windows smoke must require reopened status data_state ready")
	}
}

// TestUnixSmokeBoundsCoreStopAndRedactsLogs pins the two Unix smoke safety
// fixes: both the first and the reopened Core are stopped with a bounded
// TERM->KILL on the owned pid only, so a hung Core can never hold the
// generated-secret run root until the CI timeout, and a readiness failure never
// echoes raw Core output (which is unredacted and could carry a token). The
// helper must stay bash 3.2/BSD compatible (no GNU timeout, no `wait -n`).
func TestUnixSmokeBoundsCoreStopAndRedactsLogs(t *testing.T) {
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.sh")
	if err != nil {
		t.Fatal(err)
	}
	sh := string(raw)

	for _, needle := range []string{
		"STOP_BOUND_TICKS=150",
		"stop_owned() {",
		`kill -KILL "$stop_owned_pid"`,
		"STOP_STATUS=137",
		"STOP_TIMED_OUT=1",
		`stop_serve() { stop_owned "$SERVE"; }`,
		`stop_reopen() { stop_owned "$SERVE_REOPEN"; }`,
		`stop_owned "$SERVE"`,
		`stop_owned "$SERVE_REOPEN"`,
		"package-smoke: router serve ignored SIGTERM and was killed after the bound",
		"package-smoke: reopened router serve ignored SIGTERM and was killed after the bound",
	} {
		if !strings.Contains(sh, needle) {
			t.Fatalf("unix smoke bounded stop missing %q", needle)
		}
	}
	// No unbounded wait on either owned Core, no runtime-specific timer and no
	// loose environment knob that could disable or extend the bound.
	for _, forbidden := range []string{
		`wait "$SERVE"`,
		`wait "$SERVE_REOPEN"`,
		"wait -n",
		"timeout ",
		"ROUTER_SMOKE_STOP_TICKS",
	} {
		if strings.Contains(sh, forbidden) {
			t.Fatalf("unix smoke must not contain %q", forbidden)
		}
	}
	// The forced-kill branch must return without waiting on a child that a
	// SIGKILL cannot reap (uninterruptible sleep would still block cleanup).
	helper, err := extractUnixStopOwned(sh)
	if err != nil {
		t.Fatal(err)
	}
	killIdx := strings.Index(helper, `kill -KILL "$stop_owned_pid"`)
	if killIdx < 0 {
		t.Fatal("stop_owned forced-kill branch not found")
	}
	retIdx := strings.Index(helper[killIdx:], "return 0")
	if retIdx < 0 {
		t.Fatal("stop_owned forced-kill branch return not found")
	}
	if branch := helper[killIdx : killIdx+retIdx]; strings.Contains(branch, "wait ") {
		t.Fatal("stop_owned must not wait after the forced kill")
	}
	// A readiness failure must never dump raw Core output.
	for _, forbidden := range []string{
		`cat "$WORK/serve.log"`,
		`cat "$WORK/serve-reopen.log"`,
	} {
		if strings.Contains(sh, forbidden) {
			t.Fatalf("unix smoke must not echo raw Core output: %q", forbidden)
		}
	}
	// The fixed diagnostics stay.
	for _, needle := range []string{
		"package-smoke: health never became ready",
		"package-smoke: reopened Core health never became ready",
	} {
		if !strings.Contains(sh, needle) {
			t.Fatalf("unix smoke must keep its fixed readiness diagnostic %q", needle)
		}
	}
}

// extractUnixStopOwned returns the embedded bounded-stop helper from
// package-smoke.sh. A Windows checkout with autocrlf rewrites the script to
// CRLF, so the extraction is performed on an LF-normalized copy; the extracted
// body is unchanged.
func extractUnixStopOwned(sh string) (string, error) {
	sh = strings.ReplaceAll(sh, "\r\n", "\n")
	const marker = "stop_owned() {"
	start := strings.Index(sh, marker)
	if start < 0 {
		return "", errors.New("stop_owned helper not found")
	}
	brace := strings.Index(sh[start:], "{")
	if brace < 0 {
		return "", errors.New("stop_owned helper body missing")
	}
	body, _, ok := matchBraces(sh, start+brace)
	if !ok {
		return "", errors.New("stop_owned helper body is unbalanced")
	}
	return marker + body + "}", nil
}

// unixStopOwnedHelper returns the bounded-stop helper extracted from the real
// package-smoke.sh, skipping the test where a POSIX bash cannot execute it.
func unixStopOwnedHelper(t *testing.T) (bash, helper string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("NOT_RUN: requires a POSIX bash to execute the stop helper")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("NOT_RUN: bash is not available to execute the stop helper")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "scripts", "smoke", "package-smoke.sh"))
	if err != nil {
		t.Fatal(err)
	}
	helper, err = extractUnixStopOwned(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	return bash, helper
}

// runStopOwnedScript executes a harness that defines the real extracted helper
// with a test-owned small bound and returns the combined output.
func runStopOwnedScript(t *testing.T, bash, helper, body string, extraEnv ...string) []byte {
	t.Helper()
	script := "set -euo pipefail\nSTOP_BOUND_TICKS=5\n" + helper + "\n" + body
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, "-c", script)
	cmd.Env = append(os.Environ(), extraEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("stop_owned harness failed: %v: %s", err, out)
	}
	return out
}

// TestUnixSmokeStopOwnedTimeoutSkipsWait is the forced-kill negative control: it
// runs the real helper against a child that ignores SIGTERM and uses a fake
// `wait` to prove the bound branch never waits. Without that, a child in
// uninterruptible sleep could still block the trap cleanup of the secret run
// root. It also proves the timeout is reported as STOP_TIMED_OUT=1 with
// STOP_STATUS=137 and that the owned pid was signalled.
func TestUnixSmokeStopOwnedTimeoutSkipsWait(t *testing.T) {
	bash, helper := unixStopOwnedHelper(t)
	marker := filepath.Join(t.TempDir(), "wait.called")
	body := `
wait() { : > "$WAIT_MARKER"; return 0; }
bash -c 'trap "" TERM; while :; do sleep 0.2; done' & hostile=$!
sleep 0.3
stop_owned "$hostile"
if [ -e "$WAIT_MARKER" ]; then echo "wait called on timeout"; kill -KILL "$hostile" 2>/dev/null || true; exit 4; fi
if [ "$STOP_TIMED_OUT" != "1" ]; then echo "not timed out"; exit 3; fi
if [ "$STOP_STATUS" != "137" ]; then echo "bad status $STOP_STATUS"; exit 5; fi
kill -KILL "$hostile" 2>/dev/null || true
echo "STOP_TIMEOUT_NO_WAIT_OK"
`
	out := runStopOwnedScript(t, bash, helper, body, "WAIT_MARKER="+marker)
	if !strings.Contains(string(out), "STOP_TIMEOUT_NO_WAIT_OK") {
		t.Fatalf("timeout branch must not wait: %s", out)
	}
}

// TestUnixSmokeStopOwnedNormalWaitStatus proves the non-timeout branch is
// unchanged: it still waits and preserves the child's real exit status.
func TestUnixSmokeStopOwnedNormalWaitStatus(t *testing.T) {
	bash, helper := unixStopOwnedHelper(t)
	body := `
bash -c 'exit 7' & child=$!
sleep 0.3
stop_owned "$child"
if [ "$STOP_TIMED_OUT" != "0" ]; then echo "unexpected timeout"; exit 3; fi
if [ "$STOP_STATUS" != "7" ]; then echo "bad status $STOP_STATUS"; exit 4; fi
echo "STOP_NORMAL_STATUS_OK"
`
	out := runStopOwnedScript(t, bash, helper, body)
	if !strings.Contains(string(out), "STOP_NORMAL_STATUS_OK") {
		t.Fatalf("normal branch must wait and preserve status: %s", out)
	}
}

// TestSmokeControlSelftestWireContract pins the hardened control self-test wire
// contract in both package smoke helpers. The frozen API2 TUI rejects API3 Core
// with exit 1 and no stdout/stderr, replacing the retired connected JSON report.
// The helpers must compare the generated data/control bearer values without
// printing either, and the Unix helper must run every Python helper through the
// clean stripped-PATH/HOME wrapper. This is
// a structural guard for a path that only executes on a native runner.
func TestSmokeControlSelftestWireContract(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	shRaw, err := os.ReadFile(filepath.Join(root, "scripts", "smoke", "package-smoke.sh"))
	if err != nil {
		t.Fatal(err)
	}
	sh := string(shRaw)

	// Unix captures stdout and stderr into separate files.
	for _, needle := range []string{"tui-control.out", "tui-control.err"} {
		if !strings.Contains(sh, needle) {
			t.Fatalf("unix smoke must capture the control self-test %s separately", needle)
		}
	}
	// Unix resolves python3 from the stripped PATH and runs every helper through
	// the clean env-i wrapper (stripped PATH + isolated HOME), never directly.
	if !strings.Contains(sh, `PATH="$STRIPPED"`) || !strings.Contains(sh, "command -v python3") {
		t.Fatal("unix smoke must resolve python3 from the stripped PATH")
	}
	if !strings.Contains(sh, `clean_python() { env -i PATH="$STRIPPED" HOME="$WORK/home" "$PYTHON" "$@"; }`) {
		t.Fatal("unix smoke must run every python helper through the clean stripped-PATH/HOME wrapper")
	}
	if got := strings.Count(sh, "clean_python"); got < 4 {
		t.Fatalf("unix smoke must invoke the clean wrapper for every helper, got %d references", got)
	}
	// The privacy guard needs two explicit authorization variables and the
	// read-only source markers, so it has its own wrapper with the same stripped
	// PATH and isolated HOME. No helper may invoke an ambient python3.
	privacyStart := strings.Index(sh, "privacy_python() {")
	if privacyStart < 0 {
		t.Fatal("unix smoke must define the privacy stripped-PATH/HOME wrapper")
	}
	privacyEnd := strings.Index(sh[privacyStart:], "\n}")
	if privacyEnd < 0 {
		t.Fatal("privacy wrapper must be bounded")
	}
	privacyBlock := sh[privacyStart : privacyStart+privacyEnd]
	for _, want := range []string{`PATH="$STRIPPED"`, `HOME="$WORK/home"`, `"$PYTHON" "$@"`,
		`ROUTER_SMOKE_PRIVACY_VM_OPTIN=`, `ROUTER_SMOKE_SOURCE_IDENTITY=`} {
		if !strings.Contains(privacyBlock, want) {
			t.Fatalf("privacy wrapper missing %q", want)
		}
	}
	for _, line := range strings.Split(sh, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "python3" || strings.HasPrefix(trimmed, "python3 ") || strings.HasPrefix(trimmed, "python3\t") {
			t.Fatalf("unix smoke must not invoke an ambient python3: %q", trimmed)
		}
		if strings.HasPrefix(trimmed, `"$PYTHON"`) && trimmed != `"$PYTHON" "$@"` {
			t.Fatalf("unix smoke must invoke python helpers only through its clean wrappers: %q", trimmed)
		}
	}
	// Incompatibility has no JSON payload: reject every captured byte while
	// retaining distinct-token checks and content-free diagnostics.
	for _, needle := range []string{
		`if [ "$CONTROL_EXIT" != "1" ]; then`,
		"control_token == data_token",
		"not control_token or not data_token",
		"control_token in stdout_bytes or control_token in stderr_bytes",
		"data_token in stdout_bytes or data_token in stderr_bytes",
		"if stdout_bytes:",
		`"stdout was not empty"`,
		"if stderr_bytes:",
		`"frozen incompatible TUI stderr was not empty"`,
		"except SystemExit:",
		`"internal validation error"`,
	} {
		if !strings.Contains(sh, needle) {
			t.Fatalf("unix control wire validator must contain %q", needle)
		}
	}

	psRaw, err := os.ReadFile(filepath.Join(root, "scripts", "smoke", "package-smoke.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	ps := string(psRaw)
	for _, needle := range []string{
		"RedirectStandardOutput",
		"RedirectStandardError",
		"$controlOut",
		"$controlErr",
		"$start.Environment.Clear()",
		"'ROUTER_CONTROL_TOKEN'",
		"'PATH'",
		"$start.Environment['ROUTER_CONTROL_TOKEN'] = $controlToken",
		"$controlProc.WaitForExit(15000)",
		"$controlProc.ExitCode -ne 1",
		"$controlCleanConfirmed = Stop-OwnedControl -Process $controlProc -Attempted $controlAttempted",
		"if (-not $controlCleanConfirmed) { throw 'control cleanup unconfirmed' }",
		"if ($dataToken -ceq $controlToken)",
		`throw "generated data and control bearer tokens are equal"`,
		"(Get-Item -LiteralPath $controlOut).Length -ne 0",
		"(Get-Item -LiteralPath $controlErr).Length -ne 0",
		`throw "control self-test wrote to stdout"`,
		`throw "frozen incompatible TUI stderr was not empty"`,
		"$controlErrText.Contains($controlToken)", "$controlErrText.Contains($dataToken)",
		"$controlOutText.Contains($controlToken)", "$controlOutText.Contains($dataToken)",
		`throw "control self-test output leaked a token"`,
	} {
		if !strings.Contains(ps, needle) {
			t.Fatalf("windows smoke must contain %q", needle)
		}
	}
	controlStart := strings.Index(ps, "== frozen v2 router-tui control self-test rejects v3 Core ==")
	controlEnd := strings.Index(ps, "== health still succeeds after both TUI self-tests exit ==")
	if controlStart < 0 || controlEnd <= controlStart {
		t.Fatal("windows smoke control self-test section was not found")
	}
	controlBlock := ps[controlStart:controlEnd]
	if strings.Contains(controlBlock, "ConvertFrom-Json") || strings.Contains(controlBlock, "JsonDocument") || strings.Contains(controlBlock, "PSObject.Properties") {
		t.Fatal("frozen incompatible control self-test must not accept a JSON report")
	}
}

// extractUnixControlValidator returns the embedded Unix control wire validator
// from the package-smoke.sh contents. A Windows checkout with autocrlf rewrites
// the script to CRLF, so the extraction is performed on an LF-normalized copy;
// the extracted body is unchanged, and the validator security contract is
// untouched.
func extractUnixControlValidator(sh string) (string, error) {
	sh = strings.ReplaceAll(sh, "\r\n", "\n")
	const marker = "# Wire-exact validation: frozen TUI emits nothing on incompatibility."
	_, section, ok := strings.Cut(sh, marker)
	if !ok {
		return "", errors.New("embedded Unix control wire validator marker was not found")
	}
	_, body, ok := strings.Cut(section, "<<'PY'\n")
	if !ok {
		return "", errors.New("embedded Unix control wire validator heredoc was not found")
	}
	body, _, ok = strings.Cut(body, "\nPY\n")
	if !ok {
		return "", errors.New("embedded Unix control wire validator terminator was not found")
	}
	return body, nil
}

// TestSmokeControlSelftestWireValidatorExtractionCRLF proves the embedded Unix
// control wire validator can be extracted from a CRLF checkout (the Windows
// default autocrlf conversion) and that the extracted body is byte-identical to
// the LF extraction, so the validator's security contract is unchanged.
func TestSmokeControlSelftestWireValidatorExtractionCRLF(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	shRaw, err := os.ReadFile(filepath.Join(root, "scripts", "smoke", "package-smoke.sh"))
	if err != nil {
		t.Fatal(err)
	}
	lfSource := strings.ReplaceAll(string(shRaw), "\r\n", "\n")
	lf, err := extractUnixControlValidator(lfSource)
	if err != nil {
		t.Fatalf("LF extraction: %v", err)
	}
	crlf := strings.ReplaceAll(lfSource, "\n", "\r\n")
	got, err := extractUnixControlValidator(crlf)
	if err != nil {
		t.Fatalf("a CRLF checkout must still expose the embedded validator: %v", err)
	}
	if got != lf {
		t.Fatal("CRLF extraction changed the embedded validator body")
	}
}

// TestSmokeControlSelftestWireValidatorHostileCases executes the embedded Unix
// control wire validator against hostile captures. Only empty output is valid
// for the frozen incompatible TUI; retired connected reports, malformed JSON
// and token leaks must still fail with a fixed reason and never reflect content.
// It is skipped where python3 is not available (for example a Windows runner).
func TestSmokeControlSelftestWireValidatorHostileCases(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("NOT_RUN: python3 is not available to execute the embedded validator")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	shRaw, err := os.ReadFile(filepath.Join(root, "scripts", "smoke", "package-smoke.sh"))
	if err != nil {
		t.Fatal(err)
	}
	validator, err := extractUnixControlValidator(string(shRaw))
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	vpath := filepath.Join(dir, "validator.py")
	if err := os.WriteFile(vpath, []byte(validator), 0o600); err != nil {
		t.Fatal(err)
	}

	const (
		token = "TEST_ONLY_CONTROL_TOKEN_SENTINEL"
		data  = "TEST_ONLY_DATA_TOKEN_SENTINEL"
	)
	const prefix = "ROUTER_TUI_CONTROL_SELFTEST "
	good := prefix + `{"connected":true,"phase":"connected","api_version":2,"data_state":"ready"}` + "\n"

	run := func(control, dataToken, stdout, stderr string) (int, string) {
		t.Helper()
		write := func(name, body string) string {
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}
		cp := write("control-token", control)
		dp := write("data-token", dataToken)
		op := write("stdout", stdout)
		ep := write("stderr", stderr)
		cmd := exec.Command(python, vpath, cp, dp, op, ep)
		var stderrBuf bytes.Buffer
		cmd.Stderr = &stderrBuf
		runErr := cmd.Run()
		code := 0
		if runErr != nil {
			var exit *exec.ExitError
			if !errors.As(runErr, &exit) {
				t.Fatalf("run embedded validator: %v", runErr)
			}
			code = exit.ExitCode()
		}
		return code, stderrBuf.String()
	}

	if code, reason := run(token, data, "", ""); code != 0 {
		t.Fatalf("silent incompatibility must pass, exit=%d reason=%q", code, reason)
	}

	hostile := []struct {
		name    string
		control string
		data    string
		stdout  string
		stderr  string
	}{
		{"retired-connected-json", token, data, "", good},
		{"api1", token, data, "", strings.Replace(good, `"api_version":2`, `"api_version":1`, 1)},
		{"duplicate-key", token, data, "", prefix + `{"connected":true,"phase":"connected","api_version":2,"api_version":2,"data_state":"ready"}` + "\n"},
		{"numeric-boolean", token, data, "", prefix + `{"connected":1,"phase":"connected","api_version":2,"data_state":"ready"}` + "\n"},
		{"string-boolean", token, data, "", prefix + `{"connected":"true","phase":"connected","api_version":2,"data_state":"ready"}` + "\n"},
		{"float-api-version", token, data, "", prefix + `{"connected":true,"phase":"connected","api_version":2.0,"data_state":"ready"}` + "\n"},
		{"string-api-version", token, data, "", prefix + `{"connected":true,"phase":"connected","api_version":"2","data_state":"ready"}` + "\n"},
		{"bool-api-version", token, data, "", prefix + `{"connected":true,"phase":"connected","api_version":true,"data_state":"ready"}` + "\n"},
		{"malformed-json", token, data, "", prefix + `{"connected":true,` + "\n"},
		{"malformed-token-bearing", token, data, "", prefix + `{"connected":true,"phase":"` + token + `"` + "\n"},
		{"extra-key", token, data, "", prefix + `{"connected":true,"phase":"connected","api_version":2,"data_state":"ready","url":"http://127.0.0.1:8788"}` + "\n"},
		{"unknown-token", token, data, "", strings.TrimSuffix(good, "}\n") + `,"UNKNOWNVALUE":"` + token + `"}` + "\n"},
		{"false-connected", token, data, "", strings.Replace(good, "true", "false", 1)},
		{"wrong-phase", token, data, "", strings.Replace(good, `"phase":"connected"`, `"phase":"stale"`, 1)},
		{"wrong-data-state", token, data, "", strings.Replace(good, `"ready"`, `"unavailable"`, 1)},
		{"case-alias", token, data, "", strings.Replace(good, `"connected":`, `"Connected":`, 1)},
		{"nonempty-stdout", token, data, "noise", good},
		{"token-leak", token, data, "", good + token + "\n"},
		{"equal-tokens", token, token, "", good},
		{"equal-tokens-silent", token, token, "", ""},
		{"empty-control-token", "", data, "", ""},
		{"empty-data-token", token, "", "", ""},
		{"stdout-token", token, data, token, ""},
		{"stderr-data-token", token, data, "", data},
		{"stdout-data-token", token, data, data, ""},
		{"stdout-noise", token, data, "noise", ""},
		{"stderr-lf", token, data, "", "\n"},
		{"stderr-crlf", token, data, "", "\r\n"},
		{"stdout-crlf", token, data, "\r\n", ""},
		{"invalid-utf8", token, data, "", "\xff"},
	}
	for _, tc := range hostile {
		code, reason := run(tc.control, tc.data, tc.stdout, tc.stderr)
		if code == 0 {
			t.Fatalf("%s must be rejected, but the validator exited 0", tc.name)
		}
		if !strings.HasPrefix(reason, "package-smoke: control self-test wire check failed: ") {
			t.Fatalf("%s did not fail with a fixed reason code: %q", tc.name, reason)
		}
		for _, leak := range []string{token, data, "Traceback", "Expecting", "line 1", "{"} {
			if strings.Contains(reason, leak) {
				t.Fatalf("%s reflected hostile content %q in %q", tc.name, leak, reason)
			}
		}
	}
}

// This archive structure/metadata guard accepts the provisional NOT_RUN bytes
// needed BEFORE native smoke evidence can justify repackaging as PASS. Actual
// process/PTY smoke is separate; reading a manifest never proves a native run.
func actualPackageMaturityValid(m pkgbuild.Manifest) bool {
	if m.Maturity == "NOT_RUN" {
		return !m.TestedNative && m.TestedOS == ""
	}
	return m.Maturity == "PASS" && m.TestedNative && strings.TrimSpace(m.TestedOS) != ""
}

func TestActualPackageSmokeMaturityGate(t *testing.T) {
	for _, tc := range []struct {
		name, maturity, os string
		native, valid      bool
	}{
		{"provisional", "NOT_RUN", "", false, true},
		{"final", "PASS", "observed native OS", true, true},
		{"final missing run", "PASS", "observed native OS", false, false},
		{"final missing OS", "PASS", "", true, false},
		{"final blank OS", "PASS", " ", true, false},
		{"failed", "FAIL", "observed native OS", true, false},
		{"provisional invented run", "NOT_RUN", "", true, false},
		{"provisional invented OS", "NOT_RUN", "not observed", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if actualPackageMaturityValid(pkgbuild.Manifest{Maturity: tc.maturity, TestedNative: tc.native, TestedOS: tc.os}) != tc.valid {
				t.Fatal("artifact maturity gate changed")
			}
		})
	}
}

// An absent or wrong-host archive is NOT_RUN, never native PASS.
func TestActualPackageSmoke(t *testing.T) {
	archive := os.Getenv("ROUTER_TEST_ARCHIVE")
	if archive == "" {
		t.Skip("NOT_RUN: set ROUTER_TEST_ARCHIVE to a real package to validate it")
	}
	if _, err := os.Stat(archive); err != nil {
		t.Fatalf("ROUTER_TEST_ARCHIVE is set but unreadable: %v", err)
	}
	dest := t.TempDir()
	if err := pkgbuild.ExtractArchive(archive, dest); err != nil {
		t.Fatalf("extract: %v", err)
	}
	roots, err := os.ReadDir(dest)
	if err != nil || len(roots) != 1 {
		t.Fatalf("archive must contain exactly one top-level directory: %v %v", roots, err)
	}
	root := filepath.Join(dest, roots[0].Name())
	manifest, err := pkgbuild.ReadManifest(filepath.Join(root, pkgbuild.ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	if manifest.OS != runtime.GOOS || manifest.Arch != runtime.GOARCH {
		t.Skipf("NOT_RUN: archive target %s/%s is not the host %s/%s", manifest.OS, manifest.Arch, runtime.GOOS, runtime.GOARCH)
	}
	if err := pkgbuild.ValidateExtracted(root, nil); err != nil {
		t.Fatalf("real package must validate: %v", err)
	}
	if manifest.RuntimeRequired {
		t.Fatal("a runtime-free package must not require Node/Bun/Go")
	}
	if !actualPackageMaturityValid(manifest) {
		t.Fatal("archive must be an untested provisional or a natively tested final package")
	}
	t.Logf("archive structure PASS; maturity=%s tested_native=%t (native process evidence is separate)", manifest.Maturity, manifest.TestedNative)
	_ = zip.Store
}

// TestChecksumsRoundTrip exercises the checksum manifest writer/reader pair.
func TestChecksumsRoundTrip(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a"), []byte("alpha"))
	writeFile(t, filepath.Join(root, "b"), []byte("bravo"))
	writeChecksums(t, root)
	entries, err := pkgbuild.ReadChecksums(filepath.Join(root, pkgbuild.ChecksumsFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("checksum entries = %d, want 2", len(entries))
	}
	if entries["a"].SHA256 != checksumFile(t, root, "a").SHA256 {
		t.Fatal("checksum mismatch")
	}
}

// TestWriteChecksumsRejectsUnsafePath proves the writer will not emit an unsafe
// or duplicate member.
func TestWriteChecksumsRejectsUnsafePath(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, pkgbuild.ChecksumsFile), []byte("placeholder"))
	if err := pkgbuild.WriteChecksums(filepath.Join(root, pkgbuild.ChecksumsFile), []pkgbuild.ChecksumEntry{{Path: "../a", Checksum: pkgbuild.Checksum{SHA256: strings.Repeat("a", 64)}}}); err == nil {
		t.Fatal("unsafe checksum path must be rejected")
	}
	if err := pkgbuild.WriteChecksums(filepath.Join(root, pkgbuild.ChecksumsFile), []pkgbuild.ChecksumEntry{
		{Path: "a", Checksum: pkgbuild.Checksum{SHA256: strings.Repeat("a", 64)}},
		{Path: "a", Checksum: pkgbuild.Checksum{SHA256: strings.Repeat("b", 64)}},
	}); err == nil {
		t.Fatal("duplicate checksum path must be rejected")
	}
	if err := pkgbuild.WriteChecksums(filepath.Join(root, pkgbuild.ChecksumsFile), []pkgbuild.ChecksumEntry{
		{Path: "a", Checksum: pkgbuild.Checksum{SHA256: "not-a-hash"}},
	}); err == nil {
		t.Fatal("malformed hash must be rejected")
	}
}

var _ = errors.New
