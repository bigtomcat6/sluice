//go:build darwin

package supervisor

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"sluice/internal/lifecycle"
)

// TestCoordJournalV2 starts with the existing Load/Save API so its first RED is
// behavioral (the v2 schema is rejected), not a missing-type compile failure.
func TestCoordJournalV2(t *testing.T) {
	t.Run("empty v2 journal loads and only writes the v2 extension in v2", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		writeJournalRaw(t, path, coordinationV2Empty)
		loaded, err := store.Load()
		if err != nil {
			t.Fatalf("valid empty v2 journal rejected: %v", err)
		}
		if loaded.Version != JournalVersionV2 || loaded.Revision != 0 {
			t.Fatalf("loaded v2 = %#v", loaded)
		}
		if loaded.CoordinationResults == nil || len(loaded.CoordinationResults) != 0 {
			t.Fatalf("coordination results = %#v, want empty map", loaded.CoordinationResults)
		}

		next := loaded
		next.Revision = 1
		if err := store.Save(0, next); err != nil {
			t.Fatal(err)
		}
		raw := string(readJournalRaw(t, path))
		if !strings.Contains(raw, `"version":2`) || !strings.Contains(raw, `"coordination_results":{}`) {
			t.Fatalf("v2 save lost the v2 schema: %s", raw)
		}
	})

	t.Run("v1 keeps the exact old wire shape", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		current := testEmptyJournal()
		current.Revision = 1
		if err := store.Save(0, current); err != nil {
			t.Fatal(err)
		}
		want := `{"version":1,"revision":"1","job":null,"launch_target":null,"previous_version":null,"auto_policy":{"enabled":false},"skipped_candidates":[],"recent_commands":[],"manual_stop":null,"execution":null}`
		if got := string(readJournalRaw(t, path)); got != want {
			t.Fatalf("v1 shape changed:\nwant %s\ngot  %s", want, got)
		}
		loaded, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		loaded.AutoPolicy.Enabled = true
		loaded.Revision = 2
		if err := store.Save(1, loaded); err != nil {
			t.Fatal(err)
		}
		if raw := string(readJournalRaw(t, path)); strings.Contains(raw, "coordination") {
			t.Fatalf("v1 save emitted a v2 extension: %s", raw)
		}
	})

	t.Run("old v1 fixture loads and saves without new fields", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		old := `{"version":1,"revision":"0","job":null,"launch_target":null,"previous_version":null,"auto_policy":{"enabled":false},"skipped_candidates":[],"recent_commands":[],"manual_stop":null,"execution":null}`
		writeJournalRaw(t, path, old)
		loaded, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		next := loaded
		next.Revision = 1
		if err := store.Save(0, next); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Load(); err != nil {
			t.Fatalf("saved v1 did not reload: %v", err)
		}
		if raw := string(readJournalRaw(t, path)); strings.Contains(raw, "coordination") {
			t.Fatalf("old fixture migration wrote v2 fields: %s", raw)
		}
	})

	t.Run("handoff binding has the exact recovery-selection JSON shape", func(t *testing.T) {
		binding := HandoffBinding{
			OperationID:      opB,
			RequestDigest:    digestFor("handoff"),
			AcceptedRevision: 7,
			SuccessorBuild:   testBuild(2),
			ManifestSHA256:   digestFor("manifest"),
		}
		raw, err := json.Marshal(binding)
		if err != nil {
			t.Fatal(err)
		}
		var document map[string]json.RawMessage
		if err := json.Unmarshal(raw, &document); err != nil {
			t.Fatal(err)
		}
		want := []string{"operation_id", "request_digest", "accepted_revision", "successor_build", "manifest_sha256"}
		if len(document) != len(want) {
			t.Fatalf("handoff binding keys = %s", raw)
		}
		for _, key := range want {
			if _, ok := document[key]; !ok {
				t.Fatalf("handoff binding missing %s: %s", key, raw)
			}
		}
		var roundTrip HandoffBinding
		if err := json.Unmarshal(raw, &roundTrip); err != nil || roundTrip != binding {
			t.Fatalf("handoff binding round trip = %#v, %v", roundTrip, err)
		}
	})

	t.Run("coordination execution and terminal result round trip", func(t *testing.T) {
		store, _ := newCoordinationStore(t)
		accepted := coordinationAcceptedJournal(t)
		if err := store.Save(0, accepted); err != nil {
			t.Fatal(err)
		}
		loaded, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if loaded.Execution == nil || loaded.Execution.Coordination == nil ||
			loaded.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
			t.Fatalf("loaded execution = %#v", loaded.Execution)
		}
		completed, _ := mustReduce(t, loaded, testCustomFinishEvent(loaded, opA))
		if err := store.Save(loaded.Revision, completed); err != nil {
			t.Fatal(err)
		}
		loaded, err = store.Load()
		if err != nil {
			t.Fatal(err)
		}
		projected, err := CoordinationResultFor(loaded, opA)
		if err != nil || projected.Record == nil || projected.Record.CompletedRevision == nil ||
			*projected.Record.CompletedRevision != loaded.Revision {
			t.Fatalf("round-trip result = %#v, %v", projected.Record, err)
		}
	})

	t.Run("v1 rejects both new extension fields", func(t *testing.T) {
		for name, base := range map[string]Journal{
			"coordination results": testEmptyJournal(),
			"execution coordination": func() Journal {
				accepted := coordinationAcceptedJournal(t)
				accepted.CoordinationResults = nil
				return accepted
			}(),
		} {
			t.Run(name, func(t *testing.T) {
				raw := rawJournal(t, base)
				raw = mutateJournal(t, raw, func(doc map[string]any) {
					doc["version"] = 1
					if _, ok := doc["coordination_results"]; ok {
						delete(doc, "coordination_results")
					}
					if name == "coordination results" {
						doc["coordination_results"] = map[string]any{}
					}
				})
				store, path := newJournalTestStore(t)
				writeJournalRaw(t, path, string(raw))
				if _, err := store.Load(); err == nil {
					t.Fatal("v1 accepted a v2 extension field")
				}
			})
		}
	})

	t.Run("strict v2 nested presence and union rules", func(t *testing.T) {
		accepted := coordinationAcceptedJournal(t)
		handoffAccepted := coordinationHandoffAcceptedJournal(t)
		claimed := coordinationClaimedJournal(t)
		completed := coordinationCompletedJournal(t)
		cases := []struct {
			name   string
			base   Journal
			mutate func(map[string]any)
		}{
			{
				name: "missing results object", base: testV2Journal(),
				mutate: func(doc map[string]any) { delete(doc, "coordination_results") },
			},
			{
				name: "null results object", base: testV2Journal(),
				mutate: func(doc map[string]any) { doc["coordination_results"] = nil },
			},
			{
				name: "wrong results type", base: testV2Journal(),
				mutate: func(doc map[string]any) { doc["coordination_results"] = []any{} },
			},
			{
				name: "execution coordination missing", base: accepted,
				mutate: func(doc map[string]any) { delete(doc["execution"].(map[string]any), "coordination") },
			},
			{
				name: "execution coordination unknown field", base: accepted,
				mutate: func(doc map[string]any) {
					doc["execution"].(map[string]any)["coordination"].(map[string]any)["extra"] = 1
				},
			},
			{
				name: "expected revision missing", base: accepted,
				mutate: func(doc map[string]any) {
					delete(doc["execution"].(map[string]any)["coordination"].(map[string]any), "expected_revision")
				},
			},
			{
				name: "claim id missing", base: accepted,
				mutate: func(doc map[string]any) {
					delete(doc["execution"].(map[string]any)["coordination"].(map[string]any), "claim_id")
				},
			},
			{
				name: "accepted carries claim", base: accepted,
				mutate: func(doc map[string]any) {
					coordination := doc["execution"].(map[string]any)["coordination"].(map[string]any)
					coordination["claim_id"] = opC.String()
					coordination["claim_revision"] = "2"
				},
			},
			{
				name: "invalid phase", base: accepted,
				mutate: func(doc map[string]any) {
					doc["execution"].(map[string]any)["coordination"].(map[string]any)["phase"] = "spawned"
				},
			},
			{
				name: "binding missing settings revision", base: accepted,
				mutate: func(doc map[string]any) {
					binding := doc["execution"].(map[string]any)["coordination"].(map[string]any)["binding"].(map[string]any)
					delete(binding, "settings_revision")
				},
			},
			{
				name: "binding unknown field", base: accepted,
				mutate: func(doc map[string]any) {
					binding := doc["execution"].(map[string]any)["coordination"].(map[string]any)["binding"].(map[string]any)
					binding["extra"] = 1
				},
			},
			{
				name: "binding kind does not match method", base: accepted,
				mutate: func(doc map[string]any) {
					doc["execution"].(map[string]any)["kind"] = lifecycle.MethodHandoffManagerV2
				},
			},
			{
				name: "claimed missing claim", base: claimed,
				mutate: func(doc map[string]any) {
					coordination := doc["execution"].(map[string]any)["coordination"].(map[string]any)
					coordination["claim_id"] = nil
					coordination["claim_revision"] = nil
				},
			},
			{
				name: "result unknown field", base: completed,
				mutate: func(doc map[string]any) {
					result := doc["coordination_results"].(map[string]any)[opA.String()].(map[string]any)
					result["extra"] = 1
				},
			},
			{
				name: "result disagrees with retained receipt", base: completed,
				mutate: func(doc map[string]any) {
					result := doc["coordination_results"].(map[string]any)[opA.String()].(map[string]any)
					result["accepted_revision"] = "9"
				},
			},
			{
				name: "completed result missing candidate", base: completed,
				mutate: func(doc map[string]any) {
					result := doc["coordination_results"].(map[string]any)[opA.String()].(map[string]any)
					result["candidate"] = nil
				},
			},
			{
				name: "handoff successor build unknown field", base: handoffAccepted,
				mutate: func(doc map[string]any) {
					build := handoffSuccessorBuild(doc)
					build["extra"] = 1
				},
			},
			{
				name: "handoff successor build missing field", base: handoffAccepted,
				mutate: func(doc map[string]any) {
					delete(handoffSuccessorBuild(doc), "commit")
				},
			},
			{
				name: "handoff successor build null field", base: handoffAccepted,
				mutate: func(doc map[string]any) {
					handoffSuccessorBuild(doc)["build_id"] = nil
				},
			},
			{
				name: "handoff successor build uppercase alias replaces version", base: handoffAccepted,
				mutate: func(doc map[string]any) {
					build := handoffSuccessorBuild(doc)
					build["VERSION"] = build["version"]
					delete(build, "version")
				},
			},
			{
				name: "handoff successor build version with conflicting uppercase alias", base: handoffAccepted,
				mutate: func(doc map[string]any) {
					handoffSuccessorBuild(doc)["VERSION"] = "9.9.9"
				},
			},
			{
				name: "handoff successor build mixed-case alias replaces build id", base: handoffAccepted,
				mutate: func(doc map[string]any) {
					build := handoffSuccessorBuild(doc)
					build["Build_Id"] = build["build_id"]
					delete(build, "build_id")
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := mutateJournal(t, rawJournal(t, tc.base), tc.mutate)
				store, path := newJournalTestStore(t)
				writeJournalRaw(t, path, string(raw))
				if _, err := store.Load(); err == nil {
					t.Fatal("strict v2 schema violation was accepted")
				}
				next := testEmptyJournal()
				next.Revision = 1
				if err := store.Save(0, next); err == nil {
					t.Fatal("save overwrote an invalid v2 journal")
				}
				if got := string(readJournalRaw(t, path)); got != string(raw) {
					t.Fatal("invalid v2 bytes changed")
				}
			})
		}
	})
}

// TestCoordJournalSaveTerminalMatrix drives Save with directly constructed
// journals so the publication boundary enforces the same terminal matrix as the
// dedicated reducer.
func TestCoordJournalSaveTerminalMatrix(t *testing.T) {
	cases := []struct {
		name    string
		base    func(*testing.T) Journal
		state   string
		code    string
		wantErr bool
	}{
		{"accepted handoff spawn failure", coordinationHandoffAcceptedJournal,
			lifecycle.CoordinationStateFailed, lifecycle.CoordinationResultHandoffSpawnFailed, false},
		{"accepted handoff completion", coordinationHandoffAcceptedJournal,
			lifecycle.CoordinationStateCompleted, lifecycle.CoordinationResultHandoffCompleted, true},
		{"accepted handoff endpoint failure", coordinationHandoffAcceptedJournal,
			lifecycle.CoordinationStateFailed, lifecycle.CoordinationResultHandoffEndpointFailed, true},
		{"accepted handoff abandonment", coordinationHandoffAcceptedJournal,
			lifecycle.CoordinationStateFailed, lifecycle.CoordinationResultHandoffAbandoned, true},
		{"claimed handoff completion", coordinationClaimedJournal,
			lifecycle.CoordinationStateCompleted, lifecycle.CoordinationResultHandoffCompleted, false},
		{"claimed handoff endpoint failure", coordinationClaimedJournal,
			lifecycle.CoordinationStateFailed, lifecycle.CoordinationResultHandoffEndpointFailed, false},
		{"claimed handoff abandonment", coordinationClaimedJournal,
			lifecycle.CoordinationStateFailed, lifecycle.CoordinationResultHandoffAbandoned, false},
		{"claimed handoff spawn failure", coordinationClaimedJournal,
			lifecycle.CoordinationStateFailed, lifecycle.CoordinationResultHandoffSpawnFailed, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			current := tc.base(t)
			before := rawJournal(t, current)
			store, path := newJournalTestStore(t)
			writeJournalRaw(t, path, string(before))
			next := coordinationTerminalJournal(t, current, tc.state, tc.code)
			err := store.Save(current.Revision, next)
			if tc.wantErr {
				if !errors.Is(err, ErrJournalInvalid) {
					t.Fatalf("Save error = %v, want %v", err, ErrJournalInvalid)
				}
				if got := string(readJournalRaw(t, path)); got != string(before) {
					t.Fatal("rejected Save changed the accepted journal bytes")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCoordJournalAcceptedContinuation(t *testing.T) {
	t.Run("unchanged accepted intent with compatible policy update persists", func(t *testing.T) {
		accepted := coordinationHandoffAcceptedJournal(t)
		store, path := newJournalTestStore(t)
		writeJournalRaw(t, path, string(rawJournal(t, accepted)))
		next := cloneJournal(accepted)
		next.Revision = accepted.Revision + 1
		next.AutoPolicy.Enabled = true
		if err := store.Save(accepted.Revision, next); err != nil {
			t.Fatal(err)
		}
		loaded, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if !loaded.AutoPolicy.Enabled || loaded.Execution == nil ||
			loaded.Execution.Coordination == nil ||
			loaded.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
			t.Fatalf("accepted continuation = %#v", loaded)
		}
	})

	t.Run("unrelated receipt insert persists during accepted work", func(t *testing.T) {
		accepted := coordinationHandoffAcceptedJournal(t)
		store, path := newJournalTestStore(t)
		writeJournalRaw(t, path, string(rawJournal(t, accepted)))
		next, _ := mustReduce(t, accepted, RecordCommandEvent{
			ExpectedRevision: accepted.Revision,
			Receipt: lifecycle.CommandReceipt{
				ID: opD, RequestDigest: digestFor("unrelated"),
				AcceptedRevision: accepted.Revision + 1, State: lifecycle.CommandCompleted,
				ResultCode: "not_idle",
			},
		})
		if !coordinationHasReceipt(next, opD) || !coordinationHasReceipt(next, opB) {
			t.Fatalf("receipt insert = %#v", next.RecentCommands)
		}
		if err := store.Save(accepted.Revision, next); err != nil {
			t.Fatal(err)
		}
		loaded, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if !coordinationHasReceipt(loaded, opD) || loaded.Execution == nil ||
			loaded.Execution.Coordination == nil ||
			loaded.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
			t.Fatalf("loaded insert = %#v", loaded)
		}
	})

	t.Run("accepted retention evicts receipt and result together and pins the active claim", func(t *testing.T) {
		current := testV2Journal()
		customAccepted, _ := mustReduce(t, current, testAcceptCustomEvent(t, current, opA))
		current, _ = mustReduce(t, customAccepted, testCustomFinishEvent(customAccepted, opA))
		for i := 0; len(current.RecentCommands) < maxRecentCommandReceipts-1; i++ {
			id := testCoordinationID(0x500 + i)
			next, _ := mustReduce(t, current, RecordCommandEvent{
				ExpectedRevision: current.Revision,
				Receipt: lifecycle.CommandReceipt{
					ID: id, RequestDigest: digestFor("filler-" + id.String()),
					AcceptedRevision: current.Revision + 1, State: lifecycle.CommandCompleted,
					ResultCode: "not_idle",
				},
			})
			current = next
		}
		accepted, _ := mustReduce(t, current, testAcceptHandoffEvent(t, current, opB))
		if len(accepted.RecentCommands) != maxRecentCommandReceipts ||
			!coordinationHasReceipt(accepted, opA) || !coordinationHasReceipt(accepted, opB) {
			t.Fatalf("accepted journal = %d receipts", len(accepted.RecentCommands))
		}
		store, path := newJournalTestStore(t)
		writeJournalRaw(t, path, string(rawJournal(t, accepted)))

		next, _ := mustReduce(t, accepted, RecordCommandEvent{
			ExpectedRevision: accepted.Revision,
			Receipt: lifecycle.CommandReceipt{
				ID: opD, RequestDigest: digestFor("post-accept"),
				AcceptedRevision: accepted.Revision + 1, State: lifecycle.CommandCompleted,
				ResultCode: "not_idle",
			},
		})
		if len(next.RecentCommands) != maxRecentCommandReceipts {
			t.Fatalf("retention = %d receipts", len(next.RecentCommands))
		}
		if coordinationHasReceipt(next, opA) {
			t.Fatal("oldest receipt was not evicted")
		}
		if _, ok := next.CoordinationResults[opA]; ok {
			t.Fatal("evicted receipt's result was not pruned")
		}
		if !coordinationHasReceipt(next, opB) || !coordinationHasReceipt(next, opD) {
			t.Fatalf("retained receipts = %#v", next.RecentCommands)
		}
		if err := store.Save(accepted.Revision, next); err != nil {
			t.Fatal(err)
		}
		loaded, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if coordinationHasReceipt(loaded, opA) {
			t.Fatal("reloaded oldest receipt")
		}
		if _, ok := loaded.CoordinationResults[opA]; ok {
			t.Fatal("reloaded evicted result")
		}
		if !coordinationHasReceipt(loaded, opB) || !coordinationHasReceipt(loaded, opD) {
			t.Fatalf("reloaded receipts = %#v", loaded.RecentCommands)
		}
	})

	t.Run("non-atomic accepted retention is rejected", func(t *testing.T) {
		current := coordinationCompletedJournal(t)
		accepted, _ := mustReduce(t, current, testAcceptHandoffEvent(t, current, opB))
		before := rawJournal(t, accepted)
		store, path := newJournalTestStore(t)
		writeJournalRaw(t, path, string(before))

		prunedResult := cloneJournal(accepted)
		prunedResult.Revision = accepted.Revision + 1
		delete(prunedResult.CoordinationResults, opA)
		if err := store.Save(accepted.Revision, prunedResult); !errors.Is(err, ErrJournalInvalid) {
			t.Fatalf("result-only prune error = %v, want %v", err, ErrJournalInvalid)
		}
		if got := string(readJournalRaw(t, path)); got != string(before) {
			t.Fatal("rejected result prune changed journal bytes")
		}

		evictedReceipt := cloneJournal(accepted)
		evictedReceipt.Revision = accepted.Revision + 1
		retained := evictedReceipt.RecentCommands[:0]
		for _, receipt := range evictedReceipt.RecentCommands {
			if receipt.ID != opA {
				retained = append(retained, receipt)
			}
		}
		evictedReceipt.RecentCommands = retained
		if err := store.Save(accepted.Revision, evictedReceipt); !errors.Is(err, ErrJournalInvalid) {
			t.Fatalf("receipt-only eviction error = %v, want %v", err, ErrJournalInvalid)
		}
		if got := string(readJournalRaw(t, path)); got != string(before) {
			t.Fatal("rejected receipt eviction changed journal bytes")
		}
	})

	t.Run("changed accepted intent is rejected", func(t *testing.T) {
		accepted := coordinationHandoffAcceptedJournal(t)
		before := rawJournal(t, accepted)
		store, path := newJournalTestStore(t)
		writeJournalRaw(t, path, string(before))
		changedBinding := *testHandoffBinding()
		changedBinding.ManifestSHA256 = digestFor("other-manifest")
		next := cloneJournal(accepted)
		next.Revision = accepted.Revision + 1
		next.Execution.Coordination.Binding = &changedBinding
		if err := store.Save(accepted.Revision, next); !errors.Is(err, ErrTargetChanged) {
			t.Fatalf("Save error = %v, want %v", err, ErrTargetChanged)
		}
		if got := string(readJournalRaw(t, path)); got != string(before) {
			t.Fatal("rejected accepted intent changed journal bytes")
		}
	})
}

func TestCoordJournalMigration(t *testing.T) {
	t.Run("missing journal migrates to v2 at revision one", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		current, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if !CanMigrateV2(current) {
			t.Fatal("missing journal was not quiescent")
		}
		migrated, err := store.MigrateV2(0)
		if err != nil {
			t.Fatal(err)
		}
		if migrated.Version != JournalVersionV2 || migrated.Revision != 1 ||
			migrated.CoordinationResults == nil {
			t.Fatalf("migrated = %#v", migrated)
		}
		if raw := string(readJournalRaw(t, path)); !strings.Contains(raw, `"version":2`) {
			t.Fatalf("migrated bytes = %s", raw)
		}
	})

	t.Run("idle v1 preserves fields and advances exactly one revision", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		current := testEmptyJournal()
		current.Revision = 1
		current.AutoPolicy.Enabled = true
		current.SkippedCandidates = []string{"skipped"}
		current.LaunchTarget = testWaitingJournal().LaunchTarget
		current.RecentCommands = []lifecycle.CommandReceipt{{
			ID: opA, RequestDigest: digestFor("terminal"), AcceptedRevision: 1,
			State: lifecycle.CommandFailed, ResultCode: lifecycle.CodeIO,
		}}
		if err := store.Save(0, current); err != nil {
			t.Fatal(err)
		}
		oldRaw := string(readJournalRaw(t, path))
		if !CanMigrateV2(current) {
			t.Fatal("idle v1 was not migratable")
		}
		migrated, err := store.MigrateV2(current.Revision)
		if err != nil {
			t.Fatal(err)
		}
		if migrated.Version != JournalVersionV2 || migrated.Revision != current.Revision+1 ||
			!migrated.AutoPolicy.Enabled ||
			len(migrated.RecentCommands) != 1 || migrated.RecentCommands[0] != current.RecentCommands[0] ||
			!launchTargetsEqual(migrated.LaunchTarget, current.LaunchTarget) ||
			len(migrated.SkippedCandidates) != 1 || len(migrated.CoordinationResults) != 0 {
			t.Fatalf("migration rewrote durable intent: %#v", migrated)
		}
		if oldRaw == string(readJournalRaw(t, path)) {
			t.Fatal("migration did not publish new bytes")
		}
	})

	t.Run("active, unknown, manual, unaccepted and nonterminal work blocks migration", func(t *testing.T) {
		unknown := testEmptyJournal()
		unknown.Revision = 1
		unknown.Execution = &ExecutionIntent{
			OperationID: opA, Kind: lifecycle.MethodStart, RequestDigest: digestFor("execution"),
			CandidateID: testTarget('b').CandidateID, Unknown: true,
		}
		manual, identity := testManualStopJournal(t, lifecycle.MethodStop, "manual")
		forced, _ := mustReduce(t, manual, ForceAcceptEvent{
			OperationID: opB, StopOperationID: opA, ExpectedRevision: manual.Revision,
			ExpectedCore: identity, RequestDigest: digestFor("force"),
		})
		accepted := testEmptyJournal()
		accepted.Revision = 1
		accepted.RecentCommands = []lifecycle.CommandReceipt{{
			ID: opA, RequestDigest: digestFor("accepted"), AcceptedRevision: 1,
			State: lifecycle.CommandStateAccepted,
		}}
		cases := map[string]Journal{
			"nonterminal job":   testWaitingJournal(),
			"unknown execution": unknown,
			"manual stop":       manual,
			"force attempt":     forced,
			"accepted command":  accepted,
		}
		for name, current := range cases {
			t.Run(name, func(t *testing.T) {
				if CanMigrateV2(current) {
					t.Fatal("active work was reported quiescent")
				}
				store, path := newJournalTestStore(t)
				writeJournalRaw(t, path, string(rawJournal(t, current)))
				before := string(readJournalRaw(t, path))
				if _, err := store.MigrateV2(current.Revision); !errors.Is(err, ErrTransactionBusy) {
					t.Fatalf("migrate = %v, want transaction busy", err)
				}
				if got := string(readJournalRaw(t, path)); got != before {
					t.Fatal("blocked migration changed the v1 journal")
				}
				loaded, err := store.Load()
				if err != nil {
					t.Fatal(err)
				}
				if loaded.Version != JournalVersion {
					t.Fatal("blocked migration changed the journal version")
				}
			})
		}
	})

	t.Run("save cannot clear retained records to fabricate quiescence", func(t *testing.T) {
		store, _ := newJournalTestStore(t)
		current := testEmptyJournal()
		current.Revision = 1
		for i := 0; i < 3; i++ {
			id := testCoordinationID(0x500 + i)
			current.RecentCommands = append(current.RecentCommands, lifecycle.CommandReceipt{
				ID: id, RequestDigest: digestFor("terminal-" + id.String()), AcceptedRevision: 1,
				State: lifecycle.CommandFailed, ResultCode: lifecycle.CodeIO,
			})
		}
		if err := store.Save(0, current); err != nil {
			t.Fatal(err)
		}
		trimmed := current
		trimmed.Revision = current.Revision + 1
		trimmed.RecentCommands = append([]lifecycle.CommandReceipt{}, current.RecentCommands[1:]...)
		if err := store.Save(current.Revision, trimmed); !errors.Is(err, ErrJournalInvalid) {
			t.Fatalf("record-clearing save = %v, want invalid", err)
		}
	})

	t.Run("expected revision conflict and overflow are rejected", func(t *testing.T) {
		store, _ := newJournalTestStore(t)
		current := testEmptyJournal()
		current.Revision = 1
		if err := store.Save(0, current); err != nil {
			t.Fatal(err)
		}
		if _, err := store.MigrateV2(0); !errors.Is(err, ErrRevisionConflict) {
			t.Fatalf("stale migration = %v, want revision conflict", err)
		}

		overflowStore, overflowPath := newJournalTestStore(t)
		overflow := testEmptyJournal()
		overflow.Revision = lifecycle.Revision(^uint64(0))
		writeJournalRaw(t, overflowPath, string(rawJournal(t, overflow)))
		if _, err := overflowStore.MigrateV2(overflow.Revision); !errors.Is(err, ErrRevisionOverflow) {
			t.Fatalf("overflow migration = %v, want overflow", err)
		}
	})

	t.Run("ordinary save cannot jump versions or downgrade v2", func(t *testing.T) {
		store, _ := newJournalTestStore(t)
		current := testEmptyJournal()
		current.Revision = 1
		if err := store.Save(0, current); err != nil {
			t.Fatal(err)
		}
		jump := current
		jump.Version = JournalVersionV2
		jump.Revision = 2
		jump.CoordinationResults = map[lifecycle.OperationID]lifecycle.CoordinationResult{}
		if err := store.Save(current.Revision, jump); !errors.Is(err, ErrJournalInvalid) {
			t.Fatalf("version jump save = %v, want invalid", err)
		}

		migrated, err := store.MigrateV2(current.Revision)
		if err != nil {
			t.Fatal(err)
		}
		downgrade := migrated
		downgrade.Version = JournalVersion
		downgrade.Revision = migrated.Revision + 1
		downgrade.CoordinationResults = nil
		if err := store.Save(migrated.Revision, downgrade); !errors.Is(err, ErrJournalInvalid) {
			t.Fatalf("downgrade save = %v, want invalid", err)
		}
		same, err := store.MigrateV2(migrated.Revision)
		if err != nil || same.Revision != migrated.Revision || same.Version != JournalVersionV2 {
			t.Fatalf("v2 migration replay = %#v, %v", same, err)
		}
	})

	t.Run("migration write failure preserves v1 and recovery evidence", func(t *testing.T) {
		store, path := newJournalTestStore(t)
		current := testEmptyJournal()
		current.Revision = 1
		if err := store.Save(0, current); err != nil {
			t.Fatal(err)
		}
		before := string(readJournalRaw(t, path))
		restoreJournalSeams(t)
		journalSyncCount = 0
		journalDirSync = syncCallCounter(map[int]bool{1: true})
		if _, err := store.MigrateV2(current.Revision); err == nil {
			t.Fatal("migration unexpectedly succeeded")
		}
		if got := string(readJournalRaw(t, path)); got != before {
			t.Fatal("failed migration changed the v1 journal")
		}
		if _, err := os.Lstat(store.recoveryPath()); err != nil {
			t.Fatal("recovery evidence was not preserved")
		}
		assertUncertainFresh(t, path)
	})
}

func TestCoordJournalFence(t *testing.T) {
	for _, suffix := range []string{".pending", ".recovery"} {
		t.Run(suffix, func(t *testing.T) {
			store, path := newJournalTestStore(t)
			current := testEmptyJournal()
			current.Revision = 1
			if err := store.Save(0, current); err != nil {
				t.Fatal(err)
			}
			before := string(readJournalRaw(t, path))
			markerPath := path + suffix
			writeJournalRaw(t, markerPath, `{"version":1,"expected":"0","next":"1"}`)
			markerBefore := string(readJournalRaw(t, markerPath))

			if _, err := store.Load(); !errors.Is(err, ErrJournalUncertain) {
				t.Fatalf("load = %v, want uncertain", err)
			}
			next := current
			next.Revision = 2
			next.AutoPolicy.Enabled = true
			if err := store.Save(current.Revision, next); !errors.Is(err, ErrJournalUncertain) {
				t.Fatalf("save = %v, want uncertain", err)
			}
			if _, err := store.MigrateV2(current.Revision); !errors.Is(err, ErrJournalUncertain) {
				t.Fatalf("migrate = %v, want uncertain", err)
			}
			if got := string(readJournalRaw(t, path)); got != before {
				t.Fatal("fenced operation changed the journal")
			}
			if got := string(readJournalRaw(t, markerPath)); got != markerBefore {
				t.Fatal("fenced operation changed the marker")
			}
		})
	}

	t.Run("unknown version and corrupt v2 stay paused", func(t *testing.T) {
		cases := map[string]string{
			"future version":  strings.Replace(coordinationV2Empty, `"version":2`, `"version":3`, 1),
			"missing results": strings.Replace(coordinationV2Empty, `,"coordination_results":{}`, ``, 1),
			"truncated v2":    coordinationV2Empty[:len(coordinationV2Empty)/2],
		}
		for name, raw := range cases {
			t.Run(name, func(t *testing.T) {
				store, path := newJournalTestStore(t)
				writeJournalRaw(t, path, raw)
				if _, err := store.Load(); err == nil {
					t.Fatal("invalid v2 journal was accepted")
				}
				next := testEmptyJournal()
				next.Revision = 1
				if err := store.Save(0, next); err == nil {
					t.Fatal("save overwrote an unsupported journal")
				}
				if got := string(readJournalRaw(t, path)); got != raw {
					t.Fatal("paused bytes changed")
				}
			})
		}
	})
}
