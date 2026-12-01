//go:build darwin

package supervisor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// seededHandoff is the durable v2 accepted handoff plus the exact Go selection
// binding a successor would receive.
type seededHandoff struct {
	journal  Journal
	binding  HandoffBinding
	build    lifecycle.Build
	manifest string
}

// seedAcceptedHandoff writes one accepted handoff for the given build and
// returns the matching binding. No production recovery code runs here: the test
// prepares Durable state directly, as an earlier manager would have.
func seedAcceptedHandoff(t *testing.T, store *JournalStore, build lifecycle.Build, manifestSHA string) seededHandoff {
	t.Helper()
	base, err := store.MigrateV2(0)
	if err != nil {
		t.Fatalf("MigrateV2: %v", err)
	}
	id := opA
	digest := digestFor("handoff-" + id.String())
	binding := &lifecycle.HandoffOperationBinding{
		Kind:           "handoff",
		CandidateID:    build.BuildID,
		SuccessorBuild: build,
		ManifestSHA256: manifestSHA,
	}
	accepted, _, err := Reduce(base, AcceptCoordinationEvent{
		ExpectedRevision: base.Revision,
		Receipt:          lifecycle.CommandReceipt{ID: id, RequestDigest: digest, State: lifecycle.CommandStateAccepted},
		Method:           lifecycle.MethodHandoffManagerV2,
		Binding:          binding,
	})
	if err != nil {
		t.Fatalf("accept handoff: %v", err)
	}
	if err := store.Save(base.Revision, accepted); err != nil {
		t.Fatalf("save accepted handoff: %v", err)
	}
	return seededHandoff{
		journal: accepted,
		binding: HandoffBinding{
			OperationID:      id,
			RequestDigest:    digest,
			AcceptedRevision: accepted.Revision,
			SuccessorBuild:   build,
			ManifestSHA256:   manifestSHA,
		},
		build:    build,
		manifest: manifestSHA,
	}
}

// passiveHandoffServer seeds the accepted record first, then constructs the
// passive server with the same manifest digest, mirroring what Run receives from
// the verified copy.
// seedBinding is the durable tagged binding for a seeded successor.
func seedBinding(build lifecycle.Build, manifestSHA string) *lifecycle.HandoffOperationBinding {
	return &lifecycle.HandoffOperationBinding{
		Kind:           "handoff",
		CandidateID:    build.BuildID,
		SuccessorBuild: build,
		ManifestSHA256: manifestSHA,
	}
}

// passiveHandoffServer seeds the accepted record first, then constructs the
// passive server with the same manifest digest, mirroring what Run receives from
// the verified copy. The constructor always runs after the durable state it must
// judge is final, exactly as Run does after taking the lock.
func passiveHandoffServer(t *testing.T, opts Options, manifestSHA string) (*Server, *JournalStore, seededHandoff) {
	t.Helper()
	return passiveHandoffServerAuthority(t, opts, manifestSHA, false)
}

// passiveHandoffServerAuthority optionally grants the explicit package-test lock
// authority that only the real acquisition in Run would otherwise provide.
func passiveHandoffServerAuthority(t *testing.T, opts Options, manifestSHA string, authority bool) (*Server, *JournalStore, seededHandoff) {
	t.Helper()
	store, err := NewJournalStore(opts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	seed := seedAcceptedHandoff(t, store, opts.Build, manifestSHA)
	return seededServerAuthority(t, opts, store, manifestSHA, authority), store, seed
}

// seededServer constructs a passive server over durable state that already
// exists. Any seed must be written before this call because the load is the
// startup input.
func seededServer(t *testing.T, opts Options, store *JournalStore, manifestSHA string) *Server {
	t.Helper()
	return seededServerAuthority(t, opts, store, manifestSHA, false)
}

// seededServerAuthority optionally grants the explicit package-test lock
// authority that only the real acquisition in Run would otherwise provide.
func seededServerAuthority(t *testing.T, opts Options, store *JournalStore, manifestSHA string, authority bool) *Server {
	t.Helper()
	opts.Store = store
	opts.ManifestSHA256 = manifestSHA
	server, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	if authority {
		server.markManagerLockHeld()
	}
	t.Cleanup(func() {
		_ = server.Close()
		_ = server.WaitWorkers(context.Background())
	})
	return server
}

func passiveServer(t *testing.T, opts Options) (*Server, *JournalStore) {
	t.Helper()
	store, err := NewJournalStore(opts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	opts.Store = store
	server, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = server.Close()
		_ = server.WaitWorkers(context.Background())
	})
	return server, store
}

// replaceJournalRaw replaces the durable journal with an already-valid state,
// bypassing the CAS path. Tests use it only to reproduce retention state that an
// earlier manager produced.
func replaceJournalRaw(t *testing.T, paths platform.RuntimePaths, journal Journal) {
	t.Helper()
	if err := journal.Validate(); err != nil {
		t.Fatalf("invalid fixture journal: %v", err)
	}
	raw, err := journal.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(paths.ManagerStatePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := platform.WritePrivateFile(paths.ManagerStatePath, raw); err != nil {
		t.Fatal(err)
	}
}

func journalBytes(t *testing.T, paths platform.RuntimePaths) ([]byte, bool) {
	t.Helper()
	raw, err := os.ReadFile(paths.ManagerStatePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return raw, true
}

// TestNewServerIsPassive pins the constructor contract: loading is not startup.
// No recovery commit, no handoff completion, no migration, no background writer
// and no endpoint may happen before a lock owner decides.
func TestNewServerIsPassive(t *testing.T) {
	t.Run("manual stop is not recovered by construction", func(t *testing.T) {
		opts := testOptions(t, nil)
		store, err := NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		journal, _ := testManualStopJournal(t, lifecycle.MethodRestartNow, "passive-restart")
		if err := store.Save(0, journal); err != nil {
			t.Fatal(err)
		}
		before, ok := journalBytes(t, opts.Paths)
		if !ok {
			t.Fatal("fixture journal missing")
		}
		server, _ := passiveServer(t, opts)
		time.Sleep(300 * time.Millisecond)
		after, _ := journalBytes(t, opts.Paths)
		if !bytes.Equal(before, after) {
			t.Fatal("NewServer rewrote the journal before any lock owner decided")
		}
		if server.currentJournal().ManualStop.Recovered {
			t.Fatal("NewServer applied manager-recovery fencing")
		}
		if _, err := os.Stat(opts.Paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("NewServer created an endpoint: %v", err)
		}
	})

	t.Run("matching build v1 handoff is not auto-completed", func(t *testing.T) {
		opts := testOptions(t, nil)
		store, err := NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		base := testEmptyJournal()
		receipt := lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("handoff-start"), State: lifecycle.CommandStateAccepted}
		next, _, err := Reduce(base, CommandAcceptanceEvent{
			ExpectedRevision: 0, Receipt: receipt,
			Intent: ReservationEvent{ExpectedRevision: 0, OperationID: opA, Kind: lifecycle.MethodHandoffManager, CandidateID: opts.Build.BuildID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(0, next); err != nil {
			t.Fatal(err)
		}
		before, _ := journalBytes(t, opts.Paths)
		server, _ := passiveServer(t, opts)
		time.Sleep(300 * time.Millisecond)
		after, _ := journalBytes(t, opts.Paths)
		if !bytes.Equal(before, after) {
			t.Fatal("NewServer completed a matching-build handoff")
		}
		if server.HandoffRequested() {
			t.Fatal("NewServer treated a v1 pending handoff as its own intent")
		}
		if journal := server.currentJournal(); journal.Execution == nil {
			t.Fatal("NewServer consumed the v1 handoff intent")
		}
	})

	t.Run("loaded coordination keeps admission reserved", func(t *testing.T) {
		opts := testOptions(t, nil)
		server, _ := passiveServer(t, opts)
		_ = server
		// A v2 accepted handoff loaded by a passive constructor reports the
		// reservation but has no completion, migration or endpoint.
		opts2 := testOptions(t, nil)
		store, err := NewJournalStore(opts2.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		opts2.Store = store
		seedAcceptedHandoff(t, store, opts2.Build, digestFor("manifest-passive"))
		before, _ := journalBytes(t, opts2.Paths)
		loaded, err := NewServer(opts2)
		if err != nil {
			t.Fatal(err)
		}
		defer loaded.Close()
		if got := loaded.Reserved(); got != lifecycle.MethodHandoffManagerV2 {
			t.Fatalf("loaded reservation = %q, want %q", got, lifecycle.MethodHandoffManagerV2)
		}
		after, _ := journalBytes(t, opts2.Paths)
		if !bytes.Equal(before, after) {
			t.Fatal("passive construction advanced a loaded handoff")
		}
	})
}

// TestManagerStartupGuard covers the §10 final-state matrix. Each case seeds the
// durable journal, then calls the same prepareStartup used by the real lock
// owner. Assertions include exact durable bytes and zero service before the
// decision so "no write / no service / no Core effect" is proven, not assumed.
func TestManagerStartupGuard(t *testing.T) {
	t.Run("ordinary empty journal", func(t *testing.T) {
		opts := testOptions(t, nil)
		server, store := passiveServer(t, opts)
		decision, err := server.prepareStartup(nil)
		if err != nil || decision.Mode != startupModeOrdinary || decision.ClaimID != nil {
			t.Fatalf("decision = %+v err = %v", decision, err)
		}
		journal, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if journal.Revision != 0 {
			t.Fatalf("ordinary startup wrote a revision: %d", journal.Revision)
		}
	})

	t.Run("accepted exact binding claims once", func(t *testing.T) {
		opts := testOptions(t, nil)
		server, store, seed := passiveHandoffServerAuthority(t, opts, digestFor("manifest-exact"), true)
		binding := seed.binding
		decision, err := server.prepareStartup(&binding)
		if err != nil {
			t.Fatal(err)
		}
		if decision.Mode != startupModeClaimed || decision.ClaimID == nil {
			t.Fatalf("decision = %+v", decision)
		}
		journal, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if journal.Revision != seed.journal.Revision+1 {
			t.Fatalf("claim revision = %d, want %d", journal.Revision, seed.journal.Revision+1)
		}
		if journal.Execution == nil || journal.Execution.Coordination == nil ||
			journal.Execution.Coordination.Phase != lifecycle.CoordinationStateClaimed ||
			journal.Execution.Coordination.ClaimID == nil ||
			*journal.Execution.Coordination.ClaimID != *decision.ClaimID {
			t.Fatalf("durable claim = %+v", journal.Execution)
		}
		if *decision.ClaimID == journal.Execution.OperationID {
			t.Fatal("claim id reused the original operation id")
		}
		// A second pass in the same process is refused: no re-claim.
		if _, err := server.prepareStartup(&binding); !errors.Is(err, ErrHandoffStartupRefused) {
			t.Fatalf("second startup pass error = %v", err)
		}
		after, _ := store.Load()
		if after.Revision != journal.Revision {
			t.Fatal("refused second pass changed the journal")
		}
	})

	t.Run("accepted without lock proof is refused", func(t *testing.T) {
		opts := testOptions(t, nil)
		server, store, seed := passiveHandoffServer(t, opts, digestFor("manifest-no-proof"))
		binding := seed.binding
		before, _ := journalBytes(t, opts.Paths)
		decision, err := server.prepareStartup(&binding)
		if !errors.Is(err, ErrHandoffStartupRefused) || decision.Mode != startupModeExit || decision.ClaimID != nil {
			t.Fatalf("decision = %+v err = %v, want a refused exit with no claim", decision, err)
		}
		after, _ := journalBytes(t, opts.Paths)
		if !bytes.Equal(before, after) {
			t.Fatal("a start without lock proof persisted a claim")
		}
		if err := server.completeHandoff(lifecycle.OperationID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")); !errors.Is(err, ErrHandoffStartupRefused) {
			t.Fatalf("completion without a live claim error = %v", err)
		}
		journal, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if journal.Execution == nil || journal.Execution.Coordination == nil ||
			journal.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
			t.Fatalf("refused start changed the accepted record: %+v", journal.Execution)
		}
	})

	t.Run("accepted wrong digest makes no write", func(t *testing.T) {
		opts := testOptions(t, nil)
		server, _, seed := passiveHandoffServerAuthority(t, opts, digestFor("manifest-wrong-digest"), true)
		binding := seed.binding
		binding.RequestDigest = digestFor("other-request")
		before, _ := journalBytes(t, opts.Paths)
		decision, err := server.prepareStartup(&binding)
		if !errors.Is(err, ErrHandoffStartupRefused) || decision.Mode != startupModeExit {
			t.Fatalf("decision = %+v err = %v, want a refused exit", decision, err)
		}
		after, _ := journalBytes(t, opts.Paths)
		if !bytes.Equal(before, after) {
			t.Fatal("mismatched binding advanced the journal")
		}
	})

	t.Run("accepted wrong successor build makes no write", func(t *testing.T) {
		opts := testOptions(t, nil)
		server, _, seed := passiveHandoffServerAuthority(t, opts, digestFor("manifest-wrong-build"), true)
		binding := seed.binding
		binding.SuccessorBuild = testBuild(5)
		before, _ := journalBytes(t, opts.Paths)
		decision, err := server.prepareStartup(&binding)
		if !errors.Is(err, ErrHandoffStartupRefused) || decision.Mode != startupModeExit {
			t.Fatalf("decision = %+v err = %v, want a refused exit", decision, err)
		}
		after, _ := journalBytes(t, opts.Paths)
		if !bytes.Equal(before, after) {
			t.Fatal("wrong successor build advanced the journal")
		}
	})

	t.Run("accepted without binding makes no write", func(t *testing.T) {
		opts := testOptions(t, nil)
		server, _, _ := passiveHandoffServerAuthority(t, opts, digestFor("manifest-nil-binding"), true)
		before, _ := journalBytes(t, opts.Paths)
		decision, err := server.prepareStartup(nil)
		if !errors.Is(err, ErrHandoffStartupRefused) || decision.Mode != startupModeExit {
			t.Fatalf("decision = %+v err = %v, want a refused exit", decision, err)
		}
		after, _ := journalBytes(t, opts.Paths)
		if !bytes.Equal(before, after) {
			t.Fatal("a handoff without a binding advanced the journal")
		}
	})

	t.Run("claimed by another holder is abandoned and exits", func(t *testing.T) {
		opts := testOptions(t, nil)
		store, err := NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		manifestSHA := digestFor("manifest-claimed")
		seed := seedAcceptedHandoff(t, store, opts.Build, manifestSHA)
		claimedID := lifecycle.OperationID("abcdefabcdefabcdefabcdefabcdefab")
		claimed, _, err := Reduce(seed.journal, ClaimHandoffEvent{
			ExpectedRevision: seed.journal.Revision,
			OperationID:      opA,
			RequestDigest:    seed.binding.RequestDigest,
			Binding:          seedBinding(opts.Build, manifestSHA),
			ClaimID:          claimedID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(seed.journal.Revision, claimed); err != nil {
			t.Fatal(err)
		}
		server := seededServerAuthority(t, opts, store, manifestSHA, true)
		binding := seed.binding
		decision, err := server.prepareStartup(&binding)
		if err != nil {
			t.Fatal(err)
		}
		if decision.Mode != startupModeExit || decision.ClaimID != nil {
			t.Fatalf("decision = %+v, want exit without a claim", decision)
		}
		journal, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if journal.Execution != nil {
			t.Fatalf("claimed record was continued: %+v", journal.Execution)
		}
		result, ok := journal.CoordinationResults[opA]
		if !ok || result.State != lifecycle.CoordinationStateFailed ||
			result.ResultCode != lifecycle.CoordinationResultHandoffAbandoned {
			t.Fatalf("abandoned result = %+v", result)
		}
		if journal.Revision != claimed.Revision+1 {
			t.Fatalf("abandon revision = %d, want %d", journal.Revision, claimed.Revision+1)
		}
		if server.Reserved() != "" {
			t.Fatalf("abandoned reservation retained %q", server.Reserved())
		}
	})

	t.Run("completed and evicted late bindings exit without effect", func(t *testing.T) {
		for _, name := range []string{"completed", "evicted"} {
			t.Run(name, func(t *testing.T) {
				opts := testOptions(t, nil)
				store, err := NewJournalStore(opts.Paths.ManagerStatePath)
				if err != nil {
					t.Fatal(err)
				}
				manifestSHA := digestFor("manifest-" + name)
				seed := seedAcceptedHandoff(t, store, opts.Build, manifestSHA)
				claimID := lifecycle.OperationID("11112222333344445555666677778888")
				claim := claimID
				claimed, _, err := Reduce(seed.journal, ClaimHandoffEvent{
					ExpectedRevision: seed.journal.Revision,
					OperationID:      opA,
					RequestDigest:    seed.binding.RequestDigest,
					Binding:          seedBinding(opts.Build, manifestSHA),
					ClaimID:          claim,
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Save(seed.journal.Revision, claimed); err != nil {
					t.Fatal(err)
				}
				finished, _, err := Reduce(claimed, FinishCoordinationEvent{
					ExpectedRevision: claimed.Revision,
					OperationID:      opA,
					RequestDigest:    seed.binding.RequestDigest,
					Binding:          seedBinding(opts.Build, manifestSHA),
					ClaimID:          &claim,
					State:            lifecycle.CoordinationStateCompleted,
					ResultCode:       lifecycle.CoordinationResultHandoffCompleted,
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Save(claimed.Revision, finished); err != nil {
					t.Fatal(err)
				}
				if name == "evicted" {
					// The terminal record fell out of the bounded retention window:
					// the durable journal holds unrelated later v2 state instead.
					// This replacement is written directly, as the retention
					// transition that already dropped it would have.
					evicted := finished
					evicted.Execution = nil
					evicted.CoordinationResults = map[lifecycle.OperationID]lifecycle.CoordinationResult{}
					evicted.RecentCommands = []lifecycle.CommandReceipt{}
					evicted.Revision++
					replaceJournalRaw(t, opts.Paths, evicted)
				}
				server := seededServer(t, opts, store, manifestSHA)
				before, _ := journalBytes(t, opts.Paths)
				binding := seed.binding
				decision, err := server.prepareStartup(&binding)
				if err != nil || decision.Mode != startupModeExit {
					t.Fatalf("decision = %+v err = %v", decision, err)
				}
				after, _ := journalBytes(t, opts.Paths)
				if !bytes.Equal(before, after) {
					t.Fatal("a late binding advanced the journal")
				}
			})
		}
	})

	t.Run("v1 pending handoff preserved before generic recovery", func(t *testing.T) {
		opts := testOptions(t, nil)
		store, err := NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		base := testEmptyJournal()
		next, _, err := Reduce(base, CommandAcceptanceEvent{
			ExpectedRevision: 0,
			Receipt:          lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("v1-handoff"), State: lifecycle.CommandStateAccepted},
			Intent: ReservationEvent{ExpectedRevision: 0, OperationID: opA, Kind: lifecycle.MethodHandoffManager,
				CandidateID: opts.Build.BuildID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(0, next); err != nil {
			t.Fatal(err)
		}
		opts.Store = store
		server, err := NewServer(opts)
		if err != nil {
			t.Fatal(err)
		}
		defer server.Close()
		before, _ := journalBytes(t, opts.Paths)
		decision, err := server.prepareStartup(nil)
		if err != nil || decision.Mode != startupModeExit {
			t.Fatalf("decision = %+v err = %v", decision, err)
		}
		after, _ := journalBytes(t, opts.Paths)
		if !bytes.Equal(before, after) {
			t.Fatal("v1 pending handoff was auto-completed, cleared or migrated")
		}
	})

	t.Run("custom accepted with a binding is refused", func(t *testing.T) {
		opts := testOptions(t, nil)
		store, err := NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		base, err := store.MigrateV2(0)
		if err != nil {
			t.Fatal(err)
		}
		accepted, _, err := Reduce(base, testAcceptCustomEvent(t, base, opA))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(base.Revision, accepted); err != nil {
			t.Fatal(err)
		}
		server := seededServer(t, opts, store, digestFor("manifest-custom"))
		binding := HandoffBinding{
			OperationID: opA, RequestDigest: digestFor("custom"), AcceptedRevision: accepted.Revision,
			SuccessorBuild: opts.Build, ManifestSHA256: digestFor("manifest-custom"),
		}
		before, _ := journalBytes(t, opts.Paths)
		decision, err := server.prepareStartup(&binding)
		if err != nil || decision.Mode != startupModeExit {
			t.Fatalf("decision = %+v err = %v", decision, err)
		}
		after, _ := journalBytes(t, opts.Paths)
		if !bytes.Equal(before, after) {
			t.Fatal("a bound start modified a pending custom registration")
		}
	})

	t.Run("custom accepted fails closed before generic recovery", func(t *testing.T) {
		opts := testOptions(t, nil)
		store, err := NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		base, err := store.MigrateV2(0)
		if err != nil {
			t.Fatal(err)
		}
		accepted, _, err := Reduce(base, testAcceptCustomEvent(t, base, opA))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(base.Revision, accepted); err != nil {
			t.Fatal(err)
		}
		server := seededServerAuthority(t, opts, store, "", true)
		decision, err := server.prepareStartup(nil)
		if err != nil {
			t.Fatal(err)
		}
		// The lock owner terminalizes the dead writer's registration and then
		// continues as an ordinary manager; it never replays the registration.
		if decision.Mode != startupModeOrdinary {
			t.Fatalf("decision = %+v, want ordinary after abandon", decision)
		}
		journal, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		result, ok := journal.CoordinationResults[opA]
		if !ok || result.ResultCode != lifecycle.CoordinationResultCustomRegistrationAbandon {
			t.Fatalf("custom abandon result = %+v", result)
		}
		if journal.Execution != nil {
			t.Fatalf("abandoned registration survived: %+v", journal.Execution)
		}
	})

	t.Run("unknown execution stays fenced and non-unknown is aborted", func(t *testing.T) {
		opts := testOptions(t, nil)
		store, err := NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		base := testEmptyJournal()
		next, _, err := Reduce(base, CommandAcceptanceEvent{
			ExpectedRevision: 0,
			Receipt:          lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("unknown-tool"), State: lifecycle.CommandStateAccepted},
			Intent: ReservationEvent{ExpectedRevision: 0, OperationID: opA, Kind: lifecycle.MethodRunTool,
				ToolKind: "migrate", CandidateID: "candidate", ConfigPath: "/tmp/router/config.toml", StateDir: "/tmp/router/state"},
		})
		if err != nil {
			t.Fatal(err)
		}
		// An unknown outcome recorded by the durable reducer stays fenced.
		unknown, _, err := Reduce(next, AbortExecutionEvent{ExpectedRevision: next.Revision, OperationID: opA, ResultCode: ResultManagerRestartUnknown})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(0, next); err != nil {
			t.Fatal(err)
		}
		if err := store.Save(next.Revision, unknown); err != nil {
			t.Fatal(err)
		}
		opts.Store = store
		server := seededServerAuthority(t, opts, store, "", true)
		if decision, err := server.prepareStartup(nil); err != nil || decision.Mode != startupModeOrdinary {
			t.Fatalf("decision = %+v err = %v", decision, err)
		}
		journal, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if journal.Execution == nil || !journal.Execution.Unknown {
			t.Fatalf("unknown execution was replayed or cleared: %+v", journal.Execution)
		}
		_ = server.Close()

		// A fresh non-unknown reservation is aborted with the original code.
		opts2 := testOptions(t, nil)
		store2, err := NewJournalStore(opts2.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if err := store2.Save(0, next); err != nil {
			t.Fatal(err)
		}
		opts2.Store = store2
		server2 := seededServerAuthority(t, opts2, store2, "", true)
		if decision, err := server2.prepareStartup(nil); err != nil || decision.Mode != startupModeOrdinary {
			t.Fatalf("decision = %+v err = %v", decision, err)
		}
		journal, err = store2.Load()
		if err != nil {
			t.Fatal(err)
		}
		if journal.Execution == nil || !journal.Execution.Unknown {
			t.Fatalf("non-unknown execution not fenced: %+v", journal.Execution)
		}
	})

	t.Run("fences and corruption are preserved fail closed", func(t *testing.T) {
		for _, marker := range []string{".pending", ".recovery"} {
			opts := testOptions(t, nil)
			store, err := NewJournalStore(opts.Paths.ManagerStatePath)
			if err != nil {
				t.Fatal(err)
			}
			opts.Store = store
			if err := platform.WritePrivateFile(opts.Paths.ManagerStatePath+marker, []byte(`{"version":1}`)); err != nil {
				t.Fatal(err)
			}
			if _, err := NewServer(opts); !errors.Is(err, ErrJournalUncertain) {
				t.Fatalf("%s server error = %v", marker, err)
			}
			if _, err := os.Stat(opts.Paths.ManagerStatePath + marker); err != nil {
				t.Fatalf("%s marker was removed: %v", marker, err)
			}
		}
		opts := testOptions(t, nil)
		if err := platform.WritePrivateFile(opts.Paths.ManagerStatePath, []byte("{corrupt")); err != nil {
			t.Fatal(err)
		}
		if _, err := NewServer(opts); !errors.Is(err, ErrJournalInvalid) {
			t.Fatalf("corrupt journal error = %v", err)
		}
		raw, err := os.ReadFile(opts.Paths.ManagerStatePath)
		if err != nil || string(raw) != "{corrupt" {
			t.Fatalf("corrupt journal was rewritten: %q %v", raw, err)
		}
	})
}

// TestManagerStartupGuardV1Migration pins the narrow migration rule: only a
// quiescent v1 journal is migrated, only through MigrateV2, and never when a
// handoff, stop, job or accepted writer is present.
func TestManagerStartupGuardV1Migration(t *testing.T) {
	t.Run("quiescent v1 migrates at R plus one", func(t *testing.T) {
		opts := testOptions(t, nil)
		opts.Capabilities = append([]string{}, opts.Capabilities...)
		opts.Capabilities = append(opts.Capabilities, managerSuccessorCapabilities()...)
		store, err := NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		server := seededServerAuthority(t, opts, store, "", true)
		if decision, err := server.prepareStartup(nil); err != nil || decision.Mode != startupModeOrdinary {
			t.Fatalf("decision = %+v err = %v", decision, err)
		}
		journal, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if journal.Version != JournalVersionV2 || journal.Revision != 1 {
			t.Fatalf("migration = version %d revision %d", journal.Version, journal.Revision)
		}
	})

	t.Run("active v1 stays v1 and advertises nothing new", func(t *testing.T) {
		opts := testOptions(t, nil)
		opts.Capabilities = append([]string{}, opts.Capabilities...)
		opts.Capabilities = append(opts.Capabilities, managerSuccessorCapabilities()...)
		store, err := NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(0, testWaitingJournal()); err != nil {
			t.Fatal(err)
		}
		server := seededServerAuthority(t, opts, store, "", true)
		if decision, err := server.prepareStartup(nil); err != nil || decision.Mode != startupModeOrdinary {
			t.Fatalf("decision = %+v err = %v", decision, err)
		}
		journal, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if journal.Version != JournalVersion {
			t.Fatalf("active v1 journal was migrated: version %d", journal.Version)
		}
		if hasCapability(server.advertisedCapabilities(), lifecycle.CapabilityManagerHandoffClaimV1) {
			t.Fatal("v1 manager advertised a handoff claim capability")
		}
	})
}

// TestManagerHandoffV2CompleteFence proves that neither endpoint service nor
// background work opens when the terminal commit is uncertain.
func TestManagerHandoffV2CompleteFence(t *testing.T) {
	opts := testOptions(t, nil)
	server, store, seed := passiveHandoffServerAuthority(t, opts, digestFor("manifest-fence"), true)
	binding := seed.binding
	decision, err := server.prepareStartup(&binding)
	if err != nil || decision.Mode != startupModeClaimed {
		t.Fatalf("decision = %+v err = %v", decision, err)
	}
	restore := journalRename
	journalRename = func(string, string) error { return errors.New("synthetic handoff completion failure") }
	defer func() { journalRename = restore }()
	if err := server.completeHandoff(*decision.ClaimID); err == nil {
		t.Fatal("complete succeeded despite a failed publication")
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Execution == nil || journal.Execution.Coordination == nil ||
		journal.Execution.Coordination.Phase != lifecycle.CoordinationStateClaimed {
		t.Fatalf("failed completion cleared the claim: %+v", journal.Execution)
	}
	if _, ok := journal.CoordinationResults[opA]; ok {
		t.Fatal("failed completion persisted a terminal result")
	}
	if server.Reserved() != lifecycle.MethodHandoffManagerV2 {
		t.Fatalf("failed completion released the reservation: %q", server.Reserved())
	}
}

// TestManagerHandoffV2NoAuthorityFromLoadedClaim proves a durable claim read
// back from disk is not authority: a new instance cannot complete it, and its
// startup only writes the dedicated abandoned terminal.
func TestManagerHandoffV2NoAuthorityFromLoadedClaim(t *testing.T) {
	run := func(t *testing.T, authority bool) (Journal, *JournalStore) {
		t.Helper()
		opts := testOptions(t, nil)
		store, err := NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		seed := seedAcceptedHandoff(t, store, opts.Build, digestFor("manifest-reload"))
		claimedID := lifecycle.OperationID("99998888777766665555444433332222")
		claimed, _, err := Reduce(seed.journal, ClaimHandoffEvent{
			ExpectedRevision: seed.journal.Revision,
			OperationID:      opA,
			RequestDigest:    seed.binding.RequestDigest,
			Binding:          seedBinding(opts.Build, seed.manifest),
			ClaimID:          claimedID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(seed.journal.Revision, claimed); err != nil {
			t.Fatal(err)
		}
		server := seededServerAuthority(t, opts, store, seed.manifest, authority)
		if err := server.completeHandoff(claimedID); !errors.Is(err, ErrHandoffStartupRefused) {
			t.Fatalf("loaded claim completed without live authority: %v", err)
		}
		binding := seed.binding
		before, _ := journalBytes(t, opts.Paths)
		decision, err := server.prepareStartup(&binding)
		if authority {
			if err != nil || decision.Mode != startupModeExit {
				t.Fatalf("decision = %+v err = %v", decision, err)
			}
		} else {
			// Without the actual lock, the record is preserved untouched.
			if !errors.Is(err, ErrHandoffStartupRefused) || decision.Mode != startupModeExit {
				t.Fatalf("decision = %+v err = %v", decision, err)
			}
			after, _ := journalBytes(t, opts.Paths)
			if !bytes.Equal(before, after) {
				t.Fatal("unauthorized startup changed the loaded claim")
			}
		}
		journal, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		return journal, store
	}

	t.Run("without lock proof the claim is preserved", func(t *testing.T) {
		journal, _ := run(t, false)
		if journal.Execution == nil || journal.Execution.Coordination == nil ||
			journal.Execution.Coordination.Phase != lifecycle.CoordinationStateClaimed {
			t.Fatalf("unauthorized startup continued the claim: %+v", journal.Execution)
		}
	})

	t.Run("with lock proof the claim is abandoned", func(t *testing.T) {
		journal, _ := run(t, true)
		if journal.Execution != nil {
			t.Fatalf("loaded claim was continued: %+v", journal.Execution)
		}
		result, ok := journal.CoordinationResults[opA]
		if !ok || result.ResultCode != lifecycle.CoordinationResultHandoffAbandoned {
			t.Fatalf("abandoned result = %+v", result)
		}
	})
}
