//go:build darwin

package supervisor

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/lifecycle"
)

// parkRetainedReplay registers its release before launching the admitted handler.
// Callers register server cleanup first: LIFO releases and joins the replay before
// Close waits for admitted handlers, even when a handoff assertion calls Fatal.
func parkRetainedReplay(t *testing.T, server *Server, request lifecycle.Request) (<-chan struct{}, <-chan lifecycle.Reply, func()) {
	t.Helper()
	paused := make(chan struct{}, 1)
	releases := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(releases) }) }
	restoreGate := managerHandleGate
	managerHandleGate = func(req lifecycle.Request) {
		if req.Method == lifecycle.MethodRegisterCustom {
			select {
			case paused <- struct{}{}:
			default:
			}
			<-releases
		}
	}
	replay := make(chan lifecycle.Reply, 1)
	done := make(chan struct{})
	t.Cleanup(func() {
		release()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("released retained replay did not drain")
		}
		managerHandleGate = restoreGate
	})
	go func() {
		defer close(done)
		replay <- server.Handle(context.Background(), request)
	}()
	return paused, replay, release
}

func TestCustomRegistrationRetainedReplayEarlyAbortCleanup(t *testing.T) {
	var drained bool
	var replay <-chan lifecycle.Reply
	var accepted *lifecycle.CommandAccepted
	t.Run("return_while_admitted", func(t *testing.T) {
		resetCustomRegistrationSeams(t)
		opts := v2ManagerOptions(t)
		store, base := seedEmptyV2(t, opts)
		opts.Store = store
		server, err := NewServer(opts)
		if err != nil {
			t.Fatal(err)
		}
		server.markManagerLockHeld()
		var release func()
		t.Cleanup(func() {
			closed := make(chan struct{})
			go func() { _ = server.Close(); close(closed) }()
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Error("cleanup did not release the admitted replay before server.Close")
				// Negative controls must fail boundedly, not leave an orphan.
				if release != nil {
					release()
				}
				select {
				case <-closed:
				case <-time.After(5 * time.Second):
					t.Error("server.Close did not drain after emergency release")
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := server.WaitWorkers(ctx); err != nil {
				t.Error(err)
			}
			drained = true
		})
		id := lifecycle.OperationID("86868686868686868686868686868686")
		router, _ := writeCustomRouter(t, "")
		snapshot := writeCustomSnapshot(t, opts.Paths, id, 7, router)
		request := customRegisterRequest(id, base, 7, sha256HexForTest(snapshot))
		accepted = replyAccepted(t, server.Handle(context.Background(), request))
		waitCustomResultState(t, server, id, lifecycle.CoordinationStateCompleted)
		if err := os.Remove(customSnapshotPath(opts.Paths, id)); err != nil {
			t.Fatal(err)
		}
		paused, result, unblock := parkRetainedReplay(t, server, request)
		replay = result
		release = unblock
		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			t.Fatal("replay not admitted")
		}
		// Simulate the assertion-abort path without deliberately failing this test:
		// no handoff, no normal release, only testing.T's actual LIFO cleanup.
	})
	if !drained {
		t.Fatal("server cleanup did not complete")
	}
	select {
	case got := <-replay:
		ack := replyAccepted(t, got)
		if ack.OperationID != accepted.OperationID || ack.AcceptedRevision != accepted.AcceptedRevision {
			t.Fatalf("cleanup changed retained ACK: %+v, want %+v", ack, accepted)
		}
	default:
		t.Fatal("cleanup did not join the retained handler")
	}
}

// TestCustomRegistrationRetainedPrecheckBeatsHandoffClosure covers the danger
// window where a retained same-ID registration replay is already admitted when
// another GUI's handoff acceptance closes mutation admission. Handle's closed
// shortcut was evaluated before the closure, so only the handler's own ordering
// can still return the original ACK (or the request_id_conflict of another
// round). No input I/O may be repeated and the replay must add no effect.
func TestCustomRegistrationRetainedPrecheckBeatsHandoffClosure(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		name := "identical_replay_keeps_original_ack"
		if conflict {
			name = "conflicting_replay_is_request_id_conflict"
		}
		t.Run(name, func(t *testing.T) {
			resetCustomRegistrationSeams(t)
			opts := v2ManagerOptions(t)
			paths := opts.Paths
			candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
			verified, _, _, err := VerifyManagerCandidate(paths, candidate.Path)
			if err != nil {
				t.Fatal(err)
			}
			store, base := seedEmptyV2(t, opts)
			opts.Store = store
			server, err := NewServer(opts)
			if err != nil {
				t.Fatal(err)
			}
			server.markManagerLockHeld()
			t.Cleanup(func() {
				_ = server.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = server.WaitWorkers(ctx)
			})

			id := lifecycle.OperationID("84848484848484848484848484848484")
			router, _ := writeCustomRouter(t, "")
			settings := lifecycle.Revision(7)
			snapshot := writeCustomSnapshot(t, paths, id, settings, router)
			snapshotSHA := sha256HexForTest(snapshot)
			request := customRegisterRequest(id, base, settings, snapshotSHA)
			first := replyAccepted(t, server.Handle(context.Background(), request))
			waitCustomResultState(t, server, id, lifecycle.CoordinationStateCompleted)
			if server.currentJournal().Execution != nil {
				t.Fatalf("completed registration left an execution: %+v", server.currentJournal().Execution)
			}
			// The retained replay must never re-read the GUI input.
			if err := os.Remove(customSnapshotPath(paths, id)); err != nil {
				t.Fatal(err)
			}
			var captures int
			customSnapshotAfterCapture = func(lifecycle.OperationID) { captures++ }

			replayRequest := request
			if conflict {
				replayRequest = customRegisterRequest(id, base, settings, strings.Repeat("b", 64))
			}
			pauses, replay, release := parkRetainedReplay(t, server, replayRequest)
			select {
			case <-pauses:
			case <-time.After(10 * time.Second):
				t.Fatal("the retained replay was not admitted")
			}
			// Another GUI accepts a handoff while the replay is in flight. The
			// durable acceptance closes mutation admission for every new request.
			accepted := replyAccepted(t, server.Handle(context.Background(), v2HandoffRequest(
				lifecycle.OperationID("85858585858585858585858585858585"),
				server.currentJournal().Revision,
				verified.Build,
			)))
			if !server.admissionClosed() {
				t.Fatal("the handoff acceptance did not close mutation admission")
			}
			if accepted.AcceptedRevision == 0 {
				t.Fatal("handoff acceptance was not durable")
			}
			before := readJournalBytes(t, paths.ManagerStatePath)
			release()

			var got lifecycle.Reply
			select {
			case got = <-replay:
			case <-time.After(10 * time.Second):
				t.Fatal("the retained replay never completed")
			}
			if conflict {
				if got.Error == nil || got.Error.Code != lifecycle.CodeRequestIDConflict {
					t.Fatalf("conflicting replay = %+v %#v", got.Error, got.Result)
				}
			} else {
				acked, ok := got.Result.(*lifecycle.CommandAccepted)
				if got.Error != nil || !ok {
					t.Fatalf("identical replay = %+v %#v", got.Error, got.Result)
				}
				if acked.AcceptedRevision != first.AcceptedRevision || acked.OperationID != id {
					t.Fatalf("identical replay ACK = %+v, want revision %d", acked, first.AcceptedRevision)
				}
			}
			if captures != 0 {
				t.Fatal("the retained replay re-read the deleted snapshot input")
			}
			if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
				t.Fatal("the retained replay advanced the journal")
			}
			journal := server.currentJournal()
			if journal.Revision != accepted.AcceptedRevision {
				t.Fatalf("replay revision = %d, want %d", journal.Revision, accepted.AcceptedRevision)
			}
			if journal.Execution == nil || journal.Execution.OperationID.String() !=
				lifecycle.OperationID("85858585858585858585858585858585").String() {
				t.Fatalf("replay replaced the accepted handoff: %+v", journal.Execution)
			}
			if result, ok := journal.CoordinationResults[id]; !ok ||
				result.State != lifecycle.CoordinationStateCompleted {
				t.Fatalf("replay changed the original result: %+v", journal.CoordinationResults[id])
			}
		})
	}
}
