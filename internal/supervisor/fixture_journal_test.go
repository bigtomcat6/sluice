//go:build darwin && !lifecyclefixture

package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sluice/internal/fixturecoord"
	"sluice/internal/lifecycle"
)

func fixtureJournalServer(t *testing.T) *Server {
	t.Helper()
	opts := testOptions(t, nil)
	store, err := NewJournalStore(opts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	opts.Store = store
	s, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}
func fixtureAcceptEvent(s *Server) Event {
	receipt := lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("journal-fixture"), State: lifecycle.CommandStateAccepted}
	return CommandAcceptanceEvent{ExpectedRevision: s.currentJournal().Revision, Receipt: receipt, Intent: ReservationEvent{ExpectedRevision: s.currentJournal().Revision, OperationID: opA, Kind: lifecycle.MethodStart, CandidateID: "target", ConfigPath: "/tmp/private/config", StateDir: "/tmp/private/state"}}
}
func TestFixtureJournalBarrierKeepsCASButNotStatusLocks(t *testing.T) {
	s := fixtureJournalServer(t)
	entered, release := make(chan fixturecoord.CheckpointFact, 1), make(chan struct{})
	s.store.fixtureHook = func(_ context.Context, f fixturecoord.CheckpointFact) error {
		if f.Name == "journal.main.before_rename" {
			entered <- f
			<-release
			return fixturecoord.ErrAbort
		}
		return nil
	}
	done := make(chan error, 1)
	go func() { _, _, err := s.engineCommit(fixtureAcceptEvent(s)); done <- err }()
	select {
	case fact := <-entered:
		if fact.Purpose != "main" || fact.OperationID != opA.String() || fact.NextRevision != 1 || fact.Ordinal != 3 {
			t.Errorf("wrong durable checkpoint: %+v", fact)
		}
	case err := <-done:
		t.Fatalf("no main rename barrier entered: %v", err)
	case <-time.After(time.Second):
		t.Fatal("no bounded checkpoint")
	}
	status := make(chan lifecycle.Reply, 1)
	go func() { status <- s.Handle(context.Background(), statusRequest()) }()
	select {
	case response := <-status:
		if response.Error != nil {
			t.Errorf("readonly status rejected: %+v", response)
		}
		if _, ok := response.Result.(*lifecycle.StatusResult); !ok {
			t.Error("missing actual readonly status")
		}
	case <-time.After(time.Second):
		close(release)
		<-done
		t.Fatal("readonly status waits for journal barrier")
	}
	if s.writeMu.TryLock() {
		s.writeMu.Unlock()
		t.Error("publication lost transaction serialization")
	}
	if s.store.mu.TryLock() {
		s.store.mu.Unlock()
		t.Error("publication lost Store serialization")
	}
	close(release)
	err := <-done
	if !errors.Is(err, fixturecoord.ErrAbort) || errors.Is(err, ErrJournalIO) {
		t.Fatalf("counterfeit journal outcome: %v", err)
	}
	if s.currentJournal().Revision != 0 {
		t.Fatal("failed fixture publication became clean success")
	}
	for _, path := range []string{s.store.fencePath(), s.store.recoveryPath()} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("abort lost marker %s: %v", path, err)
		}
	}
	temps, _ := filepath.Glob(filepath.Join(filepath.Dir(s.store.path), ".manager-state-*"))
	if len(temps) == 0 {
		t.Fatal("abort removed original temp evidence")
	}
	_, _, err = s.engineCommit(fixtureAcceptEvent(s))
	if !errors.Is(err, fixturecoord.ErrAbort) {
		t.Fatalf("fixture abort wasn't sticky: %v", err)
	}
}
func TestFixtureJournalCheckpointPurposeAndActualBoundary(t *testing.T) {
	s := fixtureJournalServer(t)
	var names []string
	s.store.fixtureHook = func(_ context.Context, f fixturecoord.CheckpointFact) error {
		names = append(names, f.Name)
		if f.Purpose != "main" || f.OperationID != opA.String() || f.NextRevision != 1 {
			return fixturecoord.ErrAbort
		}
		if f.Name == "journal.main.after_rename_before_dirsync" {
			if _, err := os.Stat(s.store.path); err != nil {
				t.Error("after rename before actual rename")
			}
		}
		if f.Name == "journal.main.after_dirsync_before_marker_clear" {
			if _, err := os.Stat(s.store.fencePath()); err != nil {
				t.Error("marker already cleared")
			}
		}
		if f.Name == "journal.main.after_marker_clear" {
			if _, err := os.Stat(s.store.fencePath()); !os.IsNotExist(err) {
				t.Error("marker clear checkpoint too early")
			}
		}
		return nil
	}
	_, _, err := s.engineCommit(fixtureAcceptEvent(s))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"journal.main.before_fsync", "journal.main.after_fsync", "journal.main.before_rename", "journal.main.after_rename_before_dirsync", "journal.main.after_dirsync_before_marker_clear", "journal.main.after_marker_clear"}
	if len(names) != len(want) {
		t.Fatalf("checkpoint purposes not connected: %v", names)
	}
	for i, name := range names {
		if name != want[i] {
			t.Fatalf("phase %d =%s", i, name)
		}
	}
}

func TestFixtureJournalEveryAbortBoundaryPreservesEvidenceAndPreventsLaterEffects(t *testing.T) {
	names := []string{"journal.main.before_fsync", "journal.main.after_fsync", "journal.main.before_rename", "journal.main.after_rename_before_dirsync", "journal.main.after_dirsync_before_marker_clear", "journal.main.after_marker_clear"}
	for index, name := range names {
		t.Run(name, func(t *testing.T) {
			s := fixtureJournalServer(t)
			first := emptyJournal()
			first.Revision = 1
			if err := s.store.Save(0, first); err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			s.journal = first
			s.mu.Unlock()
			old, err := os.ReadFile(s.store.path)
			if err != nil {
				t.Fatal(err)
			}
			s.store.fixtureHook = func(_ context.Context, f fixturecoord.CheckpointFact) error {
				if f.Name == name {
					return fixturecoord.ErrAbort
				}
				return nil
			}
			_, _, err = s.engineCommit(fixtureAcceptEvent(s))
			if !errors.Is(err, fixturecoord.ErrAbort) || errors.Is(err, ErrJournalIO) {
				t.Fatalf("abort boundary =%v", err)
			}
			if s.currentJournal().Revision != 1 {
				t.Fatal("aborted publication updated memory authority")
			}
			current, err := os.ReadFile(s.store.path)
			if err != nil {
				t.Fatal(err)
			}
			if index < 3 && string(current) != string(old) {
				t.Fatal("before rename changed main authority")
			}
			if index >= 3 && string(current) == string(old) {
				t.Fatal("after rename did not actually rename")
			}
			for _, marker := range []string{s.store.fencePath(), s.store.recoveryPath()} {
				_, err := os.Stat(marker)
				if index >= 2 && index < 5 && err != nil {
					t.Fatalf("abort erased durable fence: %v", err)
				}
				if index == 5 && !os.IsNotExist(err) {
					t.Fatalf("after-clear boundary is not after clear: %v", err)
				}
			}
			if _, err := s.store.MigrateV2(1); !errors.Is(err, fixturecoord.ErrAbort) {
				t.Fatalf("migration bypassed abort: %v", err)
			}
			if err := s.engine.Step(context.Background(), time.Now()); !errors.Is(err, fixturecoord.ErrAbort) {
				t.Fatalf("engine continued after instrumentation abort: %v", err)
			}
			if s.host.StartCount() != 0 {
				t.Fatal("engine entered an effect after abort")
			}
			if response := s.Handle(context.Background(), statusRequest()); response.Error != nil {
				t.Fatal("readonly status lost after abort")
			}
		})
	}
}
