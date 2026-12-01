package privacy

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func mustDurableAncestor(t *testing.T, dir string) *os.Root {
	t.Helper()
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatalf("create durable ancestor fixture: %v", err)
	}
	anchor, err := os.OpenRoot(parent)
	if err != nil {
		t.Fatalf("open durable ancestor fixture: %v", err)
	}
	// Closing the caller's handle at test cleanup proves that OpenRepository
	// retained an independent handle for the repository's lifetime.
	t.Cleanup(func() { _ = anchor.Close() })
	return anchor
}

func mustOpenPrivacy(t *testing.T, dir string) *Repository {
	t.Helper()
	return mustOpenPrivacyWithOptions(t, dir, RepositoryOptions{})
}

func mustOpenPrivacyWithOptions(t *testing.T, dir string, opts RepositoryOptions) *Repository {
	t.Helper()
	if opts.DurableAncestor == nil {
		opts.DurableAncestor = mustDurableAncestor(t, dir)
	}
	repo, err := OpenRepository(dir, opts)
	if err != nil {
		t.Fatalf("open privacy repository: %v", err)
	}
	if repo == nil {
		t.Fatal("open returned a nil repository and nil error")
	}
	t.Cleanup(repo.closeHandles)
	return repo
}

func TestPrivacyRepositoryCASAndFailure(t *testing.T) {
	t.Run("concurrent CAS admits one writer", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		before := repo.Inspect()
		start := make(chan struct{})
		type result struct {
			snap Snapshot
			err  error
		}
		results := make(chan result, 2)
		for _, enabled := range []bool{true, false} {
			enabled := enabled
			go func() {
				<-start
				s := repo.Inspect().Settings
				s.Enabled = enabled
				snap, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: s})
				results <- result{snap: snap, err: err}
			}()
		}
		close(start)
		var successes, conflicts int
		var winner, conflict result
		for i := 0; i < 2; i++ {
			got := <-results
			switch {
			case got.err == nil:
				successes++
				winner = got
			case StatusCode(got.err) == http.StatusConflict:
				conflicts++
				conflict = got
			default:
				t.Fatalf("unexpected CAS error: %v", got.err)
			}
		}
		if successes != 1 || conflicts != 1 {
			t.Fatalf("CAS successes=%d conflicts=%d, want 1/1", successes, conflicts)
		}
		if winner.snap.Revision == "" || winner.snap.Revision == before.Revision {
			t.Fatal("successful CAS did not publish a new revision")
		}
		if got := repo.Inspect(); got.Revision != winner.snap.Revision || got.Settings.Enabled != winner.snap.Settings.Enabled {
			t.Fatal("repository did not publish the winning writer")
		}
		if conflict.snap.Revision != winner.snap.Revision || !conflict.snap.Available {
			t.Fatal("conflict did not report the current committed revision")
		}
	})

	t.Run("freeze is immutable", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		old := repo.Freeze()
		oldRevision := old.Revision()
		newSnap := updateWithSettings(t, repo, oldRevision, func(s *Settings) {
			s.Enabled = true
			s.Words = []string{"after-freeze"}
		})
		if old.Revision() != oldRevision || old.data.settings.Enabled || len(old.data.settings.Words) != 0 {
			t.Fatal("an update changed an already frozen policy")
		}
		if newSnap.Revision == oldRevision || !repo.Freeze().data.settings.Enabled {
			t.Fatal("update did not publish a new frozen policy")
		}
	})

	t.Run("operational failures preserve revision and close admission", func(t *testing.T) {
		injected := errors.New("synthetic filesystem fault")
		tests := []struct {
			name string
			set  func(repo *Repository, fail func() error)
		}{
			{"temporary creation", func(repo *Repository, fail func() error) {
				repo.fs.createTemp = func(_ *os.Root, _ string) (*os.File, error) { return nil, fail() }
			}},
			{"temporary write", func(repo *Repository, fail func() error) {
				repo.fs.write = func(*os.File, []byte) (int, error) { return 0, fail() }
			}},
			{"file fsync", func(repo *Repository, fail func() error) {
				repo.fs.syncFile = func(*os.File) error { return fail() }
			}},
			{"atomic publication", func(repo *Repository, fail func() error) {
				repo.fs.rename = func(_ *os.Root, _, _ string) error { return fail() }
			}},
			{"directory fsync", func(repo *Repository, fail func() error) {
				repo.fs.syncDir = func(*os.Root) error { return fail() }
			}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
				before := repo.Inspect()
				keyBefore, err := repo.DeriveKey("tokens")
				if err != nil {
					t.Fatalf("derive before: %v", err)
				}
				var once sync.Once
				fail := func() error {
					var out error
					once.Do(func() { out = injected })
					if out == nil {
						return nil
					}
					return out
				}
				tc.set(repo, fail)
				s := before.Settings
				s.Enabled = true
				got, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: s})
				if err == nil || StatusCode(err) != http.StatusServiceUnavailable {
					t.Fatalf("fault: err = %v, want 503", err)
				}
				if got.Revision != before.Revision {
					t.Fatalf("failure changed revision: got %q want %q", got.Revision, before.Revision)
				}
				if got.Available || got.ErrorCode != CodeConfigurationUnavailable {
					t.Fatalf("failure did not leave an unavailable snapshot: %+v", got)
				}
				if _, err := repo.DeriveKey("tokens"); err == nil || StatusCode(err) != http.StatusServiceUnavailable {
					t.Fatalf("unavailable repository still derived a data key: %v", err)
				}

				// The caller recovers the same repository by retrying with the
				// still-published revision; the injected fault fires only once.
				repo.fs = defaultRepositoryFS()
				s = repo.Inspect().Settings
				s.Enabled = true
				s.Words = []string{"recovered"}
				recovered, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: s})
				if err != nil {
					t.Fatalf("retry: %v", err)
				}
				if !recovered.Available || recovered.Revision == before.Revision {
					t.Fatal("retry did not restore availability with a new revision")
				}
				afterKey, err := repo.DeriveKey("tokens")
				if err != nil || string(afterKey) != string(keyBefore) {
					t.Fatal("settings retry changed the root key")
				}
			})
		}
	})

	t.Run("derived keys are independent and copied", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		tokens, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatalf("tokens key: %v", err)
		}
		cache, err := repo.DeriveKey("cache")
		if err != nil {
			t.Fatalf("cache key: %v", err)
		}
		if len(tokens) != 32 || len(cache) != 32 || string(tokens) == string(cache) {
			t.Fatal("derived keys are not independent 32-byte values")
		}
		root, err := os.ReadFile(filepath.Join(repo.stateDir, privateKeyName))
		if err != nil {
			t.Fatalf("read key fixture: %v", err)
		}
		if string(tokens) == string(root) || string(cache) == string(root) {
			t.Fatal("derived key exposes the root key")
		}
		tokens[0] ^= 0xff
		tokensAgain, err := repo.DeriveKey("tokens")
		if err != nil || string(tokensAgain) == string(tokens) {
			t.Fatal("DeriveKey returned shared key material")
		}
		if _, err := repo.DeriveKey("other"); err == nil || StatusCode(err) != http.StatusBadRequest {
			t.Fatalf("invalid purpose: err = %v, want 400", err)
		}
	})

	t.Run("failed settings publication cannot reopen available", func(t *testing.T) {
		injected := errors.New("synthetic settings publication fault")
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		keyBefore, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatal("derive before")
		}
		defaultFS := defaultRepositoryFS()
		settingsRenamed := false
		repo.fs.rename = func(root *os.Root, oldName, newName string) error {
			err := root.Rename(oldName, newName)
			if err == nil && newName == privateSettingsName {
				settingsRenamed = true
			}
			return err
		}
		repo.fs.syncDir = func(root *os.Root) error {
			if settingsRenamed {
				settingsRenamed = false
				return injected
			}
			return defaultFS.syncDir(root)
		}
		s := before.Settings
		s.Enabled = true
		s.Words = []string{"failed candidate"}
		got, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: s})
		if err == nil || StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("settings publication fault: err = %v, want 503", err)
		}
		if got.Revision != before.Revision || got.Available {
			t.Fatal("failed settings publication advanced the live snapshot")
		}

		restarted := mustOpenPrivacy(t, dir)
		candidate := restarted.Inspect()
		if candidate.Available || candidate.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("failed settings candidate reopened available: %+v", candidate)
		}
		recovered, err := restarted.Update(context.Background(), UpdateRequest{
			BaseRevision: candidate.Revision,
			Settings:     s,
		})
		if err != nil {
			t.Fatalf("settings recovery without key rotation: %v", err)
		}
		if !recovered.Available {
			t.Fatal("settings recovery did not republish")
		}
		keyAfter, err := restarted.DeriveKey("tokens")
		if err != nil || string(keyAfter) != string(keyBefore) {
			t.Fatal("settings transaction recovery rotated the key")
		}
	})

	t.Run("late settings marker removal failure commits with cleanup warning", func(t *testing.T) {
		injected := errors.New("synthetic late settings marker fault")
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		keyBefore, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatal("derive before")
		}
		defaultFS := defaultRepositoryFS()
		repo.fs.remove = func(root *os.Root, name string) error {
			if name == privateRepairName {
				return injected
			}
			return defaultFS.remove(root, name)
		}
		s := before.Settings
		s.Enabled = true
		s.Words = []string{"committed candidate"}
		got, err := repo.Update(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     s,
		})
		if err != nil {
			t.Fatalf("late settings marker fault returned a save error: %v", err)
		}
		if got.Revision == before.Revision || !got.Available || got.ErrorCode != "" ||
			got.WarningCode != WarningCleanupPending {
			t.Fatalf("late settings marker failure was not a committed cleanup warning: %+v", got)
		}
		if live := repo.Inspect(); live.Revision != got.Revision || !live.Available ||
			live.WarningCode != WarningCleanupPending {
			t.Fatalf("live snapshot lost the committed cleanup warning: %+v", live)
		}
		keyAfter, err := repo.DeriveKey("tokens")
		if err != nil || string(keyAfter) != string(keyBefore) {
			t.Fatal("settings commit rotated the retained key")
		}

		// A new process has no in-memory knowledge that its marker came from a
		// committed save. The residual marker keeps it unavailable.
		restarted := mustOpenPrivacy(t, dir)
		candidate := restarted.Inspect()
		if candidate.Available || candidate.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("residual committed marker reopened available: %+v", candidate)
		}
		recovered, err := restarted.Update(context.Background(), UpdateRequest{
			BaseRevision: candidate.Revision,
			Settings:     s,
		})
		if err != nil || !recovered.Available || recovered.WarningCode != "" {
			t.Fatalf("recover committed settings marker: avail=%v warning=%q err=%v",
				recovered.Available, recovered.WarningCode, err)
		}
		keyAfter, err = restarted.DeriveKey("tokens")
		if err != nil || string(keyAfter) != string(keyBefore) {
			t.Fatal("late settings marker recovery rotated the key")
		}
	})

	t.Run("committed cleanup warning allows the next save but not stale CAS", func(t *testing.T) {
		injected := errors.New("synthetic committed cleanup marker fault")
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		keyBefore, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatal("derive before")
		}
		defaultFS := defaultRepositoryFS()
		repo.fs.remove = func(root *os.Root, name string) error {
			if name == privateRepairName {
				return injected
			}
			return defaultFS.remove(root, name)
		}
		s := before.Settings
		s.Enabled = true
		warned, err := repo.Update(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     s,
		})
		if err != nil || !warned.Available || warned.WarningCode != WarningCleanupPending {
			t.Fatalf("committed warning setup: warning=%q err=%v", warned.WarningCode, err)
		}

		nextSettings := warned.Settings
		nextSettings.Words = []string{"after warning"}
		if _, err := repo.Update(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     nextSettings,
		}); err == nil || StatusCode(err) != http.StatusConflict {
			t.Fatalf("stale base after warning: err = %v, want 409", err)
		}
		keyAfterConflict, err := repo.DeriveKey("tokens")
		if err != nil || string(keyAfterConflict) != string(keyBefore) {
			t.Fatal("stale conflict after warning rotated the key")
		}
		if live := repo.Inspect(); live.WarningCode != WarningCleanupPending || !live.Available {
			t.Fatalf("stale conflict cleared or changed the committed warning: %+v", live)
		}

		repo.fs = defaultRepositoryFS()
		next, err := repo.Update(context.Background(), UpdateRequest{
			BaseRevision: warned.Revision,
			Settings:     nextSettings,
		})
		if err != nil || !next.Available || next.WarningCode != "" || next.Revision == warned.Revision {
			t.Fatalf("next save after warning: avail=%v warning=%q revision=%q err=%v",
				next.Available, next.WarningCode, next.Revision, err)
		}
		keyAfterSave, err := repo.DeriveKey("tokens")
		if err != nil || string(keyAfterSave) != string(keyBefore) {
			t.Fatal("settings save after warning rotated the retained key")
		}
		restarted := mustOpenPrivacy(t, dir)
		if reopened := restarted.Inspect(); !reopened.Available || reopened.Revision != next.Revision {
			t.Fatalf("confirmed cleanup did not leave a clean reopen: %+v", reopened)
		}
	})

	t.Run("late settings cleanup sync failure after unlink commits with warning", func(t *testing.T) {
		injected := errors.New("synthetic late settings cleanup sync fault")
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		keyBefore, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatal("derive before")
		}
		defaultFS := defaultRepositoryFS()
		markerRemoved := false
		repo.fs.remove = func(root *os.Root, name string) error {
			err := defaultFS.remove(root, name)
			if err == nil && name == privateRepairName {
				markerRemoved = true
			}
			return err
		}
		repo.fs.syncDir = func(root *os.Root) error {
			if markerRemoved {
				markerRemoved = false
				return injected
			}
			return defaultFS.syncDir(root)
		}
		s := before.Settings
		s.Enabled = true
		s.Words = []string{"cleaned candidate"}
		got, err := repo.Update(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     s,
		})
		if err != nil {
			t.Fatalf("late settings cleanup sync fault returned a save error: %v", err)
		}
		if got.Revision == before.Revision || !got.Available || got.ErrorCode != "" ||
			got.WarningCode != WarningCleanupPending {
			t.Fatalf("late settings cleanup sync fault was not a committed warning: %+v", got)
		}

		// The unlink itself succeeded. A new process finds no marker and a
		// strict valid pair, so it may open available; this is not a claim that
		// every crash ordering has that outcome.
		restarted := mustOpenPrivacy(t, dir)
		reopened := restarted.Inspect()
		if !reopened.Available || reopened.Revision != got.Revision ||
			reopened.WarningCode != "" {
			t.Fatalf("cleanup sync fault with marker absent did not reopen the committed pair: %+v", reopened)
		}
		keyAfter, err := restarted.DeriveKey("tokens")
		if err != nil || string(keyAfter) != string(keyBefore) {
			t.Fatal("settings cleanup recovery rotated the key")
		}
	})

	t.Run("late key marker removal failure commits with cleanup warning", func(t *testing.T) {
		injected := errors.New("synthetic late marker fault")
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		oldKey, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatal("derive before")
		}
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatal("remove key fixture")
		}
		repo = mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		defaultFS := defaultRepositoryFS()
		repo.fs.remove = func(root *os.Root, name string) error {
			if name == privateRepairName {
				return injected
			}
			return defaultFS.remove(root, name)
		}
		got, err := repo.Update(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     privacySettingsFixture(),
			RepairKey:    true,
		})
		if err != nil {
			t.Fatalf("late key marker fault returned a save error: %v", err)
		}
		if got.Revision == before.Revision || !got.Available || got.ErrorCode != "" ||
			got.WarningCode != WarningCleanupPending {
			t.Fatalf("late key marker failure was not a committed warning: %+v", got)
		}
		committedKey, err := repo.DeriveKey("tokens")
		if err != nil || string(committedKey) == string(oldKey) {
			t.Fatal("committed key repair did not rotate the key")
		}

		restarted := mustOpenPrivacy(t, dir)
		candidate := restarted.Inspect()
		if candidate.Available || candidate.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("residual key marker reopened available: %+v", candidate)
		}
		if _, err := restarted.Update(context.Background(), UpdateRequest{
			BaseRevision: candidate.Revision,
			Settings:     privacySettingsFixture(),
		}); err == nil || StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("residual key marker accepted implicit settings repair: err = %v", err)
		}
		recovered, err := restarted.Update(context.Background(), UpdateRequest{
			BaseRevision: candidate.Revision,
			Settings:     privacySettingsFixture(),
			RepairKey:    true,
		})
		if err != nil || !recovered.Available || recovered.WarningCode != "" {
			t.Fatalf("recover residual key marker: avail=%v warning=%q err=%v",
				recovered.Available, recovered.WarningCode, err)
		}
		repairedKey, err := restarted.DeriveKey("tokens")
		if err != nil || string(repairedKey) == string(committedKey) {
			t.Fatal("explicit recovery did not rotate the key again")
		}
	})

	t.Run("late key cleanup sync failure after unlink commits with warning", func(t *testing.T) {
		injected := errors.New("synthetic late key cleanup sync fault")
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		oldKey, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatal("derive before")
		}
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatal("remove key fixture")
		}
		repo = mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		defaultFS := defaultRepositoryFS()
		markerRemoved := false
		repo.fs.remove = func(root *os.Root, name string) error {
			err := defaultFS.remove(root, name)
			if err == nil && name == privateRepairName {
				markerRemoved = true
			}
			return err
		}
		repo.fs.syncDir = func(root *os.Root) error {
			if markerRemoved {
				markerRemoved = false
				return injected
			}
			return defaultFS.syncDir(root)
		}
		got, err := repo.Update(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     privacySettingsFixture(),
			RepairKey:    true,
		})
		if err != nil {
			t.Fatalf("late key cleanup sync fault returned a save error: %v", err)
		}
		if got.Revision == before.Revision || !got.Available || got.ErrorCode != "" ||
			got.WarningCode != WarningCleanupPending {
			t.Fatalf("late key cleanup sync fault was not a committed warning: %+v", got)
		}
		committedKey, err := repo.DeriveKey("tokens")
		if err != nil || string(committedKey) == string(oldKey) {
			t.Fatal("committed key repair did not rotate the key")
		}

		restarted := mustOpenPrivacy(t, dir)
		reopened := restarted.Inspect()
		if !reopened.Available || reopened.Revision != got.Revision ||
			reopened.WarningCode != "" {
			t.Fatalf("key cleanup sync fault with marker absent did not reopen committed pair: %+v", reopened)
		}
		reopenedKey, err := restarted.DeriveKey("tokens")
		if err != nil || string(reopenedKey) != string(committedKey) {
			t.Fatal("reopened key pair was inconsistent")
		}
	})

	t.Run("compound late cleanup failure commits without rearm for settings", func(t *testing.T) {
		syncFault := errors.New("synthetic late cleanup sync fault")
		createFault := errors.New("synthetic rearm create fault")
		writeFault := errors.New("synthetic rearm write fault")
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		keyBefore, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatal("derive before")
		}
		defaultFS := defaultRepositoryFS()
		markerRemoved := false
		lateSyncFailed := false
		rearmAttempted := 0
		repo.fs.remove = func(root *os.Root, name string) error {
			err := defaultFS.remove(root, name)
			if err == nil && name == privateRepairName {
				markerRemoved = true
			}
			return err
		}
		repo.fs.syncDir = func(root *os.Root) error {
			if markerRemoved {
				markerRemoved = false
				lateSyncFailed = true
				return syncFault
			}
			return defaultFS.syncDir(root)
		}
		repo.fs.createTemp = func(root *os.Root, name string) (*os.File, error) {
			if lateSyncFailed {
				rearmAttempted++
				return nil, createFault
			}
			return defaultFS.createTemp(root, name)
		}
		repo.fs.write = func(f *os.File, data []byte) (int, error) {
			if lateSyncFailed {
				rearmAttempted++
				return 0, writeFault
			}
			return defaultFS.write(f, data)
		}
		s := before.Settings
		s.Enabled = true
		got, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: s})
		if err != nil {
			t.Fatalf("compound settings cleanup fault returned a save error: %v", err)
		}
		if got.Revision == before.Revision || !got.Available || got.ErrorCode != "" ||
			got.WarningCode != WarningCleanupPending {
			t.Fatalf("compound settings cleanup fault was not a committed warning: %+v", got)
		}
		if rearmAttempted != 0 {
			t.Fatalf("post-commit cleanup attempted %d compensating writes", rearmAttempted)
		}

		// The unlink succeeded before its sync failed, so a new process sees no
		// marker and a strict valid pair. No compensating marker is required.
		restarted := mustOpenPrivacy(t, dir)
		candidate := restarted.Inspect()
		if !candidate.Available || candidate.Revision != got.Revision ||
			candidate.WarningCode != "" {
			t.Fatalf("compound settings failure did not reopen the committed pair: %+v", candidate)
		}
		keyAfter, err := restarted.DeriveKey("tokens")
		if err != nil || string(keyAfter) != string(keyBefore) {
			t.Fatal("compound settings recovery mismatched or rotated the key")
		}
	})

	t.Run("compound late cleanup failure commits without rearm for key repair", func(t *testing.T) {
		syncFault := errors.New("synthetic late key cleanup sync fault")
		createFault := errors.New("synthetic key rearm create fault")
		writeFault := errors.New("synthetic key rearm write fault")
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		oldKey, err := repo.DeriveKey("cache")
		if err != nil {
			t.Fatal("derive before")
		}
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatal("remove key fixture")
		}
		repo = mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		defaultFS := defaultRepositoryFS()
		markerRemoved := false
		lateSyncFailed := false
		rearmAttempted := 0
		repo.fs.remove = func(root *os.Root, name string) error {
			err := defaultFS.remove(root, name)
			if err == nil && name == privateRepairName {
				markerRemoved = true
			}
			return err
		}
		repo.fs.syncDir = func(root *os.Root) error {
			if markerRemoved {
				markerRemoved = false
				lateSyncFailed = true
				return syncFault
			}
			return defaultFS.syncDir(root)
		}
		repo.fs.createTemp = func(root *os.Root, name string) (*os.File, error) {
			if lateSyncFailed {
				rearmAttempted++
				return nil, createFault
			}
			return defaultFS.createTemp(root, name)
		}
		repo.fs.write = func(f *os.File, data []byte) (int, error) {
			if lateSyncFailed {
				rearmAttempted++
				return 0, writeFault
			}
			return defaultFS.write(f, data)
		}
		got, err := repo.Update(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     privacySettingsFixture(),
			RepairKey:    true,
		})
		if err != nil {
			t.Fatalf("compound key cleanup fault returned a save error: %v", err)
		}
		if got.Revision == before.Revision || !got.Available || got.ErrorCode != "" ||
			got.WarningCode != WarningCleanupPending {
			t.Fatalf("compound key cleanup fault was not a committed warning: %+v", got)
		}
		if rearmAttempted != 0 {
			t.Fatalf("post-commit key cleanup attempted %d compensating writes", rearmAttempted)
		}
		committedKey, err := repo.DeriveKey("cache")
		if err != nil || string(committedKey) == string(oldKey) {
			t.Fatal("committed key repair did not rotate the key")
		}

		restarted := mustOpenPrivacy(t, dir)
		candidate := restarted.Inspect()
		if !candidate.Available || candidate.Revision != got.Revision ||
			candidate.WarningCode != "" {
			t.Fatalf("compound key failure did not reopen the committed pair: %+v", candidate)
		}
		reopenedKey, err := restarted.DeriveKey("cache")
		if err != nil || string(reopenedKey) != string(committedKey) {
			t.Fatal("compound key recovery preserved the wrong key")
		}
	})

	t.Run("cancellation before the transaction leaves the old policy", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		before := repo.Inspect()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		s := before.Settings
		s.Enabled = true
		got, err := repo.Update(ctx, UpdateRequest{BaseRevision: before.Revision, Settings: s})
		if err == nil || StatusCode(err) != 499 {
			t.Fatalf("canceled update: err = %v, want client cancellation", err)
		}
		if got.Revision != before.Revision || !got.Available {
			t.Fatal("pre-transaction cancellation changed the published policy")
		}
		if repo.Inspect().Settings.Enabled {
			t.Fatal("pre-transaction cancellation published settings")
		}
	})

	t.Run("cancellation after the transaction starts is unavailable", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		before := repo.Inspect()
		ctx, cancel := context.WithCancel(context.Background())
		repo.fs.syncFile = func(f *os.File) error {
			cancel()
			return f.Sync()
		}
		s := before.Settings
		s.Enabled = true
		got, err := repo.Update(ctx, UpdateRequest{BaseRevision: before.Revision, Settings: s})
		if err == nil || StatusCode(err) != 499 {
			t.Fatalf("canceled update: err = %v, want client cancellation", err)
		}
		if got.Revision != before.Revision || got.Available ||
			got.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("transaction cancellation left misleading state: %+v", got)
		}
		if repo.Inspect().Settings.Enabled {
			t.Fatal("canceled transaction published settings")
		}
	})

	t.Run("cancellation after the settings data rename stays pre-commit", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		ctx, cancel := context.WithCancel(context.Background())
		defaultFS := defaultRepositoryFS()
		renamed := false
		repo.fs.rename = func(root *os.Root, oldName, newName string) error {
			if err := defaultFS.rename(root, oldName, newName); err != nil {
				return err
			}
			if newName == privateSettingsName {
				renamed = true
				cancel()
			}
			return nil
		}
		published, aborted := 0, 0
		settings := before.Settings
		settings.Enabled = true
		got, err := repo.updateWithKeyPreparation(ctx, UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     settings,
		}, func(context.Context, []byte, bool) (func(), func(), error) {
			return func() { published++ }, func() { aborted++ }, nil
		})
		if err == nil || StatusCode(err) != 499 {
			t.Fatalf("post-rename cancellation: err = %v, want 499", err)
		}
		if !renamed {
			t.Fatal("test did not reach the actual settings rename")
		}
		if got.Revision != before.Revision || got.Available ||
			got.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("post-rename cancellation advanced committed state: %+v", got)
		}
		if published != 0 || aborted != 1 {
			t.Fatalf("post-rename cancellation publish=%d abort=%d, want 0/1", published, aborted)
		}
		if repo.Inspect().Settings.Enabled {
			t.Fatal("post-rename cancellation published the new settings")
		}
		if _, err := os.Stat(filepath.Join(dir, privateRepairName)); err != nil {
			t.Fatalf("post-rename cancellation did not preserve the repair marker: %v", err)
		}
		restarted := mustOpenPrivacy(t, dir)
		if candidate := restarted.Inspect(); candidate.Available {
			t.Fatalf("post-rename cancellation reopened available: %+v", candidate)
		}
	})

	t.Run("cancellation after the key-repair data rename stays pre-commit", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		oldKey, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatal("derive before")
		}
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatal("remove key fixture")
		}
		repo = mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		if before.Available {
			t.Fatal("missing key did not close admission")
		}
		ctx, cancel := context.WithCancel(context.Background())
		defaultFS := defaultRepositoryFS()
		renamed := false
		repo.fs.rename = func(root *os.Root, oldName, newName string) error {
			if err := defaultFS.rename(root, oldName, newName); err != nil {
				return err
			}
			if newName == privateSettingsName {
				renamed = true
				cancel()
			}
			return nil
		}
		published, aborted := 0, 0
		got, err := repo.updateWithKeyPreparation(ctx, UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     privacySettingsFixture(),
			RepairKey:    true,
		}, func(context.Context, []byte, bool) (func(), func(), error) {
			return func() { published++ }, func() { aborted++ }, nil
		})
		if err == nil || StatusCode(err) != 499 {
			t.Fatalf("post-rename key repair: err = %v, want 499", err)
		}
		if !renamed {
			t.Fatal("test did not reach the actual key-repair settings rename")
		}
		if got.Revision != before.Revision || got.Available ||
			got.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("post-rename key repair advanced committed state: %+v", got)
		}
		if published != 0 || aborted != 1 {
			t.Fatalf("post-rename key repair publish=%d abort=%d, want 0/1", published, aborted)
		}
		if _, err := repo.DeriveKey("tokens"); err == nil {
			t.Fatal("pre-commit key repair exposed a data key")
		}
		if _, err := os.Stat(filepath.Join(dir, privateRepairName)); err != nil {
			t.Fatalf("post-rename key repair did not preserve the marker: %v", err)
		}
		restarted := mustOpenPrivacy(t, dir)
		if candidate := restarted.Inspect(); candidate.Available {
			t.Fatalf("post-rename key repair reopened available: %+v", candidate)
		}
		repaired, err := restarted.Update(context.Background(), UpdateRequest{
			BaseRevision: restarted.Inspect().Revision,
			Settings:     privacySettingsFixture(),
			RepairKey:    true,
		})
		if err != nil || !repaired.Available {
			t.Fatalf("explicit repair after pre-commit cancellation: avail=%v err=%v", repaired.Available, err)
		}
		repairedKey, err := restarted.DeriveKey("tokens")
		if err != nil || string(repairedKey) == string(oldKey) {
			t.Fatal("explicit repair after pre-commit cancellation did not rotate the key")
		}
	})

	t.Run("cancellation from the post-commit publish callback commits with warning", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		ctx, cancel := context.WithCancel(context.Background())
		published, aborted := 0, 0
		settings := before.Settings
		settings.Enabled = true
		got, err := repo.updateWithKeyPreparation(ctx, UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     settings,
		}, func(context.Context, []byte, bool) (func(), func(), error) {
			return func() { published++; cancel() }, func() { aborted++ }, nil
		})
		if err != nil {
			t.Fatalf("post-commit cancellation returned a save error: %v", err)
		}
		if got.Revision == before.Revision || !got.Available || got.ErrorCode != "" ||
			got.WarningCode != WarningCleanupPending {
			t.Fatalf("post-commit cancellation was not a committed warning: %+v", got)
		}
		if published != 1 || aborted != 0 {
			t.Fatalf("post-commit cancellation publish=%d abort=%d, want 1/0", published, aborted)
		}
		if !repo.Inspect().Settings.Enabled {
			t.Fatal("post-commit cancellation did not publish the new settings")
		}
		if _, err := os.Stat(filepath.Join(dir, privateRepairName)); err != nil {
			t.Fatalf("post-commit cancellation removed the marker before cleanup: %v", err)
		}
	})

	t.Run("key-repair cancellation from the post-commit publish callback commits with warning", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		oldKey, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatal("derive before")
		}
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatal("remove key fixture")
		}
		repo = mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		ctx, cancel := context.WithCancel(context.Background())
		published, aborted := 0, 0
		var candidate []byte
		got, err := repo.updateWithKeyPreparation(ctx, UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     privacySettingsFixture(),
			RepairKey:    true,
		}, func(_ context.Context, tokenKey []byte, _ bool) (func(), func(), error) {
			candidate = append([]byte(nil), tokenKey...)
			return func() { published++; cancel() }, func() { aborted++ }, nil
		})
		if err != nil {
			t.Fatalf("post-commit key repair returned a save error: %v", err)
		}
		if got.Revision == before.Revision || !got.Available || got.ErrorCode != "" ||
			got.WarningCode != WarningCleanupPending {
			t.Fatalf("post-commit key repair was not a committed warning: %+v", got)
		}
		if published != 1 || aborted != 0 {
			t.Fatalf("post-commit key repair publish=%d abort=%d, want 1/0", published, aborted)
		}
		after, err := repo.DeriveKey("tokens")
		if err != nil || string(after) != string(candidate) || string(after) == string(oldKey) {
			t.Fatal("post-commit key repair did not publish the rotated candidate key")
		}
		if _, err := os.Stat(filepath.Join(dir, privateRepairName)); err != nil {
			t.Fatalf("post-commit key repair removed the marker before cleanup: %v", err)
		}
	})

	t.Run("invalid settings do not consume the revision", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		before := repo.Inspect()
		s := before.Settings
		s.Rules = []Rule{{Kind: "BAD", Regex: "["}}
		got, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: s})
		if err == nil || StatusCode(err) != http.StatusBadRequest {
			t.Fatalf("invalid settings: err = %v, want 400", err)
		}
		if got.Revision != before.Revision || !got.Available {
			t.Fatal("validation failure changed published state")
		}
	})

	t.Run("prepare receives a borrowed candidate tokens key and publishes once", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		before := repo.Inspect()
		expected, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatal("derive before")
		}
		var borrowed []byte
		var keyChanged bool
		published, aborted := 0, 0
		s := before.Settings
		s.Enabled = true
		got, err := repo.updateWithKeyPreparation(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     s,
		}, func(_ context.Context, tokenKey []byte, changed bool) (func(), func(), error) {
			keyChanged = changed
			borrowed = tokenKey
			if string(tokenKey) != string(expected) {
				t.Fatalf("prepare received a key other than the candidate tokens key")
			}
			return func() { published++ }, func() { aborted++ }, nil
		})
		if err != nil {
			t.Fatalf("prepared update: %v", err)
		}
		if got.Revision == before.Revision || !got.Available || got.WarningCode != "" {
			t.Fatalf("prepared update did not commit cleanly: %+v", got)
		}
		if keyChanged {
			t.Fatal("settings-only preparation reported a key change")
		}
		if published != 1 || aborted != 0 {
			t.Fatalf("prepared update callbacks publish=%d abort=%d, want 1/0", published, aborted)
		}
		for _, b := range borrowed {
			if b != 0 {
				t.Fatal("repository did not clear the borrowed candidate key")
			}
		}
		after, err := repo.DeriveKey("tokens")
		if err != nil || string(after) != string(expected) {
			t.Fatal("settings-only preparation changed the published key")
		}
	})

	t.Run("key repair prepare receives the rotated candidate tokens key", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		oldTokens, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatal("derive before")
		}
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatal("remove key fixture")
		}
		repo = mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		var candidate []byte
		var keyChanged bool
		published, aborted := 0, 0
		got, err := repo.updateWithKeyPreparation(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     privacySettingsFixture(),
			RepairKey:    true,
		}, func(_ context.Context, tokenKey []byte, changed bool) (func(), func(), error) {
			keyChanged = changed
			candidate = append([]byte(nil), tokenKey...)
			return func() { published++ }, func() { aborted++ }, nil
		})
		if err != nil {
			t.Fatalf("prepared key repair: %v", err)
		}
		if !got.Available || got.Revision == before.Revision || got.WarningCode != "" {
			t.Fatalf("prepared key repair did not commit: %+v", got)
		}
		if !keyChanged {
			t.Fatal("key repair preparation did not report a key change")
		}
		if published != 1 || aborted != 0 {
			t.Fatalf("key repair callbacks publish=%d abort=%d, want 1/0", published, aborted)
		}
		after, err := repo.DeriveKey("tokens")
		if err != nil || string(after) != string(candidate) {
			t.Fatal("published key does not match the prepared candidate tokens key")
		}
		if string(after) == string(oldTokens) {
			t.Fatal("key repair did not rotate the key")
		}
	})

	t.Run("CAS conflict and early cancel invoke zero prepare", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		before := repo.Inspect()
		prepareCalls := 0
		prepare := func(context.Context, []byte, bool) (func(), func(), error) {
			prepareCalls++
			return func() {}, func() {}, nil
		}
		s := before.Settings
		if _, err := repo.updateWithKeyPreparation(context.Background(), UpdateRequest{
			BaseRevision: "stale-revision",
			Settings:     s,
		}, prepare); err == nil || StatusCode(err) != http.StatusConflict {
			t.Fatalf("stale CAS: err = %v, want 409", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, err := repo.updateWithKeyPreparation(ctx, UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     s,
		}, prepare)
		if err == nil || StatusCode(err) != 499 {
			t.Fatalf("early cancel: err = %v, want cancellation", err)
		}
		if prepareCalls != 0 {
			t.Fatalf("CAS/early cancel invoked prepare %d times", prepareCalls)
		}
		if got.Revision != before.Revision || !got.Available {
			t.Fatal("CAS/early cancel changed the published state")
		}
	})

	t.Run("prepare failure leaves the old revision unavailable", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		before := repo.Inspect()
		fault := errors.New("synthetic candidate preparation fault")
		defaultFS := defaultRepositoryFS()
		dataRenames := 0
		repo.fs.rename = func(root *os.Root, oldName, newName string) error {
			if newName == privateSettingsName || newName == privateKeyName {
				dataRenames++
			}
			return defaultFS.rename(root, oldName, newName)
		}
		published, aborted := 0, 0
		got, err := repo.updateWithKeyPreparation(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     privacySettingsFixture(),
		}, func(context.Context, []byte, bool) (func(), func(), error) {
			return nil, nil, fault
		})
		if err == nil || StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("prepare failure: err = %v, want 503", err)
		}
		if got.Revision != before.Revision || got.Available ||
			got.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("prepare failure did not close admission: %+v", got)
		}
		if published != 0 || aborted != 0 {
			t.Fatalf("prepare failure invoked publish=%d abort=%d", published, aborted)
		}
		if dataRenames != 0 {
			t.Fatalf("prepare failure renamed %d final data files", dataRenames)
		}
	})

	t.Run("cancel after prepare invokes abort only with zero data renames", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		before := repo.Inspect()
		defaultFS := defaultRepositoryFS()
		dataRenames := 0
		repo.fs.rename = func(root *os.Root, oldName, newName string) error {
			if newName == privateSettingsName || newName == privateKeyName {
				dataRenames++
			}
			return defaultFS.rename(root, oldName, newName)
		}
		ctx, cancel := context.WithCancel(context.Background())
		published, aborted := 0, 0
		got, err := repo.updateWithKeyPreparation(ctx, UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     privacySettingsFixture(),
		}, func(context.Context, []byte, bool) (func(), func(), error) {
			cancel()
			return func() { published++ }, func() { aborted++ }, nil
		})
		if err == nil || StatusCode(err) != 499 {
			t.Fatalf("cancel after prepare: err = %v, want cancellation", err)
		}
		if got.Revision != before.Revision || got.Available ||
			got.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("cancel after prepare did not close admission: %+v", got)
		}
		if published != 0 || aborted != 1 {
			t.Fatalf("cancel after prepare publish=%d abort=%d, want 0/1", published, aborted)
		}
		if dataRenames != 0 {
			t.Fatalf("cancel after prepare renamed %d final data files", dataRenames)
		}
		if _, err := repo.DeriveKey("tokens"); err == nil || StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("unavailable repository still derived a data key: %v", err)
		}
	})

	t.Run("data barrier failure after prepare invokes abort only", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		before := repo.Inspect()
		injected := errors.New("synthetic final data directory fault")
		defaultFS := defaultRepositoryFS()
		settingsRenamed := false
		repo.fs.rename = func(root *os.Root, oldName, newName string) error {
			if err := defaultFS.rename(root, oldName, newName); err != nil {
				return err
			}
			if newName == privateSettingsName {
				settingsRenamed = true
			}
			return nil
		}
		repo.fs.syncDir = func(root *os.Root) error {
			if settingsRenamed {
				settingsRenamed = false
				return injected
			}
			return defaultFS.syncDir(root)
		}
		published, aborted := 0, 0
		got, err := repo.updateWithKeyPreparation(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     privacySettingsFixture(),
		}, func(context.Context, []byte, bool) (func(), func(), error) {
			return func() { published++ }, func() { aborted++ }, nil
		})
		if err == nil || StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("data barrier failure: err = %v, want 503", err)
		}
		if got.Revision != before.Revision || got.Available {
			t.Fatalf("data barrier failure advanced committed state: %+v", got)
		}
		if published != 0 || aborted != 1 {
			t.Fatalf("data barrier failure publish=%d abort=%d, want 0/1", published, aborted)
		}
	})

	t.Run("prepare callbacks run outside the published state lock", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		before := repo.Inspect()
		probe := func(stage string) {
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = repo.Inspect()
				_, _ = repo.DeriveKey("cache")
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s callback deadlocked on the published state lock", stage)
			}
		}
		got, err := repo.updateWithKeyPreparation(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     privacySettingsFixture(),
		}, func(context.Context, []byte, bool) (func(), func(), error) {
			probe("prepare")
			return func() { probe("publish") }, func() { probe("abort") }, nil
		})
		if err != nil || !got.Available {
			t.Fatalf("prepared update with probes: avail=%v err=%v", got.Available, err)
		}
		// Force an abort callback too; it must be usable without deadlock.
		ctx, cancel := context.WithCancel(context.Background())
		if _, err := repo.updateWithKeyPreparation(ctx, UpdateRequest{
			BaseRevision: got.Revision,
			Settings:     privacySettingsFixture(),
		}, func(context.Context, []byte, bool) (func(), func(), error) {
			cancel()
			return func() { probe("publish") }, func() { probe("abort") }, nil
		}); err == nil {
			t.Fatal("expected cancellation after prepare")
		}
	})
}

func TestPrivacyUnavailableAndExplicitRepair(t *testing.T) {
	t.Run("invalid assembly returns no repository", func(t *testing.T) {
		for _, dir := range []string{"", " ", ".", "bad\x00path"} {
			repo, err := OpenRepository(dir, RepositoryOptions{})
			if repo != nil || err == nil || StatusCode(err) != http.StatusBadRequest {
				t.Fatalf("invalid state path %q did not fail assembly cleanly", dir)
			}
		}
	})

	t.Run("partial initial state is unavailable", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		if err := os.MkdirAll(filepath.Join(dir, "privacy"), 0o700); err != nil {
			t.Fatal("create privacy state fixture")
		}
		repo := mustOpenPrivacy(t, dir)
		got := repo.Inspect()
		if got.Available || got.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("partial state was treated as defaults: %+v", got)
		}
		err := &Error{Code: got.ErrorCode}
		if StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("unavailable status = %d, want 503", StatusCode(err))
		}
		if _, err := os.Stat(filepath.Join(dir, privateSettingsName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("partial state was silently initialized")
		}
	})

	t.Run("missing settings keeps the key and repairs without rotation", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		beforeKey, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatal("derive before")
		}
		if err := os.Remove(filepath.Join(dir, privateSettingsName)); err != nil {
			t.Fatal("remove settings fixture")
		}
		repo = mustOpenPrivacy(t, dir)
		got := repo.Inspect()
		if got.Available || got.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("missing settings became defaults: %+v", got)
		}
		s := privacySettingsFixture()
		repaired, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: got.Revision, Settings: s})
		if err != nil {
			t.Fatalf("repair settings: %v", err)
		}
		if !repaired.Available || repaired.Revision == got.Revision {
			t.Fatal("settings repair did not publish")
		}
		afterKey, err := repo.DeriveKey("tokens")
		if err != nil || string(afterKey) != string(beforeKey) {
			t.Fatal("settings-only repair rotated the root key")
		}
	})

	t.Run("missing key requires explicit repair and rotates", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		beforeKey, err := repo.DeriveKey("cache")
		if err != nil {
			t.Fatal("derive before")
		}
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatal("remove key fixture")
		}
		repo = mustOpenPrivacy(t, dir)
		got := repo.Inspect()
		if got.Available {
			t.Fatal("missing key became available")
		}
		s := privacySettingsFixture()
		if _, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: got.Revision, Settings: s}); err == nil || StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("repair without explicit key: err = %v, want 503", err)
		}
		repaired, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: got.Revision, Settings: s, RepairKey: true})
		if err != nil {
			t.Fatalf("repair key: %v", err)
		}
		if !repaired.Available {
			t.Fatal("explicit key repair did not restore availability")
		}
		afterKey, err := repo.DeriveKey("cache")
		if err != nil || string(afterKey) == string(beforeKey) {
			t.Fatal("explicit repair did not rotate the root key")
		}
	})

	t.Run("repair_key is rejected while healthy", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		before := repo.Inspect()
		s := before.Settings
		s.Enabled = true
		got, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: s, RepairKey: true})
		if err == nil || StatusCode(err) != http.StatusBadRequest {
			t.Fatalf("healthy repair_key: err = %v, want 400", err)
		}
		if got.Revision != before.Revision || !repo.Inspect().Available {
			t.Fatal("rejected repair_key changed the repository")
		}
	})

	t.Run("interrupted repair after key publication stays unavailable", func(t *testing.T) {
		injected := errors.New("synthetic interrupted repair")
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		oldKey, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatal("derive before")
		}
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatal("remove key fixture")
		}
		repo = mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		var interrupted bool
		repo.fs.rename = func(root *os.Root, oldName, newName string) error {
			if err := root.Rename(oldName, newName); err != nil {
				return err
			}
			if newName == privateKeyName && !interrupted {
				interrupted = true
				return injected
			}
			return nil
		}
		if _, err := repo.Update(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     privacySettingsFixture(),
			RepairKey:    true,
		}); err == nil || StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("interrupted repair: err = %v, want 503", err)
		}

		restarted := mustOpenPrivacy(t, dir)
		got := restarted.Inspect()
		if got.Available || got.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("interrupted repair became available after restart: %+v", got)
		}
		if _, err := restarted.Update(context.Background(), UpdateRequest{
			BaseRevision: got.Revision,
			Settings:     privacySettingsFixture(),
		}); err == nil || StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("implicit repair after interruption: err = %v, want 503", err)
		}
		repaired, err := restarted.Update(context.Background(), UpdateRequest{
			BaseRevision: got.Revision,
			Settings:     privacySettingsFixture(),
			RepairKey:    true,
		})
		if err != nil {
			t.Fatalf("explicit repair after restart: %v", err)
		}
		if !repaired.Available {
			t.Fatal("explicit repair after restart did not publish")
		}
		newKey, err := restarted.DeriveKey("tokens")
		if err != nil || string(newKey) == string(oldKey) {
			t.Fatal("interrupted repair reused the old key")
		}
	})

	t.Run("repair retry confirms marker durability before key replacement", func(t *testing.T) {
		firstFault := errors.New("synthetic unconfirmed marker")
		retryFault := errors.New("synthetic retry marker sync fault")
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatal("remove key fixture")
		}
		repo = mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		defaultFS := defaultRepositoryFS()
		var failed bool
		repo.fs.syncDir = func(root *os.Root) error {
			if !failed {
				failed = true
				return firstFault
			}
			return defaultFS.syncDir(root)
		}
		if _, err := repo.Update(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     privacySettingsFixture(),
			RepairKey:    true,
		}); err == nil || StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("first marker failure: err = %v, want 503", err)
		}

		retried := mustOpenPrivacy(t, dir)
		unavailable := retried.Inspect()
		if unavailable.Available {
			t.Fatal("unconfirmed marker did not make restart unavailable")
		}
		if _, err := os.Stat(filepath.Join(dir, privateKeyName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("failed marker publication replaced the key")
		}

		keyRenameAttempted := false
		settingsRenameAttempted := false
		retried.fs.rename = func(root *os.Root, oldName, newName string) error {
			switch newName {
			case privateKeyName:
				keyRenameAttempted = true
			case privateSettingsName:
				settingsRenameAttempted = true
			}
			return root.Rename(oldName, newName)
		}
		retried.fs.syncDir = func(*os.Root) error { return retryFault }
		if _, err := retried.Update(context.Background(), UpdateRequest{
			BaseRevision: unavailable.Revision,
			Settings:     privacySettingsFixture(),
			RepairKey:    true,
		}); err == nil || StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("retry marker failure: err = %v, want 503", err)
		}
		if keyRenameAttempted || settingsRenameAttempted {
			t.Fatal("repair renamed final data before confirming marker durability")
		}
		if _, err := os.Stat(filepath.Join(dir, privateKeyName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("retry replaced the key despite marker sync failure")
		}

		retried.fs = defaultRepositoryFS()
		recovered, err := retried.Update(context.Background(), UpdateRequest{
			BaseRevision: unavailable.Revision,
			Settings:     privacySettingsFixture(),
			RepairKey:    true,
		})
		if err != nil || !recovered.Available {
			t.Fatalf("repair after confirmed marker retry: avail=%v err=%v", recovered.Available, err)
		}
	})

	t.Run("settings marker retry failure records zero data renames", func(t *testing.T) {
		fault := errors.New("synthetic settings marker retry fault")
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		keyBefore, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatal("derive before")
		}
		defaultFS := defaultRepositoryFS()
		dataRenames := 0
		repo.fs.rename = func(root *os.Root, oldName, newName string) error {
			if newName == privateSettingsName || newName == privateKeyName {
				dataRenames++
			}
			return defaultFS.rename(root, oldName, newName)
		}
		repo.fs.syncDir = func(*os.Root) error { return fault }
		s := before.Settings
		s.Enabled = true
		got, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: s})
		if err == nil || StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("settings marker retry fault: err = %v, want 503", err)
		}
		if got.Revision != before.Revision || got.Available {
			t.Fatalf("settings marker retry advanced state: %+v", got)
		}
		if dataRenames != 0 {
			t.Fatalf("settings marker retry renamed %d final data files", dataRenames)
		}

		repo.fs = defaultRepositoryFS()
		recovered, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: s})
		if err != nil || !recovered.Available || recovered.WarningCode != "" {
			t.Fatalf("settings marker retry recovery: avail=%v warning=%q err=%v",
				recovered.Available, recovered.WarningCode, err)
		}
		keyAfter, err := repo.DeriveKey("tokens")
		if err != nil || string(keyAfter) != string(keyBefore) {
			t.Fatal("settings marker retry recovery rotated the retained key")
		}
	})

	t.Run("missing durable ancestor is unavailable without writes", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo, err := OpenRepository(dir, RepositoryOptions{})
		if err != nil || repo == nil {
			t.Fatalf("missing anchor: repo=%v err=%v", repo, err)
		}
		got := repo.Inspect()
		if got.Available || got.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("missing anchor was treated as usable: %+v", got)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("missing anchor created the state directory")
		}
		s := privacySettingsFixture()
		if _, err := repo.Update(context.Background(), UpdateRequest{
			BaseRevision: got.Revision,
			Settings:     s,
			RepairKey:    true,
		}); err == nil || StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("missing anchor update: err = %v, want 503", err)
		}
		if _, err := os.Stat(filepath.Join(dir, privateSettingsName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("missing anchor wrote final data")
		}
	})

	t.Run("anchor that does not contain the state directory is rejected before writes", func(t *testing.T) {
		anchorDir := t.TempDir()
		stateParent := t.TempDir()
		anchor, err := os.OpenRoot(anchorDir)
		if err != nil {
			t.Fatal("open anchor fixture")
		}
		defer anchor.Close()
		dir := filepath.Join(stateParent, "state")
		repo, err := OpenRepository(dir, RepositoryOptions{DurableAncestor: anchor})
		if err != nil || repo == nil {
			t.Fatalf("containment rejection: repo=%v err=%v", repo, err)
		}
		if got := repo.Inspect(); got.Available {
			t.Fatalf("out-of-anchor state became available: %+v", got)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("out-of-anchor state directory was created")
		}
	})

	t.Run("caller may close the anchor after open", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		parent := filepath.Dir(dir)
		if err := os.MkdirAll(parent, 0o700); err != nil {
			t.Fatal("create anchor parent")
		}
		anchor, err := os.OpenRoot(parent)
		if err != nil {
			t.Fatal("open anchor fixture")
		}
		repo, err := OpenRepository(dir, RepositoryOptions{DurableAncestor: anchor})
		if err != nil || repo == nil {
			t.Fatalf("open with anchor: repo=%v err=%v", repo, err)
		}
		if err := anchor.Close(); err != nil {
			t.Fatalf("close caller anchor: %v", err)
		}
		got, err := repo.Update(context.Background(), UpdateRequest{
			BaseRevision: repo.Inspect().Revision,
			Settings:     privacySettingsFixture(),
		})
		if err != nil || !got.Available {
			t.Fatalf("repository depended on the caller anchor handle: avail=%v err=%v", got.Available, err)
		}
	})

	t.Run("first open cleanup failure commits defaults with warning", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		anchor := mustDurableAncestor(t, dir)
		fault := errors.New("synthetic first-open cleanup fault")
		defaultFS := defaultRepositoryFS()
		repo, err := OpenRepository(dir, RepositoryOptions{
			DurableAncestor: anchor,
			fs: &repositoryFS{remove: func(root *os.Root, name string) error {
				if name == privateRepairName {
					return fault
				}
				return defaultFS.remove(root, name)
			}},
		})
		if err != nil || repo == nil {
			t.Fatalf("first open cleanup failure: repo=%v err=%v", repo, err)
		}
		t.Cleanup(repo.closeHandles)
		got := repo.Inspect()
		if !got.Available || got.ErrorCode != "" || got.WarningCode != WarningCleanupPending {
			t.Fatalf("first open cleanup failure was not a committed warning: %+v", got)
		}
		if _, err := os.Stat(filepath.Join(dir, privateSettingsName)); err != nil {
			t.Fatal("first open cleanup failure did not publish settings")
		}
		if _, err := os.Stat(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatal("first open cleanup failure did not publish the key")
		}
		restarted := mustOpenPrivacy(t, dir)
		if candidate := restarted.Inspect(); candidate.Available {
			t.Fatalf("residual first-open marker reopened available: %+v", candidate)
		}
	})

	t.Run("first open anchor barrier failure returns unavailable without data files", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		anchor := mustDurableAncestor(t, dir)
		fault := errors.New("synthetic first-open anchor barrier fault")
		repo, err := OpenRepository(dir, RepositoryOptions{
			DurableAncestor: anchor,
			fs:              &repositoryFS{syncAncestor: func(*os.Root) error { return fault }},
		})
		if err != nil || repo == nil {
			t.Fatalf("first open anchor failure: repo=%v err=%v", repo, err)
		}
		got := repo.Inspect()
		if got.Available || got.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("first open anchor failure was available: %+v", got)
		}
		for _, name := range []string{privateSettingsName, privateKeyName} {
			if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("first open anchor failure wrote %s", name)
			}
		}
		repo.fs = defaultRepositoryFS()
		recovered, err := repo.Update(context.Background(), UpdateRequest{
			BaseRevision: got.Revision,
			Settings:     privacySettingsFixture(),
			RepairKey:    true,
		})
		if err != nil || !recovered.Available {
			t.Fatalf("first open anchor recovery: avail=%v err=%v", recovered.Available, err)
		}
	})

	t.Run("replaced anchor is rejected without writes", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("renaming an open directory is not portable to this Windows test profile")
		}
		root := t.TempDir()
		dir := filepath.Join(root, "state")
		anchor := mustDurableAncestor(t, dir)
		repo := mustOpenPrivacyWithOptions(t, dir, RepositoryOptions{DurableAncestor: anchor})
		before := repo.Inspect()
		moved := root + "-moved"
		if err := os.Rename(root, moved); err != nil {
			t.Fatal("move pinned anchor")
		}
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal("create replacement anchor")
		}
		s := before.Settings
		s.Enabled = true
		got, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: s})
		if err == nil || StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("replaced anchor: err = %v, want 503", err)
		}
		if got.Revision != before.Revision || got.Available {
			t.Fatal("replaced anchor changed the published state")
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatalf("read replacement anchor: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("replaced anchor received %d entries", len(entries))
		}
	})

	t.Run("symlink component below the anchor is rejected before writes", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("creating symlinks is not part of the Windows test profile")
		}
		anchorDir := t.TempDir()
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(anchorDir, "link")); err != nil {
			t.Fatal("create escape symlink")
		}
		anchor, err := os.OpenRoot(anchorDir)
		if err != nil {
			t.Fatal("open anchor fixture")
		}
		defer anchor.Close()
		dir := filepath.Join(anchorDir, "link", "state")
		repo, err := OpenRepository(dir, RepositoryOptions{DurableAncestor: anchor})
		if err != nil || repo == nil {
			t.Fatalf("symlink escape: repo=%v err=%v", repo, err)
		}
		if got := repo.Inspect(); got.Available {
			t.Fatalf("symlink escape became available: %+v", got)
		}
		if _, err := os.Stat(filepath.Join(outside, "state")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("symlink escape wrote outside the anchor")
		}
	})
}

// A committed settings save announces its published detector selection exactly
// once, at the durable commit point. A refused candidate (stale base revision)
// announces nothing.
func TestPrivacyRepositoryAnnouncesOnlyCommittedPolicies(t *testing.T) {
	var mu sync.Mutex
	var published []Settings
	repo := mustOpenPrivacyWithOptions(t, filepath.Join(t.TempDir(), "state"), RepositoryOptions{
		OnPolicyPublished: func(settings Settings, epoch uint64) {
			mu.Lock()
			published = append(published, settings)
			mu.Unlock()
		},
	})
	announcements := func() []Settings {
		mu.Lock()
		defer mu.Unlock()
		return append([]Settings(nil), published...)
	}
	if got := announcements(); len(got) != 0 {
		t.Fatalf("announced before any save: %d", len(got))
	}
	before := repo.Inspect()
	settings := cloneSettings(before.Settings)
	settings.ModelEnabled = true
	settings.ModelID = ModelAstrLinkGuard
	if _, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: settings}); err != nil {
		t.Fatalf("save failed: %s", codeOf(err))
	}
	got := announcements()
	if len(got) != 1 || !got[0].ModelEnabled || got[0].ModelID != ModelAstrLinkGuard {
		t.Fatalf("committed save announced %d times", len(got))
	}

	if _, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: settings}); err == nil {
		t.Fatal("stale save accepted")
	}
	if again := announcements(); len(again) != 1 {
		t.Fatalf("refused save announced: %d", len(again))
	}
}

// The detector-selection epoch is bound to the same snapshot a request freezes.
// The callback runs only after that snapshot is visible, so a released request's
// retry cannot refreeze the old detector identity, and every detector transition
// advances the epoch even when it returns to the same identity.
func TestPrivacyRepositoryPublishesSelectionEpochWithSnapshot(t *testing.T) {
	type announcement struct {
		settings    Settings
		epoch       uint64
		snapshot    Snapshot
		frozenEpoch uint64
	}
	var mu sync.Mutex
	var recorded []announcement
	var repo *Repository
	repo = mustOpenPrivacyWithOptions(t, filepath.Join(t.TempDir(), "state"), RepositoryOptions{
		OnPolicyPublished: func(settings Settings, epoch uint64) {
			snapshot := repo.Inspect()
			frozen := repo.Freeze()
			mu.Lock()
			recorded = append(recorded, announcement{
				settings:    settings,
				epoch:       epoch,
				snapshot:    snapshot,
				frozenEpoch: frozen.DetectorEpoch(),
			})
			mu.Unlock()
		},
	})
	take := func() []announcement {
		mu.Lock()
		defer mu.Unlock()
		return append([]announcement(nil), recorded...)
	}
	if got := repo.Freeze().DetectorEpoch(); got != 1 {
		t.Fatalf("initial epoch = %d, want 1", got)
	}

	save := func(settings Settings) Snapshot {
		t.Helper()
		before := repo.Inspect()
		got, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: settings})
		if err != nil {
			t.Fatalf("save failed: %s", codeOf(err))
		}
		return got
	}

	before := repo.Inspect()
	guard := cloneSettings(before.Settings)
	guard.Enabled = true
	guard.ModelEnabled = true
	guard.ModelID = ModelAstrLinkGuard
	guardState := save(guard)

	rulesOnly := cloneSettings(guardState.Settings)
	rulesOnly.Secrets = !rulesOnly.Secrets
	rulesState := save(rulesOnly)

	privacyFilter := cloneSettings(rulesState.Settings)
	privacyFilter.ModelID = ModelPrivacyFilter
	filterState := save(privacyFilter)

	backToGuard := cloneSettings(filterState.Settings)
	backToGuard.ModelID = ModelAstrLinkGuard
	guardAgain := save(backToGuard)

	// A refused stale save announces nothing and cannot move the epoch.
	if _, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: guard}); err == nil {
		t.Fatal("stale save accepted")
	}

	got := take()
	wantStates := []Snapshot{guardState, rulesState, filterState, guardAgain}
	wantEpochs := []uint64{2, 2, 3, 4}
	if len(got) != len(wantStates) {
		t.Fatalf("announcements = %d, want %d", len(got), len(wantStates))
	}
	for i, announcement := range got {
		if announcement.epoch != wantEpochs[i] {
			t.Fatalf("announcement %d epoch = %d, want %d", i, announcement.epoch, wantEpochs[i])
		}
		if announcement.frozenEpoch != announcement.epoch {
			t.Fatalf("announcement %d frozen epoch = %d, callback epoch = %d", i, announcement.frozenEpoch, announcement.epoch)
		}
		if announcement.snapshot.Revision != wantStates[i].Revision || announcement.snapshot.Settings.ModelEnabled != wantStates[i].Settings.ModelEnabled ||
			announcement.snapshot.Settings.ModelID != wantStates[i].Settings.ModelID {
			t.Fatalf("announcement %d observed the previous snapshot", i)
		}
		if announcement.settings.ModelEnabled != wantStates[i].Settings.ModelEnabled || announcement.settings.ModelID != wantStates[i].Settings.ModelID {
			t.Fatalf("announcement %d settings mismatch", i)
		}
	}
	if got := repo.Freeze().DetectorEpoch(); got != 4 {
		t.Fatalf("final epoch = %d, want 4", got)
	}
}
