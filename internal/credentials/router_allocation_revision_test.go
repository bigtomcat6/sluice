package credentials

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func diskSHA256(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// TestAllocationDiskRevisionMatchesWriter pins the C3 disk identity: the
// revision is the SHA-256 of the exact private router.json bytes. The writer,
// the snapshot reader and RouterWriteDigest all describe the same byte stream,
// while a failed private read or parse never yields a successful digest.
func TestAllocationDiskRevisionMatchesWriter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "router.json")
	doc := allocationRouterDocument()

	result, err := WriteRouterContext(context.Background(), path, doc)
	if err != nil || !result.Committed {
		t.Fatalf("write router: %+v %v", result, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	diskRevision := diskSHA256(raw)
	if len(diskRevision) != 64 {
		t.Fatalf("disk revision length: %d", len(diskRevision))
	}

	loaded, snapshotRevision, err := ReadRouterSnapshot(path)
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	if snapshotRevision != diskRevision {
		t.Fatalf("snapshot revision is not the file bytes: %q != %q", snapshotRevision, diskRevision)
	}
	parsed, err := ParseRouter(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded, parsed) {
		t.Fatal("snapshot document and digest came from different bytes")
	}
	writerRevision, err := RouterWriteDigest(doc)
	if err != nil {
		t.Fatalf("write digest: %v", err)
	}
	if writerRevision != diskRevision {
		t.Fatalf("writer digest does not match written bytes: %q != %q", writerRevision, diskRevision)
	}
	viaReadRouter, err := ReadRouter(path)
	if err != nil || !reflect.DeepEqual(viaReadRouter, loaded) {
		t.Fatalf("ReadRouter lost the snapshot document: %v", err)
	}

	// The digest follows the actual bytes, not a random View revision or a
	// re-encoded copy of a different document.
	next := allocationRouterDocument()
	next.Providers[0].Name = "renamed after write"
	nextRevision, err := RouterWriteDigest(next)
	if err != nil {
		t.Fatal(err)
	}
	if nextRevision == diskRevision {
		t.Fatal("changed document kept the old disk revision")
	}
	if _, err := WriteRouterContext(context.Background(), path, next); err != nil {
		t.Fatal(err)
	}
	nextRaw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, nextDiskRevision, err := ReadRouterSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if nextRevision != diskSHA256(nextRaw) || nextDiskRevision != diskSHA256(nextRaw) {
		t.Fatal("writer and snapshot disagree after the second write")
	}

	// A hand-written private file proves the digest covers the raw bytes,
	// including formatting that the canonical writer would not preserve.
	rawPath := filepath.Join(dir, "raw-router.json")
	spaced := append([]byte("\n  "), raw...)
	spaced = append(spaced, '\n')
	if err := WriteMigrationConfig(rawPath, spaced); err != nil {
		t.Fatal(err)
	}
	_, rawRevision, err := ReadRouterSnapshot(rawPath)
	if err != nil {
		t.Fatal(err)
	}
	if rawRevision != diskSHA256(spaced) {
		t.Fatalf("snapshot re-encoded instead of hashing the same read: %q != %q", rawRevision, diskSHA256(spaced))
	}

	for _, tc := range []struct {
		name string
		path string
		raw  []byte
		mode os.FileMode
	}{
		{name: "missing", path: filepath.Join(dir, "missing.json")},
		{name: "malformed", path: filepath.Join(dir, "malformed.json"), raw: []byte(`{"version":`), mode: 0o600},
		{name: "not private", path: filepath.Join(dir, "public.json"), raw: raw, mode: 0o644},
		{name: "not an object", path: filepath.Join(dir, "array.json"), raw: []byte(`[]`), mode: 0o600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.raw != nil {
				if err := os.WriteFile(tc.path, tc.raw, tc.mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(tc.path, tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			_, revision, err := ReadRouterSnapshot(tc.path)
			if err == nil || revision != "" {
				t.Fatalf("failed read returned a successful digest: %q %v", revision, err)
			}
		})
	}
}
