//go:build darwin

package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

func TestJournalAtomicFailure(t *testing.T) {
	t.Run("expected revision is a compare-and-swap and revisions stay canonical", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		first := testEmptyJournal()
		first.Revision = 1
		if err := store.Save(0, first); err != nil {
			t.Fatal(err)
		}
		loaded, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if loaded.Revision != 1 || loaded.Version != JournalVersion {
			t.Fatalf("unexpected loaded journal: %#v", loaded)
		}
		if !strings.Contains(string(readJournalRaw(t, path)), `"revision":"1"`) {
			t.Fatal("revision was not persisted as a decimal string")
		}
		second := first
		second.Revision = 2
		if err := store.Save(0, second); !errors.Is(err, ErrRevisionConflict) {
			t.Fatalf("stale save = %v, want revision conflict", err)
		}
		if got := readJournalRaw(t, path); !strings.Contains(string(got), `"revision":"1"`) {
			t.Fatal("stale save changed the journal")
		}
	})

	t.Run("large revision round trips without a JSON number", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		writeJournalRaw(t, path, `{"version":1,"revision":"9007199254740993","job":null,"launch_target":null,"previous_version":null,"auto_policy":{"enabled":false},"skipped_candidates":[],"recent_commands":[],"manual_stop":null,"execution":null}`)
		loaded, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if loaded.Revision.String() != "9007199254740993" {
			t.Fatalf("revision = %s", loaded.Revision)
		}
	})

	cases := []struct {
		name string
		fail func(t *testing.T)
	}{
		{
			name: "write failure",
			fail: func(t *testing.T) {
				journalWrite = func(*os.File, []byte) (int, error) { return 0, errors.New("disk full") }
			},
		},
		{
			name: "file fsync failure",
			fail: func(t *testing.T) {
				journalFileSync = func(*os.File) error { return errors.New("fsync failed") }
			},
		},
		{
			name: "rename failure",
			fail: func(t *testing.T) {
				journalRename = func(string, string) error { return errors.New("rename failed") }
			},
		},
		{
			name: "directory fsync failure restores the old bytes",
			fail: func(t *testing.T) {
				journalDirSync = func(string) error { return errors.New("dir fsync failed") }
			},
		},
		{
			name: "temporary cleanup failure preserves the old bytes",
			fail: func(t *testing.T) {
				journalWrite = func(*os.File, []byte) (int, error) { return 0, errors.New("disk full") }
				journalRemove = func(string) error { return errors.New("cleanup failed") }
			},
		},
		{
			name: "validation failure before publication",
			fail: func(t *testing.T) {
				journalVerifyFile = func(string) error { return errors.New("unsafe staging file") }
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, path := newJournalTestStore(t)
			old := testEmptyJournal()
			old.Revision = 1
			if err := store.Save(0, old); err != nil {
				t.Fatal(err)
			}
			before := string(readJournalRaw(t, path))
			restoreJournalSeams(t)
			tc.fail(t)
			next := old
			next.Revision = 2
			next.AutoPolicy.Enabled = true
			if err := store.Save(1, next); err == nil {
				t.Fatal("save unexpectedly succeeded")
			}
			if after := string(readJournalRaw(t, path)); after != before {
				t.Fatalf("failed save changed journal:\nbefore %s\nafter  %s", before, after)
			}
		})
	}

	t.Run("unknown version and corrupt journal are preserved and never initialized", func(t *testing.T) {
		for _, raw := range []string{
			`{"version":2,"revision":"0"}`,
			`{"version":1,"revision":"0","job":null`,
			`{"version":1,"revision":"00","job":null,"launch_target":null,"previous_version":null,"auto_policy":{"enabled":false},"skipped_candidates":[],"recent_commands":[],"manual_stop":null,"execution":null}`,
			`{"version":1,"revision":"0","job":null,"launch_target":null,"previous_version":null,"auto_policy":{"enabled":false},"skipped_candidates":[],"recent_commands":[],"manual_stop":null,"extra":1}`,
		} {
			store, path := newJournalTestStore(t)
			writeJournalRaw(t, path, raw)
			if _, err := store.Load(); err == nil {
				t.Fatalf("load of %q succeeded", raw)
			}
			next := testEmptyJournal()
			next.Revision = 1
			if err := store.Save(0, next); err == nil {
				t.Fatal("save over invalid journal succeeded")
			}
			if got := string(readJournalRaw(t, path)); got != raw {
				t.Fatalf("invalid journal was modified:\nwant %s\ngot  %s", raw, got)
			}
		}
	})

	t.Run("missing parent is never initialized", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "missing", platform.ManagerStateName)
		store, err := NewJournalStore(path)
		if err != nil {
			t.Fatal(err)
		}
		loaded, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if loaded.Revision != 0 {
			t.Fatalf("missing journal revision = %d", loaded.Revision)
		}
		next := testEmptyJournal()
		next.Revision = 1
		if err := store.Save(0, next); err == nil {
			t.Fatal("save created a missing private directory")
		}
		if _, err := os.Stat(filepath.Join(root, "missing")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("missing parent was created")
		}
	})

	t.Run("revision overflow is rejected before writing", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		writeJournalRaw(t, path, `{"version":1,"revision":"18446744073709551615","job":null,"launch_target":null,"previous_version":null,"auto_policy":{"enabled":false},"skipped_candidates":[],"recent_commands":[],"manual_stop":null,"execution":null}`)
		next := testEmptyJournal()
		next.Revision = lifecycle.Revision(0)
		if err := store.Save(lifecycle.Revision(^uint64(0)), next); !errors.Is(err, ErrRevisionOverflow) {
			t.Fatalf("save = %v, want overflow", err)
		}
	})

	t.Run("target cannot change after an operation leaves waiting", func(t *testing.T) {
		store, _ := newJournalTestStore(t)
		current := testWaitingJournal()
		current.Job.State = StateStopRequested
		if err := store.Save(0, current); err != nil {
			t.Fatal(err)
		}
		next := current
		next.Revision = current.Revision + 1
		next.Job.Target = testTarget('c')
		if err := store.Save(current.Revision, next); !errors.Is(err, ErrTargetChanged) {
			t.Fatalf("save = %v, want target changed", err)
		}
		dropped := current
		dropped.Revision = current.Revision + 1
		dropped.Job = nil
		if err := store.Save(current.Revision, dropped); !errors.Is(err, ErrJournalInvalid) {
			t.Fatalf("save drop = %v, want invalid", err)
		}
	})
}

func TestJournalPublicationUncertainty(t *testing.T) {
	t.Run("pending clear sync and all later renames fail but recovery marker fences", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		old := testEmptyJournal()
		old.Revision = 1
		if err := store.Save(0, old); err != nil {
			t.Fatal(err)
		}
		before := string(readJournalRaw(t, path))
		restoreJournalSeams(t)
		journalSyncCount = 0
		journalDirSync = syncCallCounter(map[int]bool{4: true})
		renameCount := 0
		journalRename = func(from, to string) error {
			renameCount++
			if renameCount >= 4 {
				return errors.New("injected later rename failure")
			}
			return os.Rename(from, to)
		}
		next := old
		next.Revision = 2
		next.AutoPolicy.Enabled = true
		if err := store.Save(1, next); err == nil {
			t.Fatal("save unexpectedly succeeded")
		}
		if _, err := os.Lstat(store.fencePath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("pending marker should be absent in this compound sequence")
		}
		if _, err := os.Lstat(store.recoveryPath()); err != nil {
			t.Fatal("recovery evidence was not retained")
		}
		if got := string(readJournalRaw(t, path)); got == before {
			t.Fatal("expected the published new journal bytes to remain as evidence")
		}
		assertUncertainFresh(t, path)
		if _, err := store.Load(); !errors.Is(err, ErrJournalUncertain) {
			t.Fatalf("load = %v, want uncertain", err)
		}
		next2 := next
		next2.Revision = next.Revision + 1
		if err := store.Save(next.Revision, next2); !errors.Is(err, ErrJournalUncertain) {
			t.Fatalf("save over fence = %v, want uncertain", err)
		}
	})

	t.Run("rollback sync failure retains evidence and old bytes", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		old := testEmptyJournal()
		old.Revision = 1
		if err := store.Save(0, old); err != nil {
			t.Fatal(err)
		}
		before := string(readJournalRaw(t, path))
		restoreJournalSeams(t)
		journalSyncCount = 0
		journalDirSync = syncCallCounter(map[int]bool{3: true, 4: true})
		next := old
		next.Revision = 2
		next.AutoPolicy.Enabled = true
		if err := store.Save(1, next); err == nil {
			t.Fatal("save unexpectedly succeeded")
		}
		if got := string(readJournalRaw(t, path)); got != before {
			t.Fatal("rollback did not restore the old bytes")
		}
		if _, err := os.Lstat(store.recoveryPath()); err != nil {
			t.Fatal("recovery evidence was not retained")
		}
		assertUncertainFresh(t, path)
	})

	t.Run("first publication cleanup failure across remove and sync fences the result", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		restoreJournalSeams(t)
		journalSyncCount = 0
		journalDirSync = syncCallCounter(map[int]bool{3: true, 4: true})
		next := testEmptyJournal()
		next.Revision = 1
		if err := store.Save(0, next); err == nil {
			t.Fatal("save unexpectedly succeeded")
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("new first publication was not removed")
		}
		if _, err := os.Lstat(store.recoveryPath()); err != nil {
			t.Fatal("first-publication recovery evidence was not retained")
		}
		assertUncertainFresh(t, path)
	})

	t.Run("first publication remove failure keeps recovery evidence", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		restoreJournalSeams(t)
		journalSyncCount = 0
		journalDirSync = syncCallCounter(map[int]bool{3: true})
		productionRemove := journalRemove
		journalRemove = func(target string) error {
			if target == path {
				return errors.New("injected remove failure")
			}
			return productionRemove(target)
		}
		next := testEmptyJournal()
		next.Revision = 1
		if err := store.Save(0, next); err == nil {
			t.Fatal("save unexpectedly succeeded")
		}
		if _, err := os.Lstat(store.recoveryPath()); err != nil {
			t.Fatal("recovery evidence was not retained")
		}
		assertUncertainFresh(t, path)
	})

	t.Run("recovery marker cleanup failure after pending cleared is not a clean save", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		old := testEmptyJournal()
		old.Revision = 1
		if err := store.Save(0, old); err != nil {
			t.Fatal(err)
		}
		restoreJournalSeams(t)
		journalSyncCount = 0
		journalDirSync = syncCallCounter(map[int]bool{5: true})
		next := old
		next.Revision = 2
		next.AutoPolicy.Enabled = true
		if err := store.Save(1, next); err == nil {
			t.Fatal("save reported clean after recovery cleanup failure")
		}
		if _, err := os.Lstat(store.fencePath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("pending marker should have cleared before recovery cleanup")
		}
		if _, err := os.Lstat(store.recoveryPath()); err != nil {
			t.Fatal("recovery evidence was not restored after cleanup failure")
		}
		assertUncertainFresh(t, path)
	})

	t.Run("pending marker removal failure keeps both evidence files", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		old := testEmptyJournal()
		old.Revision = 1
		if err := store.Save(0, old); err != nil {
			t.Fatal(err)
		}
		restoreJournalSeams(t)
		productionRemove := journalRemove
		journalRemove = func(target string) error {
			if target == store.fencePath() {
				return errors.New("injected pending remove failure")
			}
			return productionRemove(target)
		}
		next := old
		next.Revision = 2
		next.AutoPolicy.Enabled = true
		if err := store.Save(1, next); err == nil {
			t.Fatal("save unexpectedly succeeded")
		}
		for _, marker := range []string{store.fencePath(), store.recoveryPath()} {
			if _, err := os.Lstat(marker); err != nil {
				t.Fatalf("evidence %s missing", filepath.Base(marker))
			}
		}
		assertUncertainFresh(t, path)
	})
}
