//go:build darwin

package coreruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func snapshotTestTree(t *testing.T) (string, string, string) {
	t.Helper()
	base := t.TempDir()
	source := filepath.Join(base, "source")
	dest := filepath.Join(base, "dest")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{source, dest, outside} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "sentinel"), []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	return source, dest, outside
}

func outsideContents(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(root, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[entry.Name()] = string(raw)
	}
	return out
}

func restoreSnapshotSeams(t *testing.T) {
	t.Helper()
	oldBeforeOpen, oldBeforeCopy := snapshotBeforeOpen, snapshotBeforeCopy
	oldFile, oldByte := snapshotFileBudget, snapshotByteBudget
	t.Cleanup(func() {
		snapshotBeforeOpen, snapshotBeforeCopy = oldBeforeOpen, oldBeforeCopy
		snapshotFileBudget, snapshotByteBudget = oldFile, oldByte
	})
}

func TestSnapshotDirectoryToLinkCannotEscape(t *testing.T) {
	restoreSnapshotSeams(t)
	source, dest, outside := snapshotTestTree(t)
	if err := os.Mkdir(filepath.Join(source, "victim"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "victim", "inside.txt"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(source, "other"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "other", "other.txt"), []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := outsideContents(t, outside)
	snapshotBeforeOpen = func(rel string) {
		if rel != "victim" {
			return
		}
		if err := os.Rename(filepath.Join(source, "victim"), filepath.Join(source, "victim-old")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(source, "victim")); err != nil {
			t.Fatal(err)
		}
	}
	if err := copyAppTree(context.Background(), source, dest); err == nil {
		t.Fatal("copied a directory replaced by an escaping symlink")
	}
	if after := outsideContents(t, outside); !sameOutside(before, after) {
		t.Fatalf("snapshot wrote outside its owned tree: %v -> %v", before, after)
	}
	if _, err := os.Lstat(filepath.Join(dest, "victim", "inside.txt")); err == nil {
		t.Fatal("snapshot wrote through the replaced directory path")
	}
}

func TestSnapshotDirectoryToInternalLinkTypeChangeRejected(t *testing.T) {
	restoreSnapshotSeams(t)
	source, dest, outside := snapshotTestTree(t)
	if err := os.Mkdir(filepath.Join(source, "victim"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(source, "other"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "other", "other.txt"), []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := outsideContents(t, outside)
	snapshotBeforeOpen = func(rel string) {
		if rel != "victim" {
			return
		}
		if err := os.Rename(filepath.Join(source, "victim"), filepath.Join(source, "victim-old")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("other", filepath.Join(source, "victim")); err != nil {
			t.Fatal(err)
		}
	}
	if err := copyAppTree(context.Background(), source, dest); err == nil {
		t.Fatal("accepted a directory-to-internal-link type change")
	}
	if after := outsideContents(t, outside); !sameOutside(before, after) {
		t.Fatalf("snapshot wrote outside its owned tree: %v -> %v", before, after)
	}
}

func TestSnapshotCombinedRelativeSymlinkEscapeRejected(t *testing.T) {
	restoreSnapshotSeams(t)
	source, dest, outside := snapshotTestTree(t)
	if err := os.Mkdir(filepath.Join(source, "Contents"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..", filepath.Join(source, "Contents", "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a/../outside", filepath.Join(source, "Contents", "z")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "Contents", "outside"), []byte("inside-lexical-target"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := outsideContents(t, outside)
	if err := copyAppTree(context.Background(), source, dest); err == nil {
		t.Fatal("accepted a composed all-relative symlink escape")
	}
	if after := outsideContents(t, outside); !sameOutside(before, after) {
		t.Fatalf("snapshot wrote outside its owned tree: %v -> %v", before, after)
	}
}

func TestSnapshotDirectoryToRelativeLinkChainCannotEscape(t *testing.T) {
	restoreSnapshotSeams(t)
	source, dest, outside := snapshotTestTree(t)
	if err := os.Mkdir(filepath.Join(source, "Contents"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..", filepath.Join(source, "Contents", "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(source, "Contents", "victim"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "Contents", "victim", "inside"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := outsideContents(t, outside)
	snapshotBeforeOpen = func(rel string) {
		if rel != filepath.Join("Contents", "victim") {
			return
		}
		if err := os.RemoveAll(filepath.Join(source, "Contents", "victim")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("a/../outside", filepath.Join(source, "Contents", "victim")); err != nil {
			t.Fatal(err)
		}
	}
	if err := copyAppTree(context.Background(), source, dest); err == nil {
		t.Fatal("accepted a directory-to-relative-link escape")
	}
	if after := outsideContents(t, outside); !sameOutside(before, after) {
		t.Fatalf("snapshot wrote outside its owned tree: %v -> %v", before, after)
	}
}

func TestSnapshotInternalFrameworkSymlinksPreserved(t *testing.T) {
	restoreSnapshotSeams(t)
	source, dest, _ := snapshotTestTree(t)
	versions := filepath.Join(source, "Contents", "Frameworks", "Foo.framework", "Versions")
	if err := os.MkdirAll(filepath.Join(versions, "A"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(versions, "A", "Foo"), []byte("framework"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("A", filepath.Join(versions, "Current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("Versions/Current/Foo", filepath.Join(source, "Contents", "Frameworks", "Foo.framework", "Foo")); err != nil {
		t.Fatal(err)
	}
	if err := copyAppTree(context.Background(), source, dest); err != nil {
		t.Fatalf("normal internal framework links were rejected: %v", err)
	}
	current, err := os.Readlink(filepath.Join(dest, "Contents", "Frameworks", "Foo.framework", "Versions", "Current"))
	if err != nil || current != "A" {
		t.Fatalf("framework Current link %q, %v", current, err)
	}
	foo, err := os.Readlink(filepath.Join(dest, "Contents", "Frameworks", "Foo.framework", "Foo"))
	if err != nil || foo != "Versions/Current/Foo" {
		t.Fatalf("framework Foo link %q, %v", foo, err)
	}
}

func TestSnapshotDestinationParentSymlinkCannotEscape(t *testing.T) {
	restoreSnapshotSeams(t)
	source, dest, outside := snapshotTestTree(t)
	if err := os.Mkdir(filepath.Join(source, "victim"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "victim", "inside"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dest, "victim")); err != nil {
		t.Fatal(err)
	}
	before := outsideContents(t, outside)
	if err := copyAppTree(context.Background(), source, dest); err == nil {
		t.Fatal("snapshot followed a pre-existing destination parent symlink")
	}
	if after := outsideContents(t, outside); !sameOutside(before, after) {
		t.Fatalf("snapshot wrote outside its owned tree: %v -> %v", before, after)
	}
}

func TestSnapshotReplacedAndGrowingFilesStayBounded(t *testing.T) {
	restoreSnapshotSeams(t)
	snapshotByteBudget = 64
	payload := make([]byte, 32)
	if err := os.WriteFile(filepath.Join(t.TempDir(), "unused"), payload, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("replacement after check", func(t *testing.T) {
		source, dest, outside := snapshotTestTree(t)
		data := filepath.Join(source, "data")
		if err := os.WriteFile(data, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		before := outsideContents(t, outside)
		snapshotBeforeOpen = func(rel string) {
			if rel != "data" {
				return
			}
			replacement := filepath.Join(source, "replacement")
			if err := os.WriteFile(replacement, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(replacement, data); err != nil {
				t.Fatal(err)
			}
		}
		if err := copyAppTree(context.Background(), source, dest); err == nil {
			t.Fatal("accepted a file replaced after its first check")
		}
		if after := outsideContents(t, outside); !sameOutside(before, after) {
			t.Fatalf("snapshot wrote outside its owned tree: %v -> %v", before, after)
		}
	})

	t.Run("continued growth after opened stat", func(t *testing.T) {
		source, dest, outside := snapshotTestTree(t)
		data := filepath.Join(source, "data")
		if err := os.WriteFile(data, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		before := outsideContents(t, outside)
		snapshotBeforeOpen, snapshotBeforeCopy = nil, func(rel string) {
			if rel != "data" {
				return
			}
			f, err := os.OpenFile(data, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(make([]byte, 64)); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if err := copyAppTree(context.Background(), source, dest); err == nil {
			t.Fatal("accepted a file that grew after its opened stat")
		}
		if info, err := os.Stat(filepath.Join(dest, "data")); err == nil {
			if info.Size() > 64+1 {
				t.Fatalf("destination wrote %d bytes beyond remaining budget+1", info.Size())
			}
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if after := outsideContents(t, outside); !sameOutside(before, after) {
			t.Fatalf("snapshot wrote outside its owned tree: %v -> %v", before, after)
		}
	})

	t.Run("context cancellation", func(t *testing.T) {
		source, dest, _ := snapshotTestTree(t)
		data := filepath.Join(source, "data")
		if err := os.WriteFile(data, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		snapshotBeforeOpen, snapshotBeforeCopy = nil, func(rel string) {
			if rel == "data" {
				cancel()
			}
		}
		if err := copyAppTree(ctx, source, dest); !errors.Is(err, context.Canceled) {
			t.Fatalf("context cancellation not propagated: %v", err)
		}
	})
}

func sameOutside(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if b[key] != value {
			return false
		}
	}
	return true
}

func TestSnapshotFIFORejectedWithoutBlocking(t *testing.T) {
	restoreSnapshotSeams(t)
	source, dest, outside := snapshotTestTree(t)
	data := filepath.Join(source, "data")
	if err := os.WriteFile(data, []byte("regular"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := outsideContents(t, outside)
	snapshotBeforeOpen = func(rel string) {
		if rel != "data" {
			return
		}
		if err := os.Remove(data); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- copyAppTree(context.Background(), source, dest) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("accepted a regular-file replacement with FIFO")
		}
	case <-time.After(500 * time.Millisecond):
		// The buggy blocking open is the only reader. Unblock this owned fixture
		// so the test does not leak a goroutine, then report the hang.
		unblocked := make(chan error, 1)
		go func() {
			writer, err := os.OpenFile(data, os.O_WRONLY, 0)
			if err == nil {
				err = writer.Close()
			}
			unblocked <- err
		}()
		select {
		case <-unblocked:
		case <-time.After(2 * time.Second):
			t.Fatal("could not unblock the owned FIFO fixture")
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("buggy FIFO reader still leaked after unblock")
		}
		t.Fatal("snapshot blocked opening a regular-file replacement with FIFO")
	}
	if after := outsideContents(t, outside); !sameOutside(before, after) {
		t.Fatalf("FIFO replacement wrote outside its owned tree: %v -> %v", before, after)
	}
}
