package pkgbuild

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Checksum is the SHA-256 and byte size of one packaged file.
type Checksum struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Executable is one packaged entry point.
type Executable struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Checksum `json:"checksum"`
}

// LicenseEntry is one bundled license or attribution file.
type LicenseEntry struct {
	Name     string `json:"name"`
	Version  string `json:"version,omitempty"`
	Path     string `json:"path"`
	Checksum `json:"checksum"`
}

// LicenseInventory separates the project's own license from upstream ones.
type LicenseInventory struct {
	Project    LicenseEntry   `json:"project"`
	ThirdParty []LicenseEntry `json:"third_party"`
}

// NativeResource records the embedded native library provenance. The path is a
// source path in the build environment, not an archive member: the standalone
// TUI binary embeds the library, and Embedded must stay true.
type NativeResource struct {
	Package  string `json:"package"`
	Version  string `json:"version"`
	Path     string `json:"path"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	Embedded bool   `json:"embedded"`
}

// Toolchain records the exact locked tool and library versions.
type Toolchain struct {
	Go            string `json:"go"`
	Bun           string `json:"bun"`
	OpenTUICore   string `json:"opentui_core"`
	OpenTUISolid  string `json:"opentui_solid"`
	SolidJS       string `json:"solid_js"`
	NativePackage string `json:"native_package"`
}

// Manifest is the stable package manifest. Every field is evidence a reader can
// verify against the packaged bytes; maturity is never implied.
type Manifest struct {
	SchemaVersion    int              `json:"schema_version"`
	Product          string           `json:"product"`
	Channel          string           `json:"channel"`
	Maturity         string           `json:"maturity"`
	OS               string           `json:"os"`
	Arch             string           `json:"arch"`
	Libc             string           `json:"libc,omitempty"`
	Version          string           `json:"version"`
	Commit           string           `json:"commit"`
	BuildDate        string           `json:"build_date"`
	TestedNative     bool             `json:"tested_native"`
	TestedOS         string           `json:"tested_os,omitempty"`
	BunCompileTarget string           `json:"bun_compile_target"`
	RuntimeRequired  bool             `json:"runtime_required"`
	Toolchain        Toolchain        `json:"toolchain"`
	Executables      []Executable     `json:"executables"`
	Licenses         LicenseInventory `json:"licenses"`
	NativeResources  []NativeResource `json:"native_resources"`
}

// ParseManifest decodes a manifest strictly; an unknown field is a schema
// drift error, not something to silently ignore.
func ParseManifest(raw []byte) (Manifest, error) {
	var m Manifest
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("manifest is not valid JSON: %w", err)
	}
	if decoder.More() {
		return Manifest{}, fmt.Errorf("manifest has trailing content")
	}
	return m, nil
}

// ReadManifest reads and parses manifest.json at path.
func ReadManifest(path string) (Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, err
	}
	return ParseManifest(raw)
}

// Marshal renders the manifest as deterministic, indented JSON.
func (m Manifest) Marshal() ([]byte, error) {
	blob, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(blob, '\n'), nil
}

// Validate enforces the structural and truthfulness rules of the manifest
// schema. It says nothing about the bytes; ValidateExtracted does that.
func (m Manifest) Validate() error {
	if m.SchemaVersion != SchemaVersion {
		return fmt.Errorf("schema_version must be %d", SchemaVersion)
	}
	if m.Product != ProductName && m.Product != legacyProductName {
		return fmt.Errorf("product must be %q", ProductName)
	}
	if m.Channel != "primary" && m.Channel != "preview" {
		return fmt.Errorf("channel must be primary or preview, got %q", m.Channel)
	}
	switch m.Maturity {
	case "PASS", "FAIL", "NOT_RUN":
	default:
		return fmt.Errorf("maturity must be PASS, FAIL or NOT_RUN, got %q", m.Maturity)
	}
	// A mature label requires an actual native run with a recorded OS. This is
	// the rule that makes cross-build or preview packaging unable to claim PASS,
	// and it also stops an arbitrary existing manifest from claiming PASS with no
	// tested-OS evidence.
	if m.Maturity == "PASS" {
		if !m.TestedNative {
			return fmt.Errorf("maturity PASS requires tested_native true")
		}
		if strings.TrimSpace(m.TestedOS) == "" {
			return fmt.Errorf("maturity PASS requires a non-blank tested_os")
		}
	}
	target, err := ParseTarget(m.OS + "/" + m.Arch)
	if err != nil {
		return err
	}
	if m.Libc != target.Libc {
		if m.Libc == "musl" {
			return fmt.Errorf("musl is never a supported libc")
		}
		return fmt.Errorf("libc must be %q for %s, got %q", target.Libc, target.OS, m.Libc)
	}
	if m.BunCompileTarget != target.BunCompileTarget() {
		return fmt.Errorf("bun_compile_target must be %q for %s, got %q", target.BunCompileTarget(), target, m.BunCompileTarget)
	}
	if strings.TrimSpace(m.Version) == "" {
		return fmt.Errorf("version must not be empty")
	}
	if strings.TrimSpace(m.Commit) == "" {
		return fmt.Errorf("commit must not be empty")
	}
	if _, err := time.Parse(time.RFC3339, m.BuildDate); err != nil {
		return fmt.Errorf("build_date must be RFC3339: %w", err)
	}
	if m.RuntimeRequired {
		return fmt.Errorf("runtime_required must be false for a standalone package")
	}
	if err := m.Toolchain.validate(); err != nil {
		return err
	}
	if err := m.validateExecutables(target); err != nil {
		return err
	}
	if err := m.validateLicenses(); err != nil {
		return err
	}
	if err := m.validateNative(target); err != nil {
		return err
	}
	return nil
}

func (t Toolchain) validate() error {
	fields := []struct {
		name  string
		value string
	}{
		{"go", t.Go},
		{"bun", t.Bun},
		{"opentui_core", t.OpenTUICore},
		{"opentui_solid", t.OpenTUISolid},
		{"solid_js", t.SolidJS},
		{"native_package", t.NativePackage},
	}
	for _, field := range fields {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("toolchain.%s must not be empty", field.name)
		}
	}
	return nil
}

func (m Manifest) validateExecutables(target Target) error {
	if len(m.Executables) != 2 {
		return fmt.Errorf("exactly two executables (the Core and router-tui) are required, got %d", len(m.Executables))
	}
	// A package built before the rename keeps its original Core name. The name
	// is tied to the schema-1 product so an old and a new identity are never
	// mixed inside one manifest.
	coreName := "sluice"
	corePath := target.CoreBinaryName()
	if m.Product == legacyProductName {
		coreName = "router"
		corePath = target.legacyCoreBinaryName()
	}
	want := map[string]string{
		coreName:     corePath,
		"router-tui": target.TUIBinaryName(),
	}
	seenNames := map[string]bool{}
	seenPaths := map[string]bool{}
	for _, exe := range m.Executables {
		path, ok := want[exe.Name]
		if !ok {
			return fmt.Errorf("unknown executable name %q", exe.Name)
		}
		if exe.Path != path {
			return fmt.Errorf("executable %q path must be %q for %s", exe.Name, path, target.OS)
		}
		if seenNames[exe.Name] || seenPaths[exe.Path] {
			return fmt.Errorf("duplicate executable %q", exe.Name)
		}
		seenNames[exe.Name] = true
		seenPaths[exe.Path] = true
		if !validSHA256(exe.SHA256) {
			return fmt.Errorf("executable %q has an invalid sha256", exe.Name)
		}
		if exe.Size <= 0 {
			return fmt.Errorf("executable %q has an invalid size", exe.Name)
		}
	}
	return nil
}

func (m Manifest) validateLicenses() error {
	if strings.TrimSpace(m.Licenses.Project.Path) == "" {
		return fmt.Errorf("project license path must not be empty")
	}
	if !validSHA256(m.Licenses.Project.SHA256) {
		return fmt.Errorf("project license sha256 is invalid")
	}
	if len(m.Licenses.ThirdParty) == 0 {
		return fmt.Errorf("at least one third-party license is required")
	}
	seen := map[string]bool{}
	for _, entry := range m.Licenses.ThirdParty {
		if strings.TrimSpace(entry.Name) == "" {
			return fmt.Errorf("third-party license name must not be empty")
		}
		if err := safeRelativeName(entry.Path); err != nil {
			return fmt.Errorf("third-party license %q path: %w", entry.Name, err)
		}
		if !validSHA256(entry.SHA256) {
			return fmt.Errorf("third-party license %q sha256 is invalid", entry.Name)
		}
		if seen[entry.Path] {
			return fmt.Errorf("duplicate third-party license path %q", entry.Path)
		}
		seen[entry.Path] = true
	}
	return nil
}

func (m Manifest) validateNative(target Target) error {
	if len(m.NativeResources) == 0 {
		return fmt.Errorf("native resource metadata is required")
	}
	wantPackage := "@opentui/core-" + target.NativePackageSuffix()
	wantLibrary := target.NativeLibraryName()
	for _, resource := range m.NativeResources {
		if strings.TrimSpace(resource.Package) == "" || strings.TrimSpace(resource.Version) == "" {
			return fmt.Errorf("native resource package and version are required")
		}
		if resource.Package != wantPackage {
			return fmt.Errorf("native resource package must be %q for %s, got %q", wantPackage, target, resource.Package)
		}
		if strings.TrimSpace(resource.Path) == "" {
			return fmt.Errorf("native resource %q source path is required", resource.Package)
		}
		if filepath.Base(resource.Path) != wantLibrary {
			return fmt.Errorf("native resource %q must reference %q for %s, got %q", resource.Package, wantLibrary, target, resource.Path)
		}
		if !validSHA256(resource.SHA256) {
			return fmt.Errorf("native resource %q sha256 is invalid", resource.Package)
		}
		if !resource.Embedded {
			return fmt.Errorf("native resource %q must be embedded in the standalone TUI", resource.Package)
		}
	}
	return nil
}

// ValidatePackageFiles is the minimal file-set contract used before a manifest
// exists. It rejects an unsafe/duplicate member and requires both executables,
// the project license, the manifest and the checksum manifest. Native resource
// *metadata* is carried by manifest.json, so a set without it is incomplete.
func ValidatePackageFiles(goos string, files []string) error {
	suffix := ""
	if goos == "windows" {
		suffix = ".exe"
	}
	required := []string{"sluice" + suffix, "router-tui" + suffix, LicenseFile, ManifestFile, ChecksumsFile}
	present := map[string]bool{}
	for _, file := range files {
		if err := safeRelativeName(file); err != nil {
			return fmt.Errorf("package member %q: %w", file, err)
		}
		if present[file] {
			return fmt.Errorf("duplicate package member %q", file)
		}
		present[file] = true
	}
	for _, name := range required {
		if !present[name] {
			return fmt.Errorf("package is missing the required member %q", name)
		}
	}
	return nil
}

// RequiredLicenseNames is the minimum third-party inventory for a target. It is
// the direct OpenTUI Core/Solid/SolidJS licenses, the installed production peer
// web-tree-sitter (whose WASM asset is resolved by the bundled OpenTUI code),
// and the target native package license; the packager usually carries the whole
// dependency closure as well.
func RequiredLicenseNames(target Target) []string {
	return []string{
		"@opentui/core",
		"@opentui/solid",
		"solid-js",
		"web-tree-sitter",
		"@opentui/core-" + target.NativePackageSuffix(),
	}
}

// ValidateExtracted validates a package tree against its own manifest and the
// bytes on disk. requiredLicenses, when non-empty, must all appear by name in
// the third-party inventory.
func ValidateExtracted(root string, requiredLicenses []string) error {
	manifestPath := filepath.Join(root, filepath.FromSlash(ManifestFile))
	manifest, err := ReadManifest(manifestPath)
	if err != nil {
		return err
	}
	if err := manifest.Validate(); err != nil {
		return err
	}

	// Every manifest-referenced file must exist as a regular file and match its
	// declared hash and size.
	referenced := map[string]Checksum{}
	for _, exe := range manifest.Executables {
		if err := checkRegularFile(root, exe.Path, exe.Checksum); err != nil {
			return fmt.Errorf("executable %q: %w", exe.Name, err)
		}
		referenced[exe.Path] = exe.Checksum
	}
	if err := checkRegularFile(root, manifest.Licenses.Project.Path, manifest.Licenses.Project.Checksum); err != nil {
		return fmt.Errorf("project license: %w", err)
	}
	referenced[manifest.Licenses.Project.Path] = manifest.Licenses.Project.Checksum
	licenseNames := map[string]bool{}
	for _, entry := range manifest.Licenses.ThirdParty {
		if err := checkRegularFile(root, entry.Path, entry.Checksum); err != nil {
			return fmt.Errorf("third-party license %q: %w", entry.Name, err)
		}
		referenced[entry.Path] = entry.Checksum
		licenseNames[entry.Name] = true
	}
	for _, name := range requiredLicenses {
		if !licenseNames[name] {
			return fmt.Errorf("third-party license inventory is missing %q", name)
		}
	}

	// The checksum manifest must cover exactly the packaged files and each hash
	// must match the bytes.
	sums, err := ReadChecksums(filepath.Join(root, filepath.FromSlash(ChecksumsFile)))
	if err != nil {
		return err
	}
	for rel, want := range sums {
		if err := verifyFileSHA256(root, rel, want.SHA256); err != nil {
			return fmt.Errorf("checksum entry %q: %w", rel, err)
		}
	}
	for rel := range referenced {
		if _, ok := sums[rel]; !ok {
			return fmt.Errorf("checksum manifest does not list %q", rel)
		}
	}
	// Every checksummed payload other than the manifest must be declared by the
	// manifest; this stops a checksummed-but-unmanifested payload.
	for rel := range sums {
		if rel == ManifestFile {
			continue
		}
		if _, ok := referenced[rel]; !ok {
			return fmt.Errorf("checksum manifest declares the unmanifested payload %q", rel)
		}
	}
	// Every regular file in the extracted tree must be checksummed (and, above,
	// manifested), and no symlink or special file may appear. SHA256SUMS is the
	// only member excluded from its own list, so it is the one expected extra.
	walked, err := walkRegularFiles(root)
	if err != nil {
		return err
	}
	for rel := range walked {
		if rel == ChecksumsFile {
			continue
		}
		if _, ok := sums[rel]; !ok {
			return fmt.Errorf("unchecksummed package payload %q", rel)
		}
	}
	return nil
}

// walkRegularFiles enumerates every regular file under root and rejects
// symlinks and special files anywhere in the tree.
func walkRegularFiles(root string) (map[string]bool, error) {
	files := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink member %q is not allowed in a package", rel)
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("member %q is not a regular file", rel)
		}
		files[rel] = true
		return nil
	})
	return files, err
}

// checkRegularFile resolves a safe relative path under root and verifies its
// bytes against want.
func checkRegularFile(root, rel string, want Checksum) error {
	resolved, err := resolveInside(root, rel)
	if err != nil {
		return err
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%q must not be a symlink", rel)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%q must be a regular file", rel)
	}
	got, err := ChecksumFile(resolved)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%q hash/size mismatch: got %s/%d want %s/%d", rel, got.SHA256, got.Size, want.SHA256, want.Size)
	}
	return nil
}

// verifyFileSHA256 resolves a safe relative path under root and compares only
// the hash, because SHA256SUMS does not carry a size column.
func verifyFileSHA256(root, rel, want string) error {
	resolved, err := resolveInside(root, rel)
	if err != nil {
		return err
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%q must not be a symlink", rel)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%q must be a regular file", rel)
	}
	got, err := ChecksumFile(resolved)
	if err != nil {
		return err
	}
	if got.SHA256 != want {
		return fmt.Errorf("%q sha256 mismatch: got %s want %s", rel, got.SHA256, want)
	}
	return nil
}

// resolveInside joins rel under root, rejecting absolute paths, traversal and
// separators that could escape the package root.
func resolveInside(root, rel string) (string, error) {
	if err := safeRelativeName(rel); err != nil {
		return "", err
	}
	resolved := filepath.Join(root, filepath.FromSlash(rel))
	cleanRoot := filepath.Clean(root) + string(os.PathSeparator)
	if !strings.HasPrefix(filepath.Clean(resolved)+string(os.PathSeparator), cleanRoot) {
		return "", fmt.Errorf("%q escapes the package root", rel)
	}
	return resolved, nil
}

// safeRelativeName rejects names that could escape an extraction root or are
// otherwise not portable archive members.
func safeRelativeName(name string) error {
	if name == "" {
		return fmt.Errorf("must not be empty")
	}
	if strings.ContainsRune(name, 0) {
		return fmt.Errorf("must not contain NUL")
	}
	if strings.Contains(name, `\`) {
		return fmt.Errorf("must use forward slashes")
	}
	if strings.HasPrefix(name, "/") {
		return fmt.Errorf("must not be absolute")
	}
	clean := path.Clean(name)
	if clean != name {
		return fmt.Errorf("must be a clean relative path")
	}
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("must not traverse outside the package")
	}
	for _, part := range strings.Split(clean, "/") {
		if part == ".." {
			return fmt.Errorf("must not traverse outside the package")
		}
	}
	return nil
}

// validSHA256 reports whether s is exactly 64 lowercase hexadecimal digits.
func validSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	if s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// ChecksumFile computes the SHA-256 and size of one file using streaming reads.
func ChecksumFile(path string) (Checksum, error) {
	f, err := os.Open(path)
	if err != nil {
		return Checksum{}, err
	}
	defer f.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, f)
	if err != nil {
		return Checksum{}, err
	}
	return Checksum{SHA256: hex.EncodeToString(hash.Sum(nil)), Size: size}, nil
}

// ChecksumEntry is one relative path and its verified bytes.
type ChecksumEntry struct {
	Path string
	Checksum
}

// WriteChecksums writes the deterministic `<sha256>  <path>` manifest. It
// rejects unsafe, duplicate or malformed entries so a bad member can never be
// blessed by the checksum file.
func WriteChecksums(path string, entries []ChecksumEntry) error {
	seen := map[string]bool{}
	ordered := make([]ChecksumEntry, 0, len(entries))
	for _, entry := range entries {
		if err := safeRelativeName(entry.Path); err != nil {
			return fmt.Errorf("checksum path %q: %w", entry.Path, err)
		}
		if !validSHA256(entry.SHA256) {
			return fmt.Errorf("checksum path %q has an invalid sha256", entry.Path)
		}
		if entry.Size < 0 {
			return fmt.Errorf("checksum path %q has a negative size", entry.Path)
		}
		if seen[entry.Path] {
			return fmt.Errorf("duplicate checksum path %q", entry.Path)
		}
		seen[entry.Path] = true
		ordered = append(ordered, entry)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Path < ordered[j].Path })
	var b strings.Builder
	for _, entry := range ordered {
		b.WriteString(entry.SHA256)
		b.WriteString("  ")
		b.WriteString(entry.Path)
		b.WriteByte('\n')
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// ReadChecksums parses a checksum manifest into path -> checksum. Unsafe paths,
// duplicates and malformed hashes are rejected, never normalised.
func ReadChecksums(path string) (map[string]Checksum, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	entries := map[string]Checksum{}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, "  ", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("malformed checksum line %q", line)
		}
		if !validSHA256(parts[0]) {
			return nil, fmt.Errorf("malformed checksum hash in %q", line)
		}
		if err := safeRelativeName(parts[1]); err != nil {
			return nil, fmt.Errorf("checksum path %q: %w", parts[1], err)
		}
		if _, ok := entries[parts[1]]; ok {
			return nil, fmt.Errorf("duplicate checksum path %q", parts[1])
		}
		entries[parts[1]] = Checksum{SHA256: parts[0], Size: -1}
	}
	return entries, nil
}
