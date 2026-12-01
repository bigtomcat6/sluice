package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestAllocationPublicationPendingMissingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	pending, err := AllocationPublicationPending(context.Background(), path)
	if err != nil || pending {
		t.Fatalf("missing database: pending=%v err=%v", pending, err)
	}

	// A sidecar without its main file is not a fresh database and must fail
	// closed rather than being mistaken for "no journal".
	if err := os.WriteFile(path+"-wal", []byte("PRIVATE_SENTINEL"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := AllocationPublicationPending(context.Background(), path); err == nil {
		t.Fatal("sidecar without main database was accepted")
	}
}

func TestAllocationPublicationPendingPreJournalSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := allocationV10Store(t, path)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	before := takeMigrationSourceSnapshot(t, path)
	pending, err := AllocationPublicationPending(context.Background(), path)
	if err != nil || pending {
		t.Fatalf("version 10 database: pending=%v err=%v", pending, err)
	}
	// The reader copies the database instead of opening it in place. It must
	// never migrate, checkpoint or repair the version-10 bytes.
	requireMigrationSourceUnchanged(t, before, path)
}

func TestAllocationPublicationPendingPreparedBaseAndCandidate(t *testing.T) {
	ctx := context.Background()
	base := allocationDiskRevision("journal-base")
	candidate := allocationDiskRevision("journal-candidate")
	rules := allocationRulesFixture()
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	mustResolveAllocationRules(t, s, base, rules)
	mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: base, CandidateDiskRevision: candidate, Rules: rules})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	before := takeMigrationSourceSnapshot(t, path)
	pending, err := AllocationPublicationPending(ctx, path)
	if err != nil || !pending {
		t.Fatalf("prepared base journal: pending=%v err=%v", pending, err)
	}
	requireMigrationSourceUnchanged(t, before, path)

	// Normal Core recovery against the base document withdraws the candidate.
	recovered := openTestStore(t, path)
	mustResolveAllocationRules(t, recovered, base, rules)
	if err := recovered.Close(); err != nil {
		t.Fatal(err)
	}
	if pending, err := AllocationPublicationPending(ctx, path); err != nil || pending {
		t.Fatalf("withdrawn journal: pending=%v err=%v", pending, err)
	}

	// A second preparation whose candidate became the disk document activates
	// on normal recovery and also leaves no pending journal.
	nextCandidate := allocationDiskRevision("journal-candidate-2")
	staged := openTestStore(t, path)
	mustStageAllocationRules(t, staged, AllocationPublication{BaseDiskRevision: base, CandidateDiskRevision: nextCandidate, Rules: rules})
	if err := staged.Close(); err != nil {
		t.Fatal(err)
	}
	if pending, err := AllocationPublicationPending(ctx, path); err != nil || !pending {
		t.Fatalf("prepared candidate journal: pending=%v err=%v", pending, err)
	}
	activated := openTestStore(t, path)
	mustResolveAllocationRules(t, activated, nextCandidate, rules)
	if err := activated.Close(); err != nil {
		t.Fatal(err)
	}
	if pending, err := AllocationPublicationPending(ctx, path); err != nil || pending {
		t.Fatalf("activated journal: pending=%v err=%v", pending, err)
	}
}

func TestAllocationPublicationPendingRejectsSymlinkedSources(t *testing.T) {
	ctx := context.Background()
	realDir := t.TempDir()
	realPath := filepath.Join(realDir, "router.db")
	s := openTestStore(t, realPath)
	base := allocationDiskRevision("symlink-base")
	candidate := allocationDiskRevision("symlink-candidate")
	mustResolveAllocationRules(t, s, base, allocationRulesFixture())
	mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: base, CandidateDiskRevision: candidate, Rules: allocationRulesFixture()})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	t.Run("main symlink", func(t *testing.T) {
		dir := t.TempDir()
		link := filepath.Join(dir, "router.db")
		if err := os.Symlink(realPath, link); err != nil {
			t.Fatal(err)
		}
		if _, err := AllocationPublicationPending(ctx, link); err == nil {
			t.Fatal("symlinked database was accepted and its pending journal could be hidden")
		}
	})
	t.Run("dangling main symlink", func(t *testing.T) {
		dir := t.TempDir()
		link := filepath.Join(dir, "router.db")
		if err := os.Symlink(filepath.Join(realDir, "absent.db"), link); err != nil {
			t.Fatal(err)
		}
		if _, err := AllocationPublicationPending(ctx, link); err == nil {
			t.Fatal("dangling symlink was mistaken for a fresh database")
		}
	})
	t.Run("sidecar symlink", func(t *testing.T) {
		dir := t.TempDir()
		main := filepath.Join(dir, "router.db")
		if err := os.WriteFile(main, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realPath, main+"-wal"); err != nil {
			t.Fatal(err)
		}
		if _, err := AllocationPublicationPending(ctx, main); err == nil {
			t.Fatal("symlinked sidecar was accepted")
		}
	})
}

func TestAllocationPublicationPendingFailsClosed(t *testing.T) {
	ctx := context.Background()
	t.Run("malformed bytes", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		if err := os.WriteFile(path, []byte("not a database"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := AllocationPublicationPending(ctx, path); err == nil {
			t.Fatal("malformed database was accepted")
		}
	})
	t.Run("newer schema", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		s := openTestStore(t, path)
		if _, err := s.db.Exec(`UPDATE schema_migrations SET version=999 WHERE version=(SELECT MAX(version) FROM schema_migrations)`); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		_, err := AllocationPublicationPending(ctx, path)
		requireCode(t, err, CodeSchemaTooNew)
	})
	t.Run("corrupt pre-journal surface", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		s := allocationV10Store(t, path)
		if _, err := s.db.Exec(`CREATE TABLE foreign_object(x INTEGER)`); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := AllocationPublicationPending(ctx, path); err == nil {
			t.Fatal("corrupt version-10 schema was accepted as pre-journal")
		}
	})
	t.Run("journal surface malformed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		s := openTestStore(t, path)
		revision := allocationDiskRevision("partial")
		if _, err := s.db.Exec(`UPDATE allocation_publication SET pending_base_disk_revision=?,pending_candidate_disk_revision=?,pending_rules_json='[]' WHERE singleton=1`, revision, revision); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		_, err := AllocationPublicationPending(ctx, path)
		requireCode(t, err, CodeSchemaMalformed)
	})
}
