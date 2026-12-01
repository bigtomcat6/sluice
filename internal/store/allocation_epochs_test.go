package store

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/routepolicy"
)

func allocationRule(endpoint, group, fingerprint string) routepolicy.RuleIdentity {
	return routepolicy.RuleIdentity{EndpointID: endpoint, GroupID: group, Fingerprint: fingerprint}
}

func allocationDiskRevision(label string) string { return testHash("allocation-disk:" + label) }

func allocationFingerprint(label string) string { return testHash("allocation-structure:" + label) }

func allocationRulesFixture() []routepolicy.RuleIdentity {
	return []routepolicy.RuleIdentity{
		allocationRule("deepseek", "alpha", allocationFingerprint("alpha-v1")),
		allocationRule("deepseek", "beta", allocationFingerprint("beta-v1")),
	}
}

func mustStageAllocationRules(t *testing.T, s *Store, p AllocationPublication) {
	t.Helper()
	if err := s.StageAllocationRules(context.Background(), p); err != nil {
		t.Fatalf("stage allocation rules: %v", err)
	}
}

func mustResolveAllocationRules(t *testing.T, s *Store, diskRevision string, rules []routepolicy.RuleIdentity) []AllocationEpoch {
	t.Helper()
	epochs, err := s.ResolveAllocationRules(context.Background(), diskRevision, rules)
	if err != nil {
		t.Fatalf("resolve allocation rules: %v", err)
	}
	return epochs
}

func allocationEpochsByKey(epochs []AllocationEpoch) map[string]AllocationEpoch {
	out := make(map[string]AllocationEpoch, len(epochs))
	for _, epoch := range epochs {
		out[epoch.EndpointID+"\x00"+epoch.GroupID] = epoch
	}
	return out
}

func requireAllocationEpoch(t *testing.T, epochs []AllocationEpoch, endpoint, group string) AllocationEpoch {
	t.Helper()
	byKey := allocationEpochsByKey(epochs)
	epoch, ok := byKey[endpoint+"\x00"+group]
	if !ok {
		t.Fatalf("missing allocation epoch for %s/%s in %v", endpoint, group, epochs)
	}
	return epoch
}

func requireAllocationEpochsEqual(t *testing.T, got, want []AllocationEpoch) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("allocation epochs = %+v, want %+v", got, want)
	}
}

func requireAllocationPublicationSettled(t *testing.T, s *Store, wantActive string) {
	t.Helper()
	var active, base, candidate, rules any
	if err := s.db.QueryRow(`SELECT active_disk_revision,pending_base_disk_revision,pending_candidate_disk_revision,pending_rules_json FROM allocation_publication WHERE singleton=1`).Scan(&active, &base, &candidate, &rules); err != nil {
		t.Fatal(err)
	}
	if active != wantActive || base != nil || candidate != nil || rules != nil {
		t.Fatalf("publication active=%v pending=(%v,%v,%v), want active=%q and no pending journal", active, base, candidate, rules, wantActive)
	}
}

func requireAllocationPublicationPending(t *testing.T, s *Store, wantActive, wantBase, wantCandidate string) {
	t.Helper()
	var active, base, candidate, rules any
	if err := s.db.QueryRow(`SELECT active_disk_revision,pending_base_disk_revision,pending_candidate_disk_revision,pending_rules_json FROM allocation_publication WHERE singleton=1`).Scan(&active, &base, &candidate, &rules); err != nil {
		t.Fatal(err)
	}
	if active != wantActive || base != wantBase || candidate != wantCandidate || rules == nil {
		t.Fatalf("publication active=%v pending=(%v,%v,%v), want active=%q pending=(%q,%q,set)", active, base, candidate, rules, wantActive, wantBase, wantCandidate)
	}
}

func requireAllocationRuleEpochCount(t *testing.T, s *Store, want int) {
	t.Helper()
	if got := countRows(t, s, `SELECT COUNT(*) FROM allocation_rule_epochs`); got != want {
		t.Fatalf("allocation rule epoch rows = %d, want %d", got, want)
	}
}

func requireAllocationEpochRows(t *testing.T, s *Store, want []AllocationEpoch) {
	t.Helper()
	rows, err := s.db.Query(`SELECT endpoint_id,group_id,fingerprint,epoch FROM allocation_rule_epochs ORDER BY endpoint_id,group_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []AllocationEpoch
	for rows.Next() {
		var epoch AllocationEpoch
		if err := rows.Scan(&epoch.EndpointID, &epoch.GroupID, &epoch.Fingerprint, &epoch.Epoch); err != nil {
			t.Fatal(err)
		}
		got = append(got, epoch)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	requireAllocationEpochsEqual(t, got, want)
}

func requireAllocationPublicationCounter(t *testing.T, s *Store, want int64) {
	t.Helper()
	var nextEpoch int64
	if err := s.db.QueryRow(`SELECT next_epoch FROM allocation_publication WHERE singleton=1`).Scan(&nextEpoch); err != nil {
		t.Fatal(err)
	}
	if nextEpoch != want {
		t.Fatalf("next_epoch = %d, want damaged counter preserved at %d", nextEpoch, want)
	}
}

// TestAllocationEpochNeverResurrects proves a committed deletion cannot be
// replayed by reusing the same endpoint/group/fingerprint: the durable counter
// is monotonic across journal activation and restart, while only the current
// set is retained.
func TestAllocationEpochNeverResurrects(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)

	rev1 := allocationDiskRevision("1")
	rev2 := allocationDiskRevision("2")
	rev3 := allocationDiskRevision("3")
	rev4 := allocationDiskRevision("4")
	rev5 := allocationDiskRevision("5")
	alpha := allocationRule("deepseek", "alpha", allocationFingerprint("alpha-v1"))
	beta := allocationRule("deepseek", "beta", allocationFingerprint("beta-v1"))
	both := []routepolicy.RuleIdentity{alpha, beta}

	first := mustResolveAllocationRules(t, s, rev1, both)
	firstAlpha := requireAllocationEpoch(t, first, "deepseek", "alpha")
	firstBeta := requireAllocationEpoch(t, first, "deepseek", "beta")
	if firstAlpha.Epoch < 1 || firstBeta.Epoch < 1 || firstAlpha.Epoch == firstBeta.Epoch {
		t.Fatalf("initial epochs are not distinct positive values: %+v", first)
	}

	// Persist a legal binding carrying the old epoch. A later re-created rule
	// must not validate against this stale evidence.
	in := hotInput(800)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO allocation_bindings(session_hash,endpoint_id,group_id,member_kind,member_id,rule_epoch,revision) VALUES(?,?,?,?,?,?,?)`,
		in.Binding.SessionHash, in.Binding.EndpointID, "alpha", "provider", "a", firstAlpha.Epoch, 1); err != nil {
		t.Fatal(err)
	}

	// Commit the deletion through the real journal; only current rows remain.
	mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: []routepolicy.RuleIdentity{beta}})
	afterDelete := mustResolveAllocationRules(t, s, rev2, []routepolicy.RuleIdentity{beta})
	if len(afterDelete) != 1 || afterDelete[0].GroupID != "beta" || afterDelete[0].Epoch != firstBeta.Epoch {
		t.Fatalf("deletion resolved to %+v, want beta epoch %d only", afterDelete, firstBeta.Epoch)
	}
	requireAllocationRuleEpochCount(t, s, 1)
	requireAllocationPublicationSettled(t, s, rev2)

	// Rebuild with the identical ID and structural hash after the deletion
	// committed: it must receive a fresh epoch, never the old one.
	mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev2, CandidateDiskRevision: rev3, Rules: both})
	rebuilt := mustResolveAllocationRules(t, s, rev3, both)
	rebuiltAlpha := requireAllocationEpoch(t, rebuilt, "deepseek", "alpha")
	rebuiltBeta := requireAllocationEpoch(t, rebuilt, "deepseek", "beta")
	if rebuiltAlpha.Fingerprint != alpha.Fingerprint {
		t.Fatal("rebuilt rule lost its structural fingerprint")
	}
	if rebuiltAlpha.Epoch <= firstAlpha.Epoch {
		t.Fatalf("same id/hash resurrected old epoch: old=%d new=%d", firstAlpha.Epoch, rebuiltAlpha.Epoch)
	}
	if rebuiltBeta.Epoch != firstBeta.Epoch {
		t.Fatalf("unrelated beta epoch changed: old=%d new=%d", firstBeta.Epoch, rebuiltBeta.Epoch)
	}
	var bindingEpoch int64
	if err := s.db.QueryRow(`SELECT rule_epoch FROM allocation_bindings WHERE session_hash=? AND endpoint_id=? AND group_id='alpha'`, in.Binding.SessionHash, in.Binding.EndpointID).Scan(&bindingEpoch); err != nil {
		t.Fatal(err)
	}
	if bindingEpoch != firstAlpha.Epoch || rebuiltAlpha.Epoch <= bindingEpoch {
		t.Fatalf("stale binding epoch %d still current after rebuild epoch %d", bindingEpoch, rebuiltAlpha.Epoch)
	}
	requireAllocationRuleEpochCount(t, s, 2)

	// Restart must preserve the same current evidence and never allocate from
	// an in-memory hash that could replay an old callback.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := openTestStore(t, path)
	persisted := mustResolveAllocationRules(t, restarted, rev3, both)
	requireAllocationEpochsEqual(t, persisted, rebuilt)

	// A second committed delete/rebuild cycle after restart strictly increases
	// the epoch again while leaving the untouched group stable.
	mustStageAllocationRules(t, restarted, AllocationPublication{BaseDiskRevision: rev3, CandidateDiskRevision: rev4, Rules: []routepolicy.RuleIdentity{beta}})
	mustResolveAllocationRules(t, restarted, rev4, []routepolicy.RuleIdentity{beta})
	mustStageAllocationRules(t, restarted, AllocationPublication{BaseDiskRevision: rev4, CandidateDiskRevision: rev5, Rules: both})
	final := mustResolveAllocationRules(t, restarted, rev5, both)
	finalAlpha := requireAllocationEpoch(t, final, "deepseek", "alpha")
	finalBeta := requireAllocationEpoch(t, final, "deepseek", "beta")
	if finalAlpha.Epoch <= rebuiltAlpha.Epoch {
		t.Fatalf("post-restart rebuild reused an epoch: before=%d after=%d", rebuiltAlpha.Epoch, finalAlpha.Epoch)
	}
	if finalBeta.Epoch != rebuiltBeta.Epoch {
		t.Fatalf("post-restart unrelated beta epoch changed: before=%d after=%d", rebuiltBeta.Epoch, finalBeta.Epoch)
	}
	requireAllocationRuleEpochCount(t, restarted, 2)
}

// TestAllocationEpochJournalResolution covers the prepared old/new journal:
// the old disk withdraws it, the candidate disk plus exactly matching compiled
// rules activates it atomically, and anything else fails closed without a
// guess. A store with no journal reconciles the strictly compiled disk set.
func TestAllocationEpochJournalResolution(t *testing.T) {
	ctx := context.Background()

	t.Run("base disk withdraws prepared publication", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		rev1, rev2 := allocationDiskRevision("j1-base"), allocationDiskRevision("j1-candidate")
		baseRules := allocationRulesFixture()
		base := mustResolveAllocationRules(t, s, rev1, baseRules)

		candidateRules := []routepolicy.RuleIdentity{
			allocationRule("deepseek", "alpha", allocationFingerprint("alpha-v2")),
			allocationRule("deepseek", "beta", baseRules[1].Fingerprint),
			allocationRule("deepseek", "gamma", allocationFingerprint("gamma-v1")),
		}
		mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: candidateRules})
		requireAllocationPublicationPending(t, s, rev1, rev1, rev2)

		// The actual file still compiles to the base rules.
		withdrawn := mustResolveAllocationRules(t, s, rev1, baseRules)
		requireAllocationEpochsEqual(t, withdrawn, base)
		requireAllocationPublicationSettled(t, s, rev1)
		requireAllocationRuleEpochCount(t, s, len(baseRules))

		// Withdrawal must not consume epochs: the candidate still activates
		// with the original next values on a subsequent real publication.
		mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: candidateRules})
		activated := mustResolveAllocationRules(t, s, rev2, candidateRules)
		if got := requireAllocationEpoch(t, activated, "deepseek", "alpha").Epoch; got <= requireAllocationEpoch(t, base, "deepseek", "alpha").Epoch {
			t.Fatalf("alpha epoch did not advance on material change: %d", got)
		}
	})

	t.Run("candidate disk and matching rules activate atomically", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		rev1, rev2 := allocationDiskRevision("j2-base"), allocationDiskRevision("j2-candidate")
		baseRules := allocationRulesFixture()
		base := mustResolveAllocationRules(t, s, rev1, baseRules)
		candidateRules := []routepolicy.RuleIdentity{
			allocationRule("deepseek", "alpha", allocationFingerprint("alpha-v2")),
			allocationRule("deepseek", "beta", baseRules[1].Fingerprint),
			allocationRule("deepseek", "gamma", allocationFingerprint("gamma-v1")),
		}
		mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: candidateRules})

		got := mustResolveAllocationRules(t, s, rev2, candidateRules)
		gotAlpha := requireAllocationEpoch(t, got, "deepseek", "alpha")
		gotBeta := requireAllocationEpoch(t, got, "deepseek", "beta")
		gotGamma := requireAllocationEpoch(t, got, "deepseek", "gamma")
		if gotAlpha.Epoch <= requireAllocationEpoch(t, base, "deepseek", "alpha").Epoch {
			t.Fatal("materially changed rule did not receive a new epoch")
		}
		if gotBeta.Epoch != requireAllocationEpoch(t, base, "deepseek", "beta").Epoch {
			t.Fatal("unchanged rule lost its epoch during activation")
		}
		if gotGamma.Fingerprint != allocationFingerprint("gamma-v1") || gotGamma.Epoch < 1 {
			t.Fatalf("new rule was not activated: %+v", gotGamma)
		}
		requireAllocationPublicationSettled(t, s, rev2)
		requireAllocationRuleEpochCount(t, s, len(candidateRules))
	})

	t.Run("other disk is rejected while the journal stays prepared", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		rev1, rev2 := allocationDiskRevision("j3-base"), allocationDiskRevision("j3-candidate")
		baseRules := allocationRulesFixture()
		base := mustResolveAllocationRules(t, s, rev1, baseRules)
		candidateRules := []routepolicy.RuleIdentity{
			allocationRule("deepseek", "alpha", allocationFingerprint("alpha-v2")),
			allocationRule("deepseek", "beta", baseRules[1].Fingerprint),
		}
		mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: candidateRules})

		_, err := s.ResolveAllocationRules(ctx, allocationDiskRevision("j3-other"), candidateRules)
		requireCode(t, err, CodeCompletionConflict)
		requireAllocationPublicationPending(t, s, rev1, rev1, rev2)
		current := mustResolveAllocationRules(t, s, rev1, baseRules)
		requireAllocationEpochsEqual(t, current, base)

		// The unchanged journal is still usable once the true candidate is read.
		got := mustResolveAllocationRules(t, s, rev2, candidateRules)
		if requireAllocationEpoch(t, got, "deepseek", "alpha").Epoch <= requireAllocationEpoch(t, base, "deepseek", "alpha").Epoch {
			t.Fatal("recovered journal did not activate the candidate")
		}
		requireAllocationPublicationSettled(t, s, rev2)
	})

	t.Run("candidate disk with different rules is rejected", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		rev1, rev2 := allocationDiskRevision("j4-base"), allocationDiskRevision("j4-candidate")
		baseRules := allocationRulesFixture()
		base := mustResolveAllocationRules(t, s, rev1, baseRules)
		candidateRules := []routepolicy.RuleIdentity{
			allocationRule("deepseek", "alpha", allocationFingerprint("alpha-v2")),
			allocationRule("deepseek", "beta", baseRules[1].Fingerprint),
		}
		mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: candidateRules})

		wrong := []routepolicy.RuleIdentity{
			allocationRule("deepseek", "alpha", allocationFingerprint("alpha-v3")),
			allocationRule("deepseek", "beta", baseRules[1].Fingerprint),
		}
		_, err := s.ResolveAllocationRules(ctx, rev2, wrong)
		requireCode(t, err, CodeCompletionConflict)
		requireAllocationPublicationPending(t, s, rev1, rev1, rev2)
		current := mustResolveAllocationRules(t, s, rev1, baseRules)
		requireAllocationEpochsEqual(t, current, base)

		got := mustResolveAllocationRules(t, s, rev2, candidateRules)
		if requireAllocationEpoch(t, got, "deepseek", "alpha").Epoch <= requireAllocationEpoch(t, base, "deepseek", "alpha").Epoch {
			t.Fatal("correct rules did not activate after rejecting a mismatch")
		}
	})

	t.Run("no journal reconciles the strictly compiled current document", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		rev := allocationDiskRevision("j5-startup")
		rules := allocationRulesFixture()
		first := mustResolveAllocationRules(t, s, rev, rules)
		requireAllocationPublicationSettled(t, s, rev)

		// Startup repeats the same strictly compiled set: no epochs move.
		again := mustResolveAllocationRules(t, s, rev, rules)
		requireAllocationEpochsEqual(t, again, first)
		requireAllocationRuleEpochCount(t, s, len(rules))

		// A legal offline edit changes the document bytes but not the structural
		// identities; the first startup with no journal preserves every epoch.
		offlineRev := allocationDiskRevision("j5-offline")
		offline := mustResolveAllocationRules(t, s, offlineRev, rules)
		requireAllocationEpochsEqual(t, offline, first)
		requireAllocationPublicationSettled(t, s, offlineRev)

		// The same bytes cannot legitimately compile to a different structure;
		// refuse instead of allocating new epochs from an inconsistent read.
		changed := []routepolicy.RuleIdentity{
			allocationRule("deepseek", "alpha", allocationFingerprint("alpha-v9")),
			allocationRule("deepseek", "beta", rules[1].Fingerprint),
		}
		_, err := s.ResolveAllocationRules(ctx, offlineRev, changed)
		requireCode(t, err, CodeCompletionConflict)
		requireAllocationEpochsEqual(t, mustResolveAllocationRules(t, s, offlineRev, rules), first)
	})

	t.Run("first startup without allocation groups is explicit and stable", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		rev := allocationDiskRevision("j6-empty")
		empty := mustResolveAllocationRules(t, s, rev, nil)
		if len(empty) != 0 {
			t.Fatalf("first startup with no allocation rules returned %v", empty)
		}
		requireAllocationPublicationSettled(t, s, rev)
		requireAllocationEpochsEqual(t, mustResolveAllocationRules(t, s, rev, nil), empty)
	})
}

// TestAllocationEpochCosmeticsStable proves a new disk revision alone (rename,
// limits, TTL or an unrelated publication) keeps every epoch. A material
// structure change only advances the affected endpoint/group.
func TestAllocationEpochCosmeticsStable(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rev1, rev2, rev3 := allocationDiskRevision("c1"), allocationDiskRevision("c2"), allocationDiskRevision("c3")
	baseRules := []routepolicy.RuleIdentity{
		allocationRule("deepseek", "alpha", allocationFingerprint("alpha-v1")),
		allocationRule("deepseek", "beta", allocationFingerprint("beta-v1")),
		allocationRule("other-route", "alpha", allocationFingerprint("other-alpha-v1")),
	}
	base := mustResolveAllocationRules(t, s, rev1, baseRules)

	// Same structural identities, different document bytes: cosmetic edits.
	mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: baseRules})
	cosmetic := mustResolveAllocationRules(t, s, rev2, baseRules)
	requireAllocationEpochsEqual(t, cosmetic, base)
	requireAllocationPublicationSettled(t, s, rev2)

	// Materially change only deepseek/beta.
	material := []routepolicy.RuleIdentity{
		baseRules[0],
		allocationRule("deepseek", "beta", allocationFingerprint("beta-v2")),
		baseRules[2],
	}
	mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev2, CandidateDiskRevision: rev3, Rules: material})
	changed := mustResolveAllocationRules(t, s, rev3, material)
	baseBeta := requireAllocationEpoch(t, base, "deepseek", "beta")
	changedBeta := requireAllocationEpoch(t, changed, "deepseek", "beta")
	if changedBeta.Epoch <= baseBeta.Epoch {
		t.Fatalf("materially changed beta epoch did not advance: %d -> %d", baseBeta.Epoch, changedBeta.Epoch)
	}
	for _, key := range [][2]string{{"deepseek", "alpha"}, {"other-route", "alpha"}} {
		before := requireAllocationEpoch(t, base, key[0], key[1])
		after := requireAllocationEpoch(t, changed, key[0], key[1])
		if after.Epoch != before.Epoch || after.Fingerprint != before.Fingerprint {
			t.Fatalf("unrelated %s/%s epoch changed: %+v -> %+v", key[0], key[1], before, after)
		}
	}
}

// oversizedAllocationRules exceeds the journal's 64 KiB pending-rule bound.
func oversizedAllocationRules() []routepolicy.RuleIdentity {
	out := make([]routepolicy.RuleIdentity, 0, 600)
	for i := 0; i < 600; i++ {
		out = append(out, allocationRule(
			fmt.Sprintf("endpoint-%03d", i),
			fmt.Sprintf("group-%03d", i),
			allocationFingerprint(fmt.Sprintf("oversized-%d", i)),
		))
	}
	return out
}

func requireNoPreparedAllocationRules(t *testing.T, s *Store) {
	t.Helper()
	if got := countRows(t, s, `SELECT COUNT(*) FROM allocation_publication WHERE pending_rules_json IS NOT NULL`); got != 0 {
		t.Fatalf("invalid input left %d prepared journals", got)
	}
}

// TestAllocationEpochRejectsInvalidInput keeps malformed or ambiguous input
// out of the journal and refuses a stale base or a repeated stage.
func TestAllocationEpochRejectsInvalidInput(t *testing.T) {
	ctx := context.Background()

	t.Run("stage validation", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		rev1, rev2 := allocationDiskRevision("i1-base"), allocationDiskRevision("i1-candidate")
		rules := allocationRulesFixture()
		mustResolveAllocationRules(t, s, rev1, rules)

		cases := []struct {
			name string
			p    AllocationPublication
		}{
			{"short base", AllocationPublication{BaseDiskRevision: "abc", CandidateDiskRevision: rev2, Rules: rules}},
			{"uppercase base", AllocationPublication{BaseDiskRevision: strings.ToUpper(rev1), CandidateDiskRevision: rev2, Rules: rules}},
			{"nonhex base", AllocationPublication{BaseDiskRevision: strings.Repeat("g", 64), CandidateDiskRevision: rev2, Rules: rules}},
			{"invalid candidate", AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: "not-a-digest", Rules: rules}},
			{"equal revisions", AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev1, Rules: rules}},
			{"invalid endpoint", AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: []routepolicy.RuleIdentity{allocationRule("Bad", "alpha", allocationFingerprint("x"))}}},
			{"invalid group", AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: []routepolicy.RuleIdentity{allocationRule("deepseek", "Bad ID", allocationFingerprint("x"))}}},
			{"short fingerprint", AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: []routepolicy.RuleIdentity{allocationRule("deepseek", "alpha", "abc")}}},
			{"uppercase fingerprint", AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: []routepolicy.RuleIdentity{allocationRule("deepseek", "alpha", strings.ToUpper(allocationFingerprint("x")))}}},
			{"duplicate identity", AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: []routepolicy.RuleIdentity{
				allocationRule("deepseek", "alpha", allocationFingerprint("dup-1")),
				allocationRule("deepseek", "alpha", allocationFingerprint("dup-2")),
			}}},
			{"oversized rules", AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: oversizedAllocationRules()}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				requireCode(t, s.StageAllocationRules(ctx, tc.p), CodeInvalidInput)
				requireNoPreparedAllocationRules(t, s)
			})
		}

		// Without an active disk revision there is no truthful old/new pair.
		fresh := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		requireCode(t, fresh.StageAllocationRules(ctx, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: rules}), CodeCompletionConflict)
		requireNoPreparedAllocationRules(t, fresh)
	})

	t.Run("repeated or stale stage is refused", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		rev1, rev2, rev3, rev4 := allocationDiskRevision("i2-1"), allocationDiskRevision("i2-2"), allocationDiskRevision("i2-3"), allocationDiskRevision("i2-4")
		rules := allocationRulesFixture()
		mustResolveAllocationRules(t, s, rev1, rules)
		mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: rules})

		requireCode(t, s.StageAllocationRules(ctx, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev3, Rules: rules}), CodeCompletionConflict)
		requireAllocationPublicationPending(t, s, rev1, rev1, rev2)

		// Activate the first candidate, then an old base must not stage.
		mustResolveAllocationRules(t, s, rev2, rules)
		requireCode(t, s.StageAllocationRules(ctx, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev4, Rules: rules}), CodeCompletionConflict)
		requireNoPreparedAllocationRules(t, s)
	})

	t.Run("resolve validation", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		rev1 := allocationDiskRevision("i3")
		rules := allocationRulesFixture()
		base := mustResolveAllocationRules(t, s, rev1, rules)

		for _, disk := range []string{"", "abc", strings.ToUpper(rev1), strings.Repeat("z", 64)} {
			_, err := s.ResolveAllocationRules(ctx, disk, rules)
			requireCode(t, err, CodeInvalidInput)
		}
		invalidRules := [][]routepolicy.RuleIdentity{
			{allocationRule("Bad", "alpha", allocationFingerprint("x"))},
			{allocationRule("deepseek", "Bad Group", allocationFingerprint("x"))},
			{allocationRule("deepseek", "alpha", "short")},
			{allocationRule("deepseek", "alpha", allocationFingerprint("x")), allocationRule("deepseek", "alpha", allocationFingerprint("y"))},
			oversizedAllocationRules(),
		}
		for _, invalid := range invalidRules {
			_, err := s.ResolveAllocationRules(ctx, rev1, invalid)
			requireCode(t, err, CodeInvalidInput)
		}
		requireAllocationEpochsEqual(t, mustResolveAllocationRules(t, s, rev1, rules), base)
		requireAllocationPublicationSettled(t, s, rev1)
	})
}

// TestAllocationEpochRecoversPreparedJournal restarts across each journal
// boundary and refuses a structurally corrupt prepared journal rather than
// guessing an outcome.
func TestAllocationEpochRecoversPreparedJournal(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	rev1, rev2, rev3, rev4 := allocationDiskRevision("r1"), allocationDiskRevision("r2"), allocationDiskRevision("r3"), allocationDiskRevision("r4")
	baseRules := allocationRulesFixture()
	base := mustResolveAllocationRules(t, s, rev1, baseRules)
	candidateRules := []routepolicy.RuleIdentity{
		allocationRule("deepseek", "alpha", allocationFingerprint("alpha-v2")),
		allocationRule("deepseek", "beta", baseRules[1].Fingerprint),
		allocationRule("deepseek", "gamma", allocationFingerprint("gamma-v1")),
	}

	mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: candidateRules})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, path)
	withdrawn := mustResolveAllocationRules(t, s, rev1, baseRules)
	requireAllocationEpochsEqual(t, withdrawn, base)
	requireAllocationPublicationSettled(t, s, rev1)

	mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: candidateRules})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, path)
	activated := mustResolveAllocationRules(t, s, rev2, candidateRules)
	if requireAllocationEpoch(t, activated, "deepseek", "alpha").Epoch <= requireAllocationEpoch(t, base, "deepseek", "alpha").Epoch {
		t.Fatal("restarted candidate did not advance the changed epoch")
	}
	requireAllocationPublicationSettled(t, s, rev2)

	// A restart with an unknown disk fails closed and leaves the journal
	// prepared; reading the real candidate then settles it.
	mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev2, CandidateDiskRevision: rev3, Rules: candidateRules})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, path)
	_, err := s.ResolveAllocationRules(ctx, allocationDiskRevision("r-other"), candidateRules)
	requireCode(t, err, CodeCompletionConflict)
	requireAllocationPublicationPending(t, s, rev2, rev2, rev3)
	settled := mustResolveAllocationRules(t, s, rev3, candidateRules)
	requireAllocationEpochsEqual(t, settled, activated)

	// A prepared journal whose stored rules are structurally invalid is a
	// schema recovery error: no activation, no epoch movement.
	mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev3, CandidateDiskRevision: rev4, Rules: candidateRules})
	mustExec(t, s, `UPDATE allocation_publication SET pending_rules_json='[{"EndpointID":"Bad","GroupID":"alpha","Fingerprint":"`+allocationFingerprint("bad")+`"}]' WHERE singleton=1`)
	_, err = s.ResolveAllocationRules(ctx, rev4, candidateRules)
	requireCode(t, err, CodeSchemaMalformed)
	requireAllocationPublicationPending(t, s, rev3, rev3, rev4)
	requireAllocationEpochsEqual(t, mustResolveAllocationRules(t, s, rev3, candidateRules), settled)
}

// TestAllocationEpochSequenceExhaustion proves the next-epoch counter never
// wraps or reuses a value: the final allocatable slot is persisted and the
// following allocation rolls back explicitly.
func TestAllocationEpochSequenceExhaustion(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	rev1, rev2, rev3 := allocationDiskRevision("e1"), allocationDiskRevision("e2"), allocationDiskRevision("e3")
	alpha := allocationRule("deepseek", "alpha", allocationFingerprint("alpha-v1"))
	beta := allocationRule("deepseek", "beta", allocationFingerprint("beta-v1"))
	gamma := allocationRule("deepseek", "gamma", allocationFingerprint("gamma-v1"))
	base := mustResolveAllocationRules(t, s, rev1, []routepolicy.RuleIdentity{alpha})
	if base[0].Epoch != 1 {
		t.Fatalf("first epoch = %d, want 1", base[0].Epoch)
	}

	mustExec(t, s, `UPDATE allocation_publication SET next_epoch=9223372036854775806 WHERE singleton=1`)
	fitted := mustResolveAllocationRules(t, s, rev2, []routepolicy.RuleIdentity{alpha, beta})
	if got := requireAllocationEpoch(t, fitted, "deepseek", "beta").Epoch; got != math.MaxInt64-1 {
		t.Fatalf("last allocatable epoch = %d, want %d", got, int64(math.MaxInt64-1))
	}
	var nextEpoch int64
	if err := s.db.QueryRow(`SELECT next_epoch FROM allocation_publication WHERE singleton=1`).Scan(&nextEpoch); err != nil {
		t.Fatal(err)
	}
	if nextEpoch != math.MaxInt64 {
		t.Fatalf("next_epoch = %d, want exhausted sentinel %d", nextEpoch, int64(math.MaxInt64))
	}

	_, err := s.ResolveAllocationRules(ctx, rev3, []routepolicy.RuleIdentity{alpha, beta, gamma})
	requireCode(t, err, CodeCompletionConflict)
	if got := countRows(t, s, `SELECT COUNT(*) FROM allocation_rule_epochs WHERE group_id='gamma'`); got != 0 {
		t.Fatal("failed allocation left a partial gamma row")
	}
	requireAllocationEpochsEqual(t, mustResolveAllocationRules(t, s, rev2, []routepolicy.RuleIdentity{alpha, beta}), fitted)

	mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev2, CandidateDiskRevision: rev3, Rules: []routepolicy.RuleIdentity{alpha, beta, gamma}})
	_, err = s.ResolveAllocationRules(ctx, rev3, []routepolicy.RuleIdentity{alpha, beta, gamma})
	requireCode(t, err, CodeCompletionConflict)
	requireAllocationPublicationPending(t, s, rev2, rev2, rev3)
	requireAllocationRuleEpochCount(t, s, 2)
	withdrawn := mustResolveAllocationRules(t, s, rev2, []routepolicy.RuleIdentity{alpha, beta})
	requireAllocationEpochsEqual(t, withdrawn, fitted)
	requireAllocationPublicationSettled(t, s, rev2)
}

// TestAllocationEpochCounterCorruptionFailsClosed proves a persisted
// next-epoch counter that no longer leads every current epoch is schema
// corruption. Restart, material changes, pending recovery and staging must
// refuse before writing a new epoch, clearing the journal or publishing a
// revision; otherwise an old epoch could be reissued to a new fingerprint while
// a stale binding still references it.
func TestAllocationEpochCounterCorruptionFailsClosed(t *testing.T) {
	ctx := context.Background()
	corruptCounter := func(t *testing.T, s *Store) {
		t.Helper()
		mustExec(t, s, `UPDATE allocation_publication SET next_epoch=1 WHERE singleton=1`)
	}

	t.Run("restart and material change", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		s := openTestStore(t, path)
		rev1, rev2 := allocationDiskRevision("cc1-1"), allocationDiskRevision("cc1-2")
		rules := []routepolicy.RuleIdentity{allocationRule("deepseek", "alpha", allocationFingerprint("cc1-alpha-v1"))}
		first := mustResolveAllocationRules(t, s, rev1, rules)
		firstAlpha := requireAllocationEpoch(t, first, "deepseek", "alpha")
		if firstAlpha.Epoch != 1 {
			t.Fatalf("first epoch = %d, want 1", firstAlpha.Epoch)
		}

		// Legal evidence carrying the first epoch. Reissuing epoch 1 below
		// would make this binding look current again.
		in := hotInput(901)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO allocation_bindings(session_hash,endpoint_id,group_id,member_kind,member_id,rule_epoch,revision) VALUES(?,?,?,?,?,?,?)`,
			in.Binding.SessionHash, in.Binding.EndpointID, "alpha", "provider", "a", firstAlpha.Epoch, 1); err != nil {
			t.Fatal(err)
		}

		corruptCounter(t, s)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s = openTestStore(t, path)

		// A restart must reject the damaged durable state rather than accept
		// it as settled evidence.
		_, err := s.ResolveAllocationRules(ctx, rev1, rules)
		requireCode(t, err, CodeSchemaMalformed)
		requireAllocationEpochRows(t, s, first)
		requireAllocationPublicationCounter(t, s, 1)
		requireAllocationPublicationSettled(t, s, rev1)

		// A material rule change must not hand the new fingerprint epoch 1.
		changed := []routepolicy.RuleIdentity{allocationRule("deepseek", "alpha", allocationFingerprint("cc1-alpha-v2"))}
		_, err = s.ResolveAllocationRules(ctx, rev2, changed)
		requireCode(t, err, CodeSchemaMalformed)
		requireAllocationEpochRows(t, s, first)
		requireAllocationPublicationCounter(t, s, 1)
		requireAllocationPublicationSettled(t, s, rev1)
		if got := countRows(t, s, `SELECT COUNT(*) FROM allocation_rule_epochs WHERE fingerprint=?`, changed[0].Fingerprint); got != 0 {
			t.Fatalf("damaged counter created %d rows for the new fingerprint", got)
		}
		var bindingEpoch int64
		if err := s.db.QueryRow(`SELECT rule_epoch FROM allocation_bindings WHERE session_hash=? AND endpoint_id=? AND group_id='alpha'`, in.Binding.SessionHash, in.Binding.EndpointID).Scan(&bindingEpoch); err != nil {
			t.Fatal(err)
		}
		if bindingEpoch != firstAlpha.Epoch {
			t.Fatalf("binding epoch = %d, want untouched %d", bindingEpoch, firstAlpha.Epoch)
		}
	})

	t.Run("pending candidate and withdrawal", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		s := openTestStore(t, path)
		rev1, rev2 := allocationDiskRevision("cc2-1"), allocationDiskRevision("cc2-2")
		baseRules := allocationRulesFixture()
		base := mustResolveAllocationRules(t, s, rev1, baseRules)
		candidateRules := []routepolicy.RuleIdentity{
			allocationRule("deepseek", "alpha", allocationFingerprint("cc2-alpha-v2")),
			baseRules[1],
		}
		mustStageAllocationRules(t, s, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: candidateRules})
		corruptCounter(t, s)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s = openTestStore(t, path)

		// Activation would reissue epoch 1 for alpha; refuse and keep the
		// prepared journal for explicit repair.
		_, err := s.ResolveAllocationRules(ctx, rev2, candidateRules)
		requireCode(t, err, CodeSchemaMalformed)
		requireAllocationEpochRows(t, s, base)
		requireAllocationPublicationCounter(t, s, 1)
		requireAllocationPublicationPending(t, s, rev1, rev1, rev2)

		// Withdrawal must not clear the journal under the same corruption.
		_, err = s.ResolveAllocationRules(ctx, rev1, baseRules)
		requireCode(t, err, CodeSchemaMalformed)
		requireAllocationEpochRows(t, s, base)
		requireAllocationPublicationCounter(t, s, 1)
		requireAllocationPublicationPending(t, s, rev1, rev1, rev2)
	})

	t.Run("stage refuses to journal", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		rev1, rev2 := allocationDiskRevision("cc3-1"), allocationDiskRevision("cc3-2")
		rules := allocationRulesFixture()
		base := mustResolveAllocationRules(t, s, rev1, rules)
		corruptCounter(t, s)

		candidateRules := []routepolicy.RuleIdentity{
			allocationRule("deepseek", "alpha", allocationFingerprint("cc3-alpha-v2")),
			rules[1],
		}
		requireCode(t, s.StageAllocationRules(ctx, AllocationPublication{BaseDiskRevision: rev1, CandidateDiskRevision: rev2, Rules: candidateRules}), CodeSchemaMalformed)
		requireAllocationEpochRows(t, s, base)
		requireAllocationPublicationCounter(t, s, 1)
		requireAllocationPublicationSettled(t, s, rev1)
	})
}
