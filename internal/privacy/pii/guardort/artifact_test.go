package guardort

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"sluice/internal/platform"
)

func testMacho(filetype uint32) []byte {
	header := make([]byte, 32)
	binary.LittleEndian.PutUint32(header[0:4], 0xfeedfacf)
	binary.LittleEndian.PutUint32(header[4:8], 0x100000c)
	binary.LittleEndian.PutUint32(header[12:16], filetype)
	binary.LittleEndian.PutUint32(header[16:20], 1)
	binary.LittleEndian.PutUint32(header[20:24], 24)
	command := make([]byte, 24)
	binary.LittleEndian.PutUint32(command[0:4], 0x32)
	binary.LittleEndian.PutUint32(command[4:8], 24)
	binary.LittleEndian.PutUint32(command[8:12], 1)
	binary.LittleEndian.PutUint32(command[12:16], 26<<16)
	binary.LittleEndian.PutUint32(command[16:20], 26<<16)
	return append(header, command...)
}

func writeTestFile(t *testing.T, path string, raw []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, raw, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func testPins(t *testing.T, helper, dylib string) artifactPins {
	t.Helper()
	h, err := codeSHA256(helper)
	if err != nil {
		t.Fatal(err)
	}
	d, err := codeSHA256(dylib)
	if err != nil {
		t.Fatal(err)
	}
	return artifactPins{
		schema: artifactSchema, target: artifactTarget, protocol: ProtocolVersion,
		helperName: helperName, helperCode: h, helperMax: maxHelperBytes,
		dylibName: dylibName, dylibCode: d, dylibMax: maxDylibBytes,
	}
}

func testResource(t *testing.T, pins artifactPins, helperSize, dylibSize int64) []byte {
	t.Helper()
	raw, err := json.Marshal(sealedResource{
		Schema: artifactSchema, Target: artifactTarget, Protocol: ProtocolVersion,
		Helper: sealedMember{Name: helperName, CodeSHA256: pins.helperCode, Size: helperSize},
		Dylib:  sealedMember{Name: dylibName, CodeSHA256: pins.dylibCode, Size: dylibSize},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func stagedFixture(t *testing.T) (string, artifactPins) {
	t.Helper()
	versionDir := filepath.Join(t.TempDir(), "version")
	dir := filepath.Join(versionDir, AttachmentDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(dir, helperName)
	dylib := filepath.Join(dir, dylibName)
	writeTestFile(t, helper, testMacho(2), 0o700)
	writeTestFile(t, dylib, testMacho(6), 0o600)
	pins := testPins(t, helper, dylib)
	writeTestFile(t, filepath.Join(dir, PinsName), testResource(t, pins, 56, 56), 0o600)
	return versionDir, pins
}

func TestVerifyStagedAttachmentAcceptsFixedPrivateLayout(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin runtime layout")
	}
	versionDir, pins := stagedFixture(t)
	artifact, err := verifyStagedAttachment(versionDir, pins)
	if err != nil {
		t.Fatal(err)
	}
	if !artifact.Valid() || artifact.Digest() != pins.digest() || artifact.Protocol() != ProtocolVersion {
		t.Fatalf("artifact = %+v", artifact)
	}
	if artifact.HelperPath() != filepath.Join(versionDir, AttachmentDirName, helperName) ||
		artifact.DylibPath() != filepath.Join(versionDir, AttachmentDirName, dylibName) {
		t.Fatalf("paths = %q %q", artifact.HelperPath(), artifact.DylibPath())
	}
}

func TestVerifyStagedAttachmentRejectsPartialWritableAndMismatched(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin runtime layout")
	}
	versionDir, pins := stagedFixture(t)
	dir := filepath.Join(versionDir, AttachmentDirName)
	if err := os.Chmod(filepath.Join(dir, helperName), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyStagedAttachment(versionDir, pins); err == nil {
		t.Fatal("accepted world-readable helper")
	}
	if err := os.Chmod(filepath.Join(dir, helperName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, dylibName)); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyStagedAttachment(versionDir, pins); err == nil {
		t.Fatal("accepted missing dylib")
	}
	if err := ValidateAttachmentLayout(versionDir); err == nil {
		t.Fatal("accepted partial layout")
	}
}

func TestValidateAttachmentLayoutAllowsLegacyAbsent(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin runtime layout")
	}
	if err := ValidateAttachmentLayout(t.TempDir()); err != nil {
		t.Fatalf("absent attachment = %v", err)
	}
	versionDir, _ := stagedFixture(t)
	if err := ValidateAttachmentLayout(versionDir); err != nil {
		t.Fatalf("valid layout = %v", err)
	}
}

func TestAuthorizedRuntimePathsIgnoreHomeAndFixtureOverrides(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin runtime layout")
	}
	want, err := AuthorizedRuntimePaths()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	t.Setenv("ROUTER_TEST_RUNTIME_ROOT", t.TempDir())
	if got, err := AuthorizedRuntimePaths(); err != nil || got != want {
		t.Fatalf("environment redirected runtime authority: %v", err)
	}
}

func TestResolveRequiresPrivateChainAndRejectsSymlink(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin runtime layout")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runtimeRoot := filepath.Join(root, "runtime")
	versions := filepath.Join(runtimeRoot, "versions")
	paths, err := platform.RuntimePathsAt(runtimeRoot)
	if err != nil {
		t.Fatal(err)
	}
	versionDir := filepath.Join(versions, strings.Repeat("a", 40)+"-"+strings.Repeat("b", 64))
	for _, dir := range []string{runtimeRoot, versions, versionDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	core := filepath.Join(versionDir, platform.CoreExecutableName)
	writeTestFile(t, core, []byte("core"), 0o700)
	attachment := filepath.Join(versionDir, AttachmentDirName)
	if err := os.Mkdir(attachment, 0o700); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(attachment, helperName)
	dylib := filepath.Join(attachment, dylibName)
	writeTestFile(t, helper, testMacho(2), 0o700)
	writeTestFile(t, dylib, testMacho(6), 0o600)
	pins := testPins(t, helper, dylib)
	writeTestFile(t, filepath.Join(attachment, PinsName), testResource(t, pins, 56, 56), 0o600)
	if _, err := resolveAt(core, paths, pins); err != nil {
		t.Fatalf("resolve = %v", err)
	}
	different, err := platform.RuntimePathsAt(filepath.Join(root, "elsewhere", "runtime"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolveAt(core, different, pins); err == nil {
		t.Fatal("accepted a lookalike outside the authorized root")
	}
	if err := os.Chmod(root, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveAt(core, paths, pins); err == nil {
		t.Fatal("accepted a replaceable parent")
	}
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/chmod", "+a", "everyone allow add_file,delete_child", root).CombinedOutput(); err != nil {
		t.Fatalf("setup ACL: %v: %s", err, out)
	}
	if _, err := resolveAt(core, paths, pins); err == nil {
		t.Fatal("accepted a replaceable parent with a write ACL")
	}
	if out, err := exec.Command("/bin/chmod", "-N", root).CombinedOutput(); err != nil {
		t.Fatalf("remove ACL: %v: %s", err, out)
	}
	wrongPins := pins
	wrongPins.helperCode = strings.Repeat("0", 64)
	if _, err := resolveAt(core, paths, wrongPins); err == nil {
		t.Fatal("accepted a different candidate's pins")
	}
	if err := os.Remove(filepath.Join(attachment, PinsName)); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveAt(core, paths, pins); err == nil {
		t.Fatal("accepted incomplete attachment")
	}
	link := filepath.Join(versionDir, "linked")
	if err := os.Symlink(attachment, link); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(attachment); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(link, attachment); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveAt(core, paths, pins); err == nil {
		t.Fatal("accepted symlinked attachment")
	}
}

func TestAppAttachmentRequiresAllThreeMembers(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin runtime layout")
	}
	app := t.TempDir()
	macOS := filepath.Join(app, "Contents", "MacOS")
	resources := filepath.Join(app, "Contents", "Resources")
	for _, dir := range []string{macOS, resources} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if raw, err := ReadAuthenticatedAppAttachment(app); err != nil || raw != nil {
		t.Fatalf("empty app = %d %v", len(raw), err)
	}
	helper := filepath.Join(macOS, helperName)
	writeTestFile(t, helper, testMacho(2), 0o755)
	if _, err := ReadAuthenticatedAppAttachment(app); err == nil {
		t.Fatal("accepted helper without dylib or resource")
	}
	dylib := filepath.Join(macOS, dylibName)
	writeTestFile(t, dylib, testMacho(6), 0o644)
	pins := testPins(t, helper, dylib)
	writeTestFile(t, filepath.Join(resources, ResourceName), testResource(t, pins, 56, 56), 0o644)
	raw, err := ReadAuthenticatedAppAttachment(app)
	if err != nil || len(raw) == 0 {
		t.Fatalf("complete app = %d %v", len(raw), err)
	}
	resourcePath := filepath.Join(resources, ResourceName)
	for _, key := range []string{"schema", "size"} {
		writeTestFile(t, resourcePath, bytes.Replace(raw, []byte(`"`+key+`"`), []byte(`"`+strings.ToUpper(key)+`"`), 1), 0o644)
		if _, err := ReadAuthenticatedAppAttachment(app); err == nil {
			t.Fatalf("accepted case alias for %s", key)
		}
	}
	writeTestFile(t, resourcePath, raw, 0o644)
	writeTestFile(t, dylib, testMacho(2), 0o644)
	if _, err := ReadAuthenticatedAppAttachment(app); err == nil {
		t.Fatal("accepted wrong Mach-O type of an authenticated member")
	}
}

func TestMachOSyntheticFixtureParsesAndDigestsCrossPlatform(t *testing.T) {
	for _, filetype := range []uint32{2, 6} {
		raw := testMacho(filetype)
		header, commands, signed, err := machoCommands(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("filetype %d: machoCommands = %v", filetype, err)
		}
		if signed {
			t.Fatalf("filetype %d: fixture unexpectedly signed", filetype)
		}
		if len(header) != 32 || len(commands) != 24 {
			t.Fatalf("filetype %d: parsed sizes = %d %d", filetype, len(header), len(commands))
		}
		digest1, err := hashMachO(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("filetype %d: hashMachO = %v", filetype, err)
		}
		if len(digest1) != 64 {
			t.Fatalf("filetype %d: digest length = %d", filetype, len(digest1))
		}
		digest2, err := hashMachO(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("filetype %d: hashMachO second = %v", filetype, err)
		}
		if digest1 != digest2 {
			t.Fatalf("filetype %d: non-deterministic digest %s vs %s", filetype, digest1, digest2)
		}
	}
}
