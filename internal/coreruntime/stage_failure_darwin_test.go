//go:build darwin

package coreruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

func failureRuntimePaths(t *testing.T) platform.RuntimePaths {
	t.Helper()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	paths, err := platform.ResolveRuntimePaths(t.TempDir(), filepath.Join(t.TempDir(), "failure-runtime"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func failureSource(t *testing.T, payload []byte) (*os.File, int64, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source-router")
	if err := os.WriteFile(path, payload, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(payload)
	return f, info.Size(), hex.EncodeToString(digest[:])
}

func customManifest(raw string) Manifest {
	return Manifest{
		SchemaVersion: 1,
		Build: lifecycle.Build{
			Version: "custom", CodeSHA256: raw, BinarySHA256: raw, BuildID: "custom-" + raw,
		},
		OS: "darwin", Arch: "arm64", MinSystem: "26.0",
		ManagerIPC:   lifecycle.ManagerIPC{Major: 1, Minor: 0},
		Capabilities: []string{"custom"},
		ControlContract: lifecycle.ControlContract{
			Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1,
		},
		Formats:      runtimeFormats(),
		AutoEligible: false,
	}
}

func sourceBytes(t *testing.T) []byte {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime caller unavailable")
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "testdata", "core-lifecycle", "macho", "router-unsigned"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertNoPublishedVersion(t *testing.T, paths platform.RuntimePaths) {
	t.Helper()
	entries, err := os.ReadDir(paths.VersionsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if _, err := os.Lstat(filepath.Join(paths.VersionsDir, entry.Name(), platform.RuntimeManifestName)); err == nil {
			t.Fatalf("failure exposed published version %q", entry.Name())
		}
	}
}

func TestPublishFailureNeverExposesHalfVersion(t *testing.T) {
	payload := sourceBytes(t)
	cases := []struct {
		name  string
		setup func(*int)
	}{
		{"copy write failure", func(calls *int) {
			stageCopy = func(io.Writer, io.Reader) (int64, error) { return 0, errors.New("disk_full") }
		}},
		{"router fsync failure", func(calls *int) {
			stageFileSync = func(*os.File) error { return errors.New("fsync_failed") }
		}},
		{"manifest fsync failure", func(calls *int) {
			stageFileSync = func(*os.File) error {
				*calls++
				if *calls >= 2 {
					return errors.New("manifest_fsync_failed")
				}
				return nil
			}
		}},
		{"staging directory fsync failure", func(calls *int) {
			stageDirSync = func(string) error { return errors.New("dir_fsync_failed") }
		}},
		{"versions directory fsync failure", func(calls *int) {
			stageDirSync = func(string) error {
				*calls++
				if *calls >= 2 {
					return errors.New("versions_fsync_failed")
				}
				return nil
			}
		}},
		{"rename failure", func(calls *int) {
			stageRename = func(string, string) error { return errors.New("rename_failed") }
		}},
		{"cleanup failure", func(calls *int) {
			stageCopy = func(io.Writer, io.Reader) (int64, error) { return 0, errors.New("disk_full") }
			stageRemoveAll = func(string) error { return errors.New("cleanup_failed") }
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			paths := failureRuntimePaths(t)
			source, size, raw := failureSource(t, payload)
			defer source.Close()
			calls := 0
			tc.setup(&calls)
			defer func() {
				stageCopy = func(dst io.Writer, src io.Reader) (int64, error) { return io.Copy(dst, src) }
				stageFileSync = func(f *os.File) error { return f.Sync() }
				stageDirSync = func(path string) error { return syncDirectory(path) }
				stageRename = func(from, to string) error { return renameNoReplace(from, to) }
				stageRemoveAll = func(path string) error { return os.RemoveAll(path) }
			}()
			before := sha256.Sum256(payload)
			if _, err := publishVersion(context.Background(), paths, source, size, raw, false, customManifest(raw), func() error { return nil }, "", ""); err == nil {
				t.Fatal("publish unexpectedly succeeded")
			}
			assertNoPublishedVersion(t, paths)
			after, err := os.ReadFile(source.Name())
			if err != nil {
				t.Fatal(err)
			}
			if sha256.Sum256(after) != before {
				t.Fatal("failure modified the source file")
			}
		})
	}
}

func TestPublishFailureKeepsExistingVersion(t *testing.T) {
	paths := failureRuntimePaths(t)
	firstPayload := sourceBytes(t)
	firstSource, size, firstRaw := failureSource(t, firstPayload)
	defer firstSource.Close()
	first, err := publishVersion(context.Background(), paths, firstSource, size, firstRaw, false, customManifest(firstRaw), func() error { return nil }, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyCandidate(first); err != nil {
		t.Fatal(err)
	}

	secondPayload := append(append([]byte(nil), firstPayload...), []byte("different")...)
	secondSource, secondSize, secondRaw := failureSource(t, secondPayload)
	defer secondSource.Close()
	stageRename = func(string, string) error { return errors.New("rename_failed") }
	defer func() { stageRename = func(from, to string) error { return renameNoReplace(from, to) } }()
	if _, err := publishVersion(context.Background(), paths, secondSource, secondSize, secondRaw, false, customManifest(secondRaw), func() error { return nil }, "", ""); err == nil {
		t.Fatal("second publish unexpectedly succeeded")
	}
	if err := VerifyCandidate(first); err != nil {
		t.Fatalf("failure replaced or damaged the existing version: %v", err)
	}
	entries, err := os.ReadDir(paths.VersionsDir)
	if err != nil {
		t.Fatal(err)
	}
	var published []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "custom-") {
			published = append(published, entry.Name())
		}
	}
	if len(published) != 1 || published[0] != first.Build.BuildID {
		t.Fatalf("published versions after failure: %v", published)
	}
}

func TestUncertainDurabilityIsNotReusedAsSuccess(t *testing.T) {
	paths := failureRuntimePaths(t)
	payload := sourceBytes(t)
	source, size, raw := failureSource(t, payload)
	defer source.Close()
	manifest := customManifest(raw)
	target := filepath.Join(paths.VersionsDir, manifest.Build.BuildID)

	failVersionsSync := func(path string) error {
		if path == paths.VersionsDir {
			return errors.New("versions_fsync_failed")
		}
		return syncDirectory(path)
	}
	stageDirSync = failVersionsSync
	stageRemoveAll = func(string) error { return errors.New("cleanup_failed") }
	defer func() {
		stageDirSync = func(path string) error { return syncDirectory(path) }
		stageRemoveAll = func(path string) error { return os.RemoveAll(path) }
	}()
	if _, err := publishVersion(context.Background(), paths, source, size, raw, false, manifest, func() error { return nil }, "", ""); err == nil {
		t.Fatal("first publish unexpectedly reported durable success")
	}
	infoBefore, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}
	contentBefore, err := os.ReadFile(filepath.Join(target, "runtime-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishVersion(context.Background(), paths, source, size, raw, false, manifest, func() error { return nil }, "", ""); err == nil {
		t.Fatal("reused a version whose parent-directory durability is still failing")
	}

	stageDirSync = func(path string) error { return syncDirectory(path) }
	stageRemoveAll = func(path string) error { return os.RemoveAll(path) }
	reused, err := publishVersion(context.Background(), paths, source, size, raw, false, manifest, func() error { return nil }, "", "")
	if err != nil {
		t.Fatalf("durable reuse failed: %v", err)
	}
	infoAfter, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(infoBefore, infoAfter) || filepath.Base(reused.Path) != platform.CoreExecutableName {
		t.Fatal("durable reuse replaced the existing version")
	}
	contentAfter, err := os.ReadFile(filepath.Join(target, "runtime-manifest.json"))
	if err != nil || string(contentAfter) != string(contentBefore) {
		t.Fatal("durable reuse overwrote the existing manifest")
	}
	if err := VerifyCandidate(reused); err != nil {
		t.Fatalf("durable reuse returned unverified candidate: %v", err)
	}
}

// macOS kills the next exec of a binary that was opened for write after it ran, so
// confirming an already published version must never ask for write access.
func TestConfirmPublishedDurabilityOpensBinaryReadOnly(t *testing.T) {
	target := t.TempDir()
	for _, name := range []string{platform.CoreExecutableName, platform.RuntimeManifestName} {
		if err := os.WriteFile(filepath.Join(target, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	synced := stageFileSync
	t.Cleanup(func() { stageFileSync = synced })
	seen := 0
	stageFileSync = func(f *os.File) error {
		seen++
		if _, err := f.Write([]byte("x")); !errors.Is(err, syscall.EBADF) {
			t.Errorf("%s accepted a write: %v", f.Name(), err)
		}
		return f.Sync()
	}
	if err := confirmPublishedDurability(target, filepath.Dir(target)); err != nil {
		t.Fatal(err)
	}
	if seen != 2 {
		t.Fatalf("synced %d files", seen)
	}
}
