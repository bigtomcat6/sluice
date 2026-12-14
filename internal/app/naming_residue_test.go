package app

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// The pre-rename names are assembled from fragments so this file does not
// itself become a second copy of the residue it looks for.
const (
	legacyLowerProduct   = "local-llm-" + "router"
	legacySpacedName     = "Local LLM " + "Router"
	legacyAppDirName     = "Local" + "LLMRouter"
	legacyProviderPrefix = "local-" + "router"
)

var legacyResidueNeedles = []string{
	legacyLowerProduct,
	legacySpacedName,
	legacyAppDirName,
}

var (
	legacyPythonProduct       = "'" + legacyLowerProduct + "'"
	legacyQuotedProduct       = `"` + legacyLowerProduct + `"`
	legacyUnrecognizedProduct = "'" + legacyLowerProduct + "-unrecognized'"
	legacyNextProduct         = `"` + legacyLowerProduct + `-next"`
	legacyArchive             = legacyLowerProduct + "-0.1.0-darwin-arm64"
	legacyProviderTester      = legacyProviderPrefix + "-tester"
	legacyProviderPlaceholder = legacyProviderPrefix + "-<endpoint>"
	legacyGoCommand           = `"` + legacyLowerProduct + `/cmd/router"`
	legacyPythonCommand       = "'" + legacyLowerProduct + "/cmd/router'"
	legacyEndpointDomain      = legacyLowerProduct + "/v2/endpoint-session"
	legacyDecisionDomain      = legacyLowerProduct + "/v1/decision-endpoint-session"
	legacyPrivacyDomain       = legacyLowerProduct + "/privacy/v1/"
	legacyLifecycleDomain     = legacyLowerProduct + "-core-lifecycle-v1"
)

// legacyResidueSkippedPrefixes are the historical records, frozen contracts
// and already-applied migrations from plan section 5. They are not rewritten.
var legacyResidueSkippedPrefixes = []string{
	"docs/reviews/",
	"evidence/",
	"third_party/",
	"apps/tui/",
	"apps/gui/tests/fixtures/managed-native/",
	"tests/fixtures/wire/opencode-v2/",
	"internal/store/migrations/",
}

var legacyResidueSkippedFiles = map[string]bool{
	"manifest.sha256":                       true,
	"tests/fixtures/profiles/manifest.json": true,
	"api/control.v2.openapi.yaml":           true,
	"internal/app/naming_residue_test.go":   true,
}

// legacyResidueAllowedLiterals is the complete PR1 compatibility surface: a
// tracked file may contain only these exact pre-rename literals. Matching is
// per file and exact, so adding one literal here never permits another
// spelling or another file. PR2 narrows the provider prefixes, and PR3 owns the
// on-disk directory rename.
var legacyResidueAllowedLiterals = map[string][]string{
	// Historical release artifact names and the retired macOS data-directory
	// spelling.
	"README.md":             {legacyArchive, legacyAppDirName},
	"docs/release-notes.md": {legacyArchive, legacyAppDirName},
	// The macOS release runbook names the pre-rename App because upgrade
	// compatibility keeps reading it unchanged.
	"docs/macos-release.md": {legacyAppDirName},

	// The retired macOS application-directory spelling. PR3 renames these
	// paths together with the on-disk directory.
	"apps/gui/src-tauri/src/core/tests.rs":                         {legacyAppDirName},
	"apps/gui/src-tauri/src/lifecycle_probe.rs":                    {legacyAppDirName, legacyGoCommand, legacyQuotedProduct},
	"apps/gui/src-tauri/src/manager/bootstrap.rs":                  {legacyAppDirName},
	"apps/gui/src-tauri/src/manager/coordination_process_tests.rs": {legacyAppDirName},
	"apps/gui/src-tauri/src/paths.rs":                              {legacyAppDirName},
	"apps/gui/src-tauri/src/services.rs":                           {legacyAppDirName},
	"scripts/release/tests/test_smoke.py":                          {legacyAppDirName},
	"scripts/release/tests/test_upgrade.py":                        {legacyAppDirName},

	// Rules that read both the current and pre-rename identities so existing
	// sessions, packages and installed data remain verifiable.
	"internal/lifecycle/fingerprint.go":                     {legacyLifecycleDomain},
	"internal/outbound/outboundtest/outboundtest.go":        {legacyQuotedProduct},
	"internal/outbound/outboundtest/outboundtest_test.go":   {legacyQuotedProduct},
	"internal/platform/app_names.go":                        {legacyQuotedProduct, legacyAppDirName},
	"internal/coreruntime/provenance_fixture.go":            {legacyGoCommand, legacyQuotedProduct},
	"internal/coreruntime/provenance_fixture_names_test.go": {legacyGoCommand, legacyQuotedProduct, legacyAppDirName},
	"internal/app/outbound_identity_wire_test.go":           {legacyEndpointDomain},
	"internal/app/rename_migration_test.go":                 {legacyAppDirName},
	"internal/privacy/repository.go":                        {legacyPrivacyDomain},
	"internal/session/configured_identity_test.go":          {legacyEndpointDomain},
	"internal/session/identity.go":                          {legacyEndpointDomain, legacyDecisionDomain},
	"internal/session/system_one_test.go":                   {legacyDecisionDomain},
	"scripts/live_opencode/plan.py":                         {legacyPythonProduct},
	"scripts/live_opencode/tests/test_plan.py":              {legacyPythonProduct, legacyUnrecognizedProduct},
	"scripts/pkgbuild/manifest_compat_test.go":              {legacyQuotedProduct, legacyNextProduct},
	"scripts/pkgbuild/target.go":                            {legacyQuotedProduct},
	"scripts/release/archive.py":                            {legacyAppDirName},
	"scripts/release/live_core_upgrade.py":                  {legacyPythonProduct, legacyPythonCommand},
	"scripts/release/runtime_manifest.py":                   {legacyPythonProduct, legacyPythonCommand, legacyAppDirName},
	"scripts/release/smoke.py":                              {legacyLifecycleDomain, legacyAppDirName},
	"scripts/release/tests/test_runtime_manifest.py":        {legacyPythonProduct, legacyPythonCommand},
	"scripts/smoke/package-smoke.sh":                        {legacyQuotedProduct, legacyAppDirName},
	"tests/platform/package_test.go":                        {legacyQuotedProduct},

	// The execution gate refuses a Core whose compiled build information still
	// records the pre-rename module or command package. These are that
	// refusal's own constants and its negative fixtures, not a new default.
	"internal/coreruntime/layout.go":      {legacyQuotedProduct, legacyGoCommand, legacyAppDirName},
	"internal/coreruntime/layout_test.go": {legacyQuotedProduct, legacyAppDirName},
	"internal/coreruntime/stage.go":       {legacyAppDirName},

	// The Tart managed-switch acceptance probe independently recomputes Core's
	// endpoint-session HMAC to verify the recorded session hash. The frozen
	// domain is part of that preimage, so any spelling change would verify a
	// different identity than the one Core persists for existing bindings.
	"tests/integration/managed_switch/tart_probe/accept.py": {legacyEndpointDomain},
}

// legacyProviderResidueEnforcedPrefixes is the 2A-owned surface. PR2 changes
// every new CLI integration to model-router and keeps old OpenCode entries
// readable only in the native reader and GUI compatibility layers owned by 2B
// and 2C. Files outside these prefixes are deliberately not scanned here; 3E
// tightens the remaining native, frontend and documentation positions after
// PR2 lands.
var legacyProviderResidueEnforcedPrefixes = []string{
	"internal/",
	"tests/",
	"scripts/",
	"apps/gui/src/",
	"apps/gui/src-tauri/",
	"apps/gui/tests/",
	"apps/gui/scripts/c4_trial/",
	"docs/",
}

var legacyProviderResidueEnforcedFiles = map[string]bool{
	"README.md":          true,
	"apps/gui/README.md": true,
}

// legacyProviderResidueAllowedLiterals lists compatibility positions inside the
// 2A surface: frozen probe evidence and the old-prefix strict-loop fixture that
// the native plugin must keep accepting for existing sessions.
var legacyProviderResidueAllowedLiterals = map[string][]string{
	"tests/probe/manifest_test.go":                      {legacyProviderPrefix},
	"tests/integration/strict_loop/strict-loop.test.ts": {legacyProviderPrefix},
	"README.md":          {legacyProviderPrefix},
	"apps/gui/README.md": {legacyProviderPrefix},
	// The macOS release runbook names the old provider prefix only to state
	// that existing entries stay unchanged.
	"docs/macos-release.md":                                              {legacyProviderPrefix},
	"apps/gui/scripts/c4_trial/README.md":                                {legacyProviderPrefix},
	"apps/gui/src-tauri/resources/opencode-strict-switch/index.js":       {legacyProviderPrefix},
	"apps/gui/src-tauri/resources/opencode-strict-switch/index.test.mjs": {legacyProviderPrefix},
	"apps/gui/src-tauri/src/opencode.rs":                                 {legacyProviderPrefix},
	"apps/gui/src-tauri/src/opencode/document.rs":                        {legacyProviderPrefix},
	"apps/gui/src-tauri/src/opencode/editor.rs":                          {legacyProviderPrefix},
	"apps/gui/src-tauri/src/opencode/managed.rs":                         {legacyProviderPrefix},
	"apps/gui/src/composables/useOpenCodeConfig.ts":                      {legacyProviderPrefix},
	"apps/gui/src/pages/OpenCodeConfig.vue":                              {legacyProviderPrefix},
	"apps/gui/src/transport/opencode-config.ts":                          {legacyProviderPrefix},
	"apps/gui/tests/c5-probe.test.ts":                                    {legacyProviderPrefix, legacyProviderTester},
	"apps/gui/tests/opencode-config-wire.test.ts":                        {legacyProviderPrefix},
	"apps/gui/tests/opencode-config.test.ts":                             {legacyProviderPrefix},
	"docs/opencode-strict-selection.md":                                  {legacyProviderPrefix},
	"docs/opencode.md":                                                   {legacyProviderPrefix},
	"docs/quickstart.md":                                                 {legacyProviderPrefix},
	"docs/release-notes.md":                                              {legacyProviderPrefix, legacyProviderPlaceholder},
}

type legacyResidueOccurrence struct {
	path   string
	line   int
	needle string
}

func (o legacyResidueOccurrence) String() string {
	return fmt.Sprintf("%s:%d: %s", o.path, o.line, o.needle)
}

// TestNamingResiduePR1 fails when a pre-rename product or module name survives
// outside the compatibility positions listed above. It covers the mechanical
// rename only; provider prefixes and data directories are later PRs.
func TestNamingResiduePR1(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	occurrences, err := scanLegacyResidue(root)
	if err != nil {
		t.Fatalf("scan tracked files: %v", err)
	}
	if len(occurrences) == 0 {
		return
	}
	total := len(occurrences)
	const shown = 15
	lines := make([]string, 0, shown+1)
	for i, occurrence := range occurrences {
		if i == shown {
			lines = append(lines, fmt.Sprintf("... and %d more occurrences", total-shown))
			break
		}
		lines = append(lines, occurrence.String())
	}
	t.Fatalf("%d pre-rename names remain outside the PR1 compatibility allowlist:\n%s",
		total, strings.Join(lines, "\n"))
}

// TestNamingResidueProviderPrefix2A tightens PR1's residue rule for the PR2 2A
// surface: new CLI integrations must not emit the pre-rename OpenCode provider
// prefix. The native reader and GUI compatibility layers still need the old
// prefix while they support existing entries, so their files are outside this
// check until 3E finishes PR2's remaining positions.
func TestNamingResidueProviderPrefix2A(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	occurrences, err := scanResidue(root, []string{legacyProviderPrefix}, legacyProviderResidueAllowedLiterals, func(rel string) bool {
		if legacyProviderResidueEnforcedFiles[rel] {
			return true
		}
		for _, prefix := range legacyProviderResidueEnforcedPrefixes {
			if strings.HasPrefix(rel, prefix) {
				return true
			}
		}
		return false
	})
	if err != nil {
		t.Fatalf("scan tracked files: %v", err)
	}
	if len(occurrences) == 0 {
		return
	}
	total := len(occurrences)
	const shown = 15
	lines := make([]string, 0, shown+1)
	for i, occurrence := range occurrences {
		if i == shown {
			lines = append(lines, fmt.Sprintf("... and %d more occurrences", total-shown))
			break
		}
		lines = append(lines, occurrence.String())
	}
	t.Fatalf("%d pre-rename provider prefixes remain in the PR2 2A surface:\n%s",
		total, strings.Join(lines, "\n"))
}

// scanLegacyResidue reports pre-rename names in Git-tracked regular files only.
func scanLegacyResidue(root string) ([]legacyResidueOccurrence, error) {
	return scanResidue(root, legacyResidueNeedles, legacyResidueAllowedLiterals, nil)
}

// scanResidue reports any needle in Git-tracked regular files whose path
// passes include (nil includes everything). It never follows symlinks in
// indexed paths or scans untracked or ignored files, and stops at the first
// inconsistent repository or file state instead of silently skipping it.
func scanResidue(root string, needles []string, allowed map[string][]string, include func(string) bool) ([]legacyResidueOccurrence, error) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve scan root: %w", err)
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return nil, fmt.Errorf("resolve scan root symlinks: %w", err)
	}
	top, err := runGit(rootAbs, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	topReal, err := filepath.EvalSymlinks(strings.TrimSpace(string(top)))
	if err != nil {
		return nil, fmt.Errorf("resolve git toplevel: %w", err)
	}
	if topReal != rootReal {
		return nil, fmt.Errorf("scan root %s is not the git toplevel %s", rootReal, topReal)
	}
	index, err := runGit(rootAbs, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	rootDir, err := os.Open(rootReal)
	if err != nil {
		return nil, fmt.Errorf("open scan root: %w", err)
	}
	defer rootDir.Close()

	var occurrences []legacyResidueOccurrence
	for _, entry := range bytes.Split(index, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		meta, name, ok := strings.Cut(string(entry), "\t")
		if !ok {
			return nil, fmt.Errorf("unexpected git index entry %q", string(entry))
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			return nil, fmt.Errorf("unexpected git index metadata %q", meta)
		}
		mode, stage := fields[0], fields[2]
		if stage != "0" {
			return nil, fmt.Errorf("%s: unmerged git index entry (stage %s)", name, stage)
		}
		rel := name // Git's index always uses slash-separated paths.
		if legacyResidueSkipped(rel) || (include != nil && !include(rel)) {
			continue
		}
		switch mode {
		case "100644", "100755":
		case "120000", "160000":
			// Tracked symlink or gitlink: not a regular file.
			continue
		default:
			return nil, fmt.Errorf("%s: unsupported git mode %s", rel, mode)
		}
		local, err := filepath.Localize(rel)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid git index path: %w", rel, err)
		}
		file, err := openResidueFile(rootDir, local)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rel, err)
		}
		opened, statErr := file.Stat()
		if statErr != nil {
			file.Close()
			return nil, fmt.Errorf("%s: %w", rel, statErr)
		}
		if !opened.Mode().IsRegular() {
			file.Close()
			return nil, fmt.Errorf("%s: tracked regular file is %s on disk", rel, opened.Mode())
		}
		raw, readErr := io.ReadAll(file)
		file.Close()
		if readErr != nil {
			return nil, fmt.Errorf("%s: %w", rel, readErr)
		}
		// Skip binaries without decoding them.
		if bytes.IndexByte(raw, 0) >= 0 {
			continue
		}
		occurrences = append(occurrences, residueInFile(rel, raw, needles, allowed[rel])...)
	}
	return occurrences, nil
}

func legacyResidueSkipped(rel string) bool {
	if legacyResidueSkippedFiles[rel] {
		return true
	}
	for _, prefix := range legacyResidueSkippedPrefixes {
		if strings.HasPrefix(rel, prefix) {
			return true
		}
	}
	return false
}

func residueInFile(rel string, raw []byte, needles, allowedLiterals []string) []legacyResidueOccurrence {
	allowed := append([]string(nil), allowedLiterals...)
	sort.Slice(allowed, func(i, j int) bool { return len(allowed[i]) > len(allowed[j]) })

	var occurrences []legacyResidueOccurrence
	for lineIndex, line := range bytes.Split(raw, []byte{'\n'}) {
		text := string(line)
		for _, literal := range allowed {
			text = removeBoundedLiteral(text, literal)
		}
		for _, needle := range needles {
			if strings.Contains(text, needle) {
				occurrences = append(occurrences, legacyResidueOccurrence{
					path:   rel,
					line:   lineIndex + 1,
					needle: needle,
				})
			}
		}
	}
	return occurrences
}

// removeBoundedLiteral removes exact allowed literals that are not extended by
// another name byte. A longer wrong name such as legacy name + "-next2" remains
// visible even when legacy name + "-next" is allowed for that file.
func removeBoundedLiteral(text, literal string) string {
	if literal == "" {
		return text
	}
	var out strings.Builder
	last := 0
	for start := 0; start <= len(text)-len(literal); {
		index := strings.Index(text[start:], literal)
		if index < 0 {
			break
		}
		index += start
		end := index + len(literal)
		if (index == 0 || !isLegacyNameByte(text[index-1])) &&
			(end == len(text) || !isLegacyNameByte(text[end])) {
			out.WriteString(text[last:index])
			last = end
		}
		start = index + 1
	}
	if last == 0 {
		return text
	}
	out.WriteString(text[last:])
	return out.String()
}

func isLegacyNameByte(b byte) bool {
	return b == '-' || b == '_' ||
		('0' <= b && b <= '9') ||
		('A' <= b && b <= 'Z') ||
		('a' <= b && b <= 'z')
}

func runGit(root string, args ...string) ([]byte, error) {
	command := exec.Command("git", append([]string{"-C", root}, args...)...)
	command.Env = isolatedGitEnv()
	command.Stderr = io.Discard
	out, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

func isolatedGitEnv() []string {
	env := make([]string, 0, len(os.Environ())+3)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_PARAMETERS",
			"GIT_TERMINAL_PROMPT", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR":
			continue
		}
		if name == "GIT_CONFIG_COUNT" ||
			strings.HasPrefix(name, "GIT_CONFIG_KEY_") ||
			strings.HasPrefix(name, "GIT_CONFIG_VALUE_") {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
}

// TestNamingResidueScannerBoundary pins the fail-closed scanner boundary with a
// synthetic repository: untracked, ignored, binary and symlink content is not
// read, frozen ranges stay skipped, and the allowlist matches exact literals
// per file.
func TestNamingResidueScannerBoundary(t *testing.T) {
	root := t.TempDir()
	if _, err := runGit(root, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	writeResidueFixture(t, outside, "secret.txt", "hush-hush "+legacyLowerProduct+"\n")

	writeResidueFixture(t, root, "tracked.txt", "harmless\n")
	writeResidueFixture(t, root, "private-notes.txt", "hush-hush "+legacyLowerProduct+"\n")
	writeResidueFixture(t, root, ".gitignore", "ignored.txt\n")
	writeResidueFixture(t, root, "ignored.txt", "hush-hush "+legacyLowerProduct+"\n")
	writeResidueFixture(t, root, "binary.bin", "x\x00"+legacyLowerProduct+"\n")
	writeResidueFixture(t, root, "tests/fixtures/wire/synthetic-stream.sse", "data: "+legacyLowerProduct+"\n")
	writeResidueFixture(t, root, "tests/fixtures/wire/opencode-v2/frozen.txt", legacyLowerProduct+"\n")
	writeResidueFixture(t, root, "internal/store/migrations/0001.sql", legacyLowerProduct+"\n")
	writeResidueFixture(t, root, "scripts/pkgbuild/manifest_compat_test.go",
		`manifest.Product = `+legacyQuotedProduct+"\n"+
			`products := []string{`+legacyNextProduct+"}\n"+
			`bad := `+`"`+legacyLowerProduct+`-next2"`+"\n")
	writeResidueFixture(t, root, "dir with space/nested.txt", legacyLowerProduct+"\n")

	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	trackResidueFixture(t, root,
		"tracked.txt", ".gitignore", "binary.bin",
		"tests/fixtures/wire/synthetic-stream.sse",
		"tests/fixtures/wire/opencode-v2/frozen.txt",
		"internal/store/migrations/0001.sql",
		"scripts/pkgbuild/manifest_compat_test.go",
		"dir with space/nested.txt",
		"escape.txt", "escape-dir",
	)

	occurrences, err := scanLegacyResidue(root)
	if err != nil {
		t.Fatalf("scan synthetic repository: %v", err)
	}
	got := make([]string, 0, len(occurrences))
	for _, occurrence := range occurrences {
		got = append(got, occurrence.String())
	}
	want := []string{
		"dir with space/nested.txt:1: " + legacyLowerProduct,
		"scripts/pkgbuild/manifest_compat_test.go:3: " + legacyLowerProduct,
		"tests/fixtures/wire/synthetic-stream.sse:1: " + legacyLowerProduct,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("scanner occurrences = %q, want %q", got, want)
	}
	for _, occurrence := range got {
		if strings.Contains(occurrence, "hush-hush") {
			t.Fatalf("scanner leaked file content: %s", occurrence)
		}
	}

	t.Run("skipped path is not read", func(t *testing.T) {
		root := t.TempDir()
		if _, err := runGit(root, "init", "-q"); err != nil {
			t.Fatal(err)
		}
		writeResidueFixture(t, root, "manifest.sha256", legacyLowerProduct+"\n")
		trackResidueFixture(t, root, "manifest.sha256")
		if err := os.Remove(filepath.Join(root, "manifest.sha256")); err != nil {
			t.Fatal(err)
		}
		occurrences, err := scanLegacyResidue(root)
		if err != nil {
			t.Fatalf("skipped path was read: %v", err)
		}
		if len(occurrences) != 0 {
			t.Fatalf("skipped path produced occurrences: %v", occurrences)
		}
	})

	t.Run("missing tracked file fails", func(t *testing.T) {
		root := t.TempDir()
		if _, err := runGit(root, "init", "-q"); err != nil {
			t.Fatal(err)
		}
		writeResidueFixture(t, root, "gone.txt", "clean\n")
		trackResidueFixture(t, root, "gone.txt")
		if err := os.Remove(filepath.Join(root, "gone.txt")); err != nil {
			t.Fatal(err)
		}
		_, err := scanLegacyResidue(root)
		if err == nil || !strings.Contains(err.Error(), "gone.txt") {
			t.Fatalf("missing tracked file error = %v, want mention of gone.txt", err)
		}
	})

	t.Run("regular path replaced by symlink fails", func(t *testing.T) {
		root := t.TempDir()
		if _, err := runGit(root, "init", "-q"); err != nil {
			t.Fatal(err)
		}
		writeResidueFixture(t, root, "swap.txt", "clean\n")
		trackResidueFixture(t, root, "swap.txt")
		if err := os.Remove(filepath.Join(root, "swap.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "swap.txt")); err != nil {
			t.Fatal(err)
		}
		_, err := scanLegacyResidue(root)
		if err == nil || !strings.Contains(err.Error(), "swap.txt") {
			t.Fatalf("replaced tracked file error = %v, want mention of swap.txt", err)
		}
	})

	t.Run("tracked ancestor replaced by in-tree symlink fails", func(t *testing.T) {
		root := t.TempDir()
		if _, err := runGit(root, "init", "-q"); err != nil {
			t.Fatal(err)
		}
		const rel = "src/nested/tracked.txt"
		const sentinel = "synthetic-private-file-sentinel"
		writeResidueFixture(t, root, rel, "clean\n")
		writeResidueFixture(t, root, ".gitignore", "node_modules/\n")
		writeResidueFixture(t, root, "node_modules/tracked.txt", sentinel+" "+legacyLowerProduct+"\n")
		trackResidueFixture(t, root, ".gitignore", rel)
		parent := filepath.Join(root, "src", "nested")
		if err := os.RemoveAll(parent); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("..", "node_modules"), parent); err != nil {
			t.Fatal(err)
		}
		occurrences, err := scanLegacyResidue(root)
		if err == nil || !strings.Contains(err.Error(), rel) {
			t.Fatal("expected an error identifying the tracked path behind a symlink ancestor")
		}
		if len(occurrences) != 0 || strings.Contains(err.Error(), sentinel) {
			t.Fatal("scan reported data from the ignored symlink target")
		}
	})

	t.Run("scan root must be the git toplevel", func(t *testing.T) {
		root := t.TempDir()
		if _, err := runGit(root, "init", "-q"); err != nil {
			t.Fatal(err)
		}
		subdir := filepath.Join(root, "sub")
		if err := os.Mkdir(subdir, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := scanLegacyResidue(subdir); err == nil {
			t.Fatal("scanning a subdirectory must fail")
		}
	})
}

func TestNamingResidueGitFailureOmitsStderr(t *testing.T) {
	// Git reports the directory it could not enter on stderr. The -C
	// argument is deliberately not part of our diagnostic.
	const sentinel = "synthetic-private-git-stderr-sentinel"
	_, err := runGit(filepath.Join(t.TempDir(), sentinel), "ls-files", "--stage", "-z")
	if err == nil || !strings.Contains(err.Error(), "git ls-files --stage -z") {
		t.Fatal("expected an error identifying the failed Git subcommand")
	}
	if strings.Contains(err.Error(), sentinel) {
		t.Fatal("Git failure exposed stderr")
	}
}

func writeResidueFixture(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func trackResidueFixture(t *testing.T, root string, rels ...string) {
	t.Helper()
	if _, err := runGit(root, append([]string{"add", "--"}, rels...)...); err != nil {
		t.Fatal(err)
	}
}
