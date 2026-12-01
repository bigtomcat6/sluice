package capacity

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

func selectionLeafForTest(key, provider, model string) SelectNode {
	return SelectNode{Key: key, Kind: "leaf", Want: &Want{Provider: provider, Model: model}}
}

func selectionGroupForTest(key, kind string, children ...SelectNode) SelectNode {
	return SelectNode{Key: key, Kind: kind, Children: children}
}

// seedSelectionTicketsForTest creates pending tickets that hold real occupancy
// without promising a particular dispatch order.
func seedSelectionTicketsForTest(t *testing.T, e *Engine, provider, model string, count int) []*Ticket {
	t.Helper()
	tickets := make([]*Ticket, 0, count)
	for i := 0; i < count; i++ {
		tickets = append(tickets, mustAcquire(t, e, Holder{
			Session: fmt.Sprintf("seed|%s|%s|%d", provider, model, i),
			Route:   "seed",
		}, Want{Provider: provider, Model: model}))
	}
	t.Cleanup(func() {
		for _, ticket := range tickets {
			ticket.Finish(Finish{})
		}
	})
	return tickets
}

func assertSelectionForTest(t *testing.T, label string, got Selection, provider, model string, path []string, decisions []SelectDecision) {
	t.Helper()
	if got.Want.Provider != provider || got.Want.Model != model {
		t.Fatalf("%s Want = %+v, want %s/%s", label, got.Want, provider, model)
	}
	if !slices.Equal(got.Path, path) {
		t.Fatalf("%s Path = %v, want %v", label, got.Path, path)
	}
	if !slices.Equal(got.Decisions, decisions) {
		t.Fatalf("%s Decisions = %+v, want %+v", label, got.Decisions, decisions)
	}
}

func mustSelectFullForTest(t *testing.T, err error, wantRetry bool) *Full {
	t.Helper()
	if err == nil {
		t.Fatal("selection succeeded, want capacity full")
	}
	var full *Full
	if !errors.As(err, &full) {
		t.Fatalf("selection error = %T %v, want *Full", err, err)
	}
	if full.Error() != "provider_capacity_full" {
		t.Fatalf("Full error text = %q, want provider_capacity_full", full.Error())
	}
	if wantRetry && full.RetryAt == nil {
		t.Fatal("rate-full selection has nil RetryAt")
	}
	if !wantRetry && full.RetryAt != nil {
		t.Fatalf("concurrency-full selection RetryAt = %v, want nil", *full.RetryAt)
	}
	return full
}

func mustSelectInputErrorForTest(t *testing.T, label string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: selection succeeded, want a local input error", label)
	}
	var full *Full
	if errors.As(err, &full) {
		t.Fatalf("%s: input error = %T %v, want not capacity full", label, err, err)
	}
}

// TestAllocationBalancedScores pins §5.3's numeric examples and the local
// comparison-mode fallback, including exact ratio tie order and full reasons.
func TestAllocationBalancedScores(t *testing.T) {
	t.Run("provider ratios choose the lower fraction", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{
			{Provider: "a"}: {Concurrency: 2},
			{Provider: "b"}: {Concurrency: 10},
		})
		seedSelectionTicketsForTest(t, e, "a", "", 1)
		seedSelectionTicketsForTest(t, e, "b", "", 3)
		root := selectionGroupForTest("root", "balanced",
			selectionLeafForTest("a", "a", ""),
			selectionLeafForTest("b", "b", ""))

		selection, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
		if err != nil {
			t.Fatalf("SelectAcquire: %v", err)
		}
		if ticket == nil {
			t.Fatal("SelectAcquire returned no ticket")
		}
		assertSelectionForTest(t, "selection", selection, "b", "", []string{"root", "b"},
			[]SelectDecision{{NodeKey: "root", MemberKey: "b", Comparison: "ratio"}})
		if ticket.provider != "b" || ticket.model != "" {
			t.Fatalf("ticket target = %s/%s, want b/", ticket.provider, ticket.model)
		}
		if pending, inflight, _ := allocationCountsForTest(t, e, ScopeKey{Provider: "b"}); pending != 4 || inflight != 0 {
			t.Fatalf("b after balanced pick = pending %d inflight %d, want 4/0", pending, inflight)
		}
		ticket.Finish(Finish{})
	})

	t.Run("tighter provider or model fraction wins", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{
			{Provider: "a"}:              {Concurrency: 10},
			{Provider: "a", Model: "ma"}: {Concurrency: 2},
			{Provider: "b"}:              {Concurrency: 5},
		})
		seedSelectionTicketsForTest(t, e, "a", "ma", 1)
		seedSelectionTicketsForTest(t, e, "a", "other", 2)
		seedSelectionTicketsForTest(t, e, "b", "", 2)
		root := selectionGroupForTest("root", "balanced",
			selectionLeafForTest("a", "a", "ma"),
			selectionLeafForTest("b", "b", ""))

		selection, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
		if err != nil {
			t.Fatalf("SelectAcquire: %v", err)
		}
		if ticket == nil {
			t.Fatal("SelectAcquire returned no ticket")
		}
		assertSelectionForTest(t, "selection", selection, "b", "", []string{"root", "b"},
			[]SelectDecision{{NodeKey: "root", MemberKey: "b", Comparison: "ratio"}})
		ticket.Finish(Finish{})
	})

	t.Run("a single model denominator is enough for a ratio", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{
			{Provider: "a", Model: "ma"}: {Concurrency: 2},
			{Provider: "b", Model: "mb"}: {Concurrency: 10},
		})
		seedSelectionTicketsForTest(t, e, "a", "ma", 1)
		seedSelectionTicketsForTest(t, e, "b", "mb", 3)
		root := selectionGroupForTest("root", "balanced",
			selectionLeafForTest("a", "a", "ma"),
			selectionLeafForTest("b", "b", "mb"))

		selection, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
		if err != nil {
			t.Fatalf("SelectAcquire: %v", err)
		}
		if ticket == nil {
			t.Fatal("SelectAcquire returned no ticket")
		}
		assertSelectionForTest(t, "selection", selection, "b", "mb", []string{"root", "b"},
			[]SelectDecision{{NodeKey: "root", MemberKey: "b", Comparison: "ratio"}})
		ticket.Finish(Finish{})
	})

	t.Run("rate-only entries compare by count", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{
			{Provider: "a"}: {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 100}}},
			{Provider: "b"}: {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 100}}},
		})
		seedSelectionTicketsForTest(t, e, "a", "", 1)
		seedSelectionTicketsForTest(t, e, "b", "", 3)
		root := selectionGroupForTest("root", "balanced",
			selectionLeafForTest("a", "a", ""),
			selectionLeafForTest("b", "b", ""))

		selection, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
		if err != nil {
			t.Fatalf("SelectAcquire: %v", err)
		}
		if ticket == nil {
			t.Fatal("SelectAcquire returned no ticket")
		}
		assertSelectionForTest(t, "selection", selection, "a", "", []string{"root", "a"},
			[]SelectDecision{{NodeKey: "root", MemberKey: "a", Comparison: "count"}})
		ticket.Finish(Finish{})
	})

	t.Run("unlimited entries compare by count", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		seedSelectionTicketsForTest(t, e, "a", "", 1)
		seedSelectionTicketsForTest(t, e, "b", "", 3)
		root := selectionGroupForTest("root", "balanced",
			selectionLeafForTest("a", "a", ""),
			selectionLeafForTest("b", "b", ""))

		selection, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
		if err != nil {
			t.Fatalf("SelectAcquire: %v", err)
		}
		if ticket == nil {
			t.Fatal("SelectAcquire returned no ticket")
		}
		assertSelectionForTest(t, "selection", selection, "a", "", []string{"root", "a"},
			[]SelectDecision{{NodeKey: "root", MemberKey: "a", Comparison: "count"}})
		ticket.Finish(Finish{})
	})

	t.Run("exact tie keeps declaration order", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{
			{Provider: "a"}: {Concurrency: 2},
			{Provider: "b"}: {Concurrency: 4},
		})
		seedSelectionTicketsForTest(t, e, "a", "", 1)
		seedSelectionTicketsForTest(t, e, "b", "", 2)
		root := selectionGroupForTest("root", "balanced",
			selectionLeafForTest("a", "a", ""),
			selectionLeafForTest("b", "b", ""))

		selection, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
		if err != nil {
			t.Fatalf("SelectAcquire: %v", err)
		}
		if ticket == nil {
			t.Fatal("SelectAcquire returned no ticket")
		}
		assertSelectionForTest(t, "selection", selection, "a", "", []string{"root", "a"},
			[]SelectDecision{{NodeKey: "root", MemberKey: "a", Comparison: "ratio"}})
		ticket.Finish(Finish{})
	})

	t.Run("a full entry stays out of the comparison set", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{{Provider: "a"}: {Concurrency: 1}})
		seedSelectionTicketsForTest(t, e, "a", "", 1)
		seedSelectionTicketsForTest(t, e, "c", "", 3)
		root := selectionGroupForTest("root", "balanced",
			selectionLeafForTest("a", "a", ""),
			selectionLeafForTest("c", "c", ""))

		selection, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
		if err != nil {
			t.Fatalf("SelectAcquire: %v", err)
		}
		if ticket == nil {
			t.Fatal("SelectAcquire returned no ticket")
		}
		assertSelectionForTest(t, "selection", selection, "c", "", []string{"root", "c"},
			[]SelectDecision{{NodeKey: "root", MemberKey: "c", Comparison: "count"}})
		if pending, _, _ := allocationCountsForTest(t, e, ScopeKey{Provider: "a"}); pending != 1 {
			t.Fatalf("full branch pending = %d, want the seed only", pending)
		}
		ticket.Finish(Finish{})
	})

	t.Run("all concurrency full returns the existing full shape", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{
			{Provider: "a"}: {Concurrency: 1},
			{Provider: "b"}: {Concurrency: 1},
		})
		seedSelectionTicketsForTest(t, e, "a", "", 1)
		seedSelectionTicketsForTest(t, e, "b", "", 1)
		root := selectionGroupForTest("root", "balanced",
			selectionLeafForTest("a", "a", ""),
			selectionLeafForTest("b", "b", ""))

		selection, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
		mustSelectFullForTest(t, err, false)
		if ticket != nil {
			t.Fatalf("full selection returned ticket %+v", ticket)
		}
		if selection.Want.Provider != "" || len(selection.Path) != 0 || len(selection.Decisions) != 0 {
			t.Fatalf("full selection = %+v, want no chosen path", selection)
		}

		reference, inspection, err := e.InspectSelect(Holder{Session: "observe", Route: "route"}, root)
		mustSelectFullForTest(t, err, false)
		if reference.Want.Provider != "" || len(reference.Path) != 0 || len(reference.Decisions) != 0 {
			t.Fatalf("full reference = %+v, want no chosen path", reference)
		}
		if !reference.AsOf.Equal(engineT0) || !inspection.AsOf.Equal(reference.AsOf) {
			t.Fatalf("full reference AsOf = %v, inspection AsOf = %v, want %v",
				reference.AsOf, inspection.AsOf, engineT0)
		}
		if len(inspection.Entries) != 2 || inspection.Entries[0].Full == nil || inspection.Entries[1].Full == nil {
			t.Fatalf("full inspection = %+v, want both entries full", inspection)
		}
	})

	t.Run("all rate full preserves the retry instant", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{
			{Provider: "a"}: {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}},
			{Provider: "b"}: {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}},
		})
		seedSelectionTicketsForTest(t, e, "a", "", 1)
		seedSelectionTicketsForTest(t, e, "b", "", 1)
		root := selectionGroupForTest("root", "balanced",
			selectionLeafForTest("a", "a", ""),
			selectionLeafForTest("b", "b", ""))

		_, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
		full := mustSelectFullForTest(t, err, true)
		if ticket != nil {
			t.Fatal("rate-full selection returned a ticket")
		}
		if !full.RetryAt.After(engineT0) {
			t.Fatalf("rate-full RetryAt = %v, want after %v", *full.RetryAt, engineT0)
		}

		reference, inspection, err := e.InspectSelect(Holder{Session: "observe", Route: "route"}, root)
		referenceFull := mustSelectFullForTest(t, err, true)
		if !referenceFull.RetryAt.Equal(*full.RetryAt) {
			t.Fatalf("reference RetryAt = %v, grant RetryAt = %v", *referenceFull.RetryAt, *full.RetryAt)
		}
		if reference.Want.Provider != "" || len(reference.Path) != 0 || len(reference.Decisions) != 0 {
			t.Fatalf("rate-full reference = %+v, want no chosen path", reference)
		}
		if !reference.AsOf.Equal(engineT0) || !inspection.AsOf.Equal(reference.AsOf) {
			t.Fatalf("rate-full reference AsOf = %v, inspection AsOf = %v, want %v",
				reference.AsOf, inspection.AsOf, engineT0)
		}
		if len(inspection.Entries) != 2 || inspection.Entries[0].Full == nil || inspection.Entries[1].Full == nil {
			t.Fatalf("rate-full inspection = %+v, want both entries full", inspection)
		}
		for i := range inspection.Entries {
			retry := inspection.Entries[i].Full.RetryAt
			if retry == nil || !retry.Equal(*full.RetryAt) {
				t.Fatalf("rate-full entry %d RetryAt = %v, want %v", i, retry, *full.RetryAt)
			}
		}
	})

	t.Run("invalid tree shapes are local input errors", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		children := []SelectNode{selectionLeafForTest("a", "a", ""), selectionLeafForTest("b", "b", "")}
		cases := []struct {
			name string
			root SelectNode
		}{
			{"empty balanced", SelectNode{Key: "root", Kind: "balanced"}},
			{"empty sequential", SelectNode{Key: "root", Kind: "sequential"}},
			{"empty first", SelectNode{Key: "root", Kind: "first"}},
			{"bound without child", SelectNode{Key: "root", Kind: "bound"}},
			{"bound with two children", SelectNode{Key: "root", Kind: "bound", Children: children}},
			{"unknown kind", SelectNode{Key: "root", Kind: "mystery", Children: children}},
			{"leaf without want", SelectNode{Key: "leaf", Kind: "leaf"}},
			{"leaf without provider", SelectNode{Key: "leaf", Kind: "leaf", Want: &Want{Model: "m"}}},
			{"leaf with child", SelectNode{Key: "leaf", Kind: "leaf", Want: &Want{Provider: "a"}, Children: children[:1]}},
			{"group with want", SelectNode{Key: "root", Kind: "balanced", Want: &Want{Provider: "a"}, Children: children}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				selection, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, tc.root)
				mustSelectInputErrorForTest(t, "SelectAcquire", err)
				if ticket != nil {
					t.Fatalf("input error returned ticket %+v", ticket)
				}
				if selection.Want.Provider != "" || len(selection.Path) != 0 {
					t.Fatalf("input error selection = %+v", selection)
				}
				_, inspection, err := e.InspectSelect(Holder{Session: "observe", Route: "route"}, tc.root)
				mustSelectInputErrorForTest(t, "InspectSelect", err)
				if len(inspection.Entries) != 0 {
					t.Fatalf("input error inspection entries = %d, want none", len(inspection.Entries))
				}
			})
		}
	})
}

// TestAllocationLocalCountFallback pins that only a node containing a sendable
// no-concurrency entry falls back to count, and the choice does not propagate
// to its parent.
func TestAllocationLocalCountFallback(t *testing.T) {
	e := newTestEngine(newFakeClock(engineT0))
	e.Publish(Config{
		{Provider: "a"}: {Concurrency: 20},
		{Provider: "b"}: {Concurrency: 1},
	})
	seedSelectionTicketsForTest(t, e, "a", "", 1)
	seedSelectionTicketsForTest(t, e, "c", "", 2)
	seedSelectionTicketsForTest(t, e, "b", "", 1)

	inner := selectionGroupForTest("inner", "balanced",
		selectionLeafForTest("a", "a", ""),
		selectionLeafForTest("c", "c", ""))
	root := selectionGroupForTest("root", "balanced",
		inner,
		selectionLeafForTest("b", "b", ""))

	selection, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
	if err != nil {
		t.Fatalf("SelectAcquire: %v", err)
	}
	if ticket == nil {
		t.Fatal("SelectAcquire returned no ticket")
	}
	// Inner has an unlimited member, so it compares counts (a=1, c=2) and
	// chooses a. The parent's current entries both have concurrency, so it
	// stays in ratio mode rather than inheriting inner's count fallback.
	assertSelectionForTest(t, "selection", selection, "a", "", []string{"root", "inner", "a"},
		[]SelectDecision{
			{NodeKey: "root", MemberKey: "inner", Comparison: "ratio"},
			{NodeKey: "inner", MemberKey: "a", Comparison: "count"},
		})
	ticket.Finish(Finish{})

	reference, inspection, err := e.InspectSelect(Holder{Session: "observe", Route: "route"}, root)
	if err != nil {
		t.Fatalf("InspectSelect: %v", err)
	}
	assertSelectionForTest(t, "reference", reference, "a", "", []string{"root", "inner", "a"},
		[]SelectDecision{
			{NodeKey: "root", MemberKey: "inner", Comparison: "ratio"},
			{NodeKey: "inner", MemberKey: "a", Comparison: "count"},
		})
	if len(inspection.Entries) != 3 {
		t.Fatalf("inspection entries = %d, want one for each leaf", len(inspection.Entries))
	}
}

// TestAllocationAtomicTreeSelection pins that concurrent requests cannot split
// a shared provider slot into two tickets, and a losing nested branch keeps its
// original holds and occupancy untouched.
func TestAllocationAtomicTreeSelection(t *testing.T) {
	t.Run("two routes racing for one provider slot grant one ticket", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{{Provider: "p"}: {Concurrency: 1}})
		root := SelectNode{Key: "root", Kind: "bound", Children: []SelectNode{{
			Key:      "entry",
			Kind:     "first",
			Children: []SelectNode{selectionLeafForTest("p", "p", "")},
		}}}

		type selectCall struct {
			selection Selection
			ticket    *Ticket
			err       error
		}
		start := make(chan struct{})
		results := make(chan selectCall, 2)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			holder := Holder{Session: fmt.Sprintf("race-%d", i), Route: fmt.Sprintf("route-%d", i)}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				selection, ticket, err := e.SelectAcquire(holder, root)
				results <- selectCall{selection: selection, ticket: ticket, err: err}
			}()
		}
		close(start)
		wg.Wait()
		close(results)

		var winner *Ticket
		successes, fulls := 0, 0
		for result := range results {
			if result.err != nil {
				mustSelectFullForTest(t, result.err, false)
				fulls++
				continue
			}
			if result.ticket == nil {
				t.Fatal("successful race returned no ticket")
			}
			successes++
			winner = result.ticket
			assertSelectionForTest(t, "winner", result.selection, "p", "", []string{"root", "entry", "p"},
				[]SelectDecision{
					{NodeKey: "root", MemberKey: "entry", Comparison: "bound"},
					{NodeKey: "entry", MemberKey: "p", Comparison: "ordered"},
				})
		}
		if successes != 1 || fulls != 1 {
			t.Fatalf("race outcomes = %d success, %d full, want 1 and 1", successes, fulls)
		}
		if pending, inflight, _ := allocationCountsForTest(t, e, ScopeKey{Provider: "p"}); pending != 1 || inflight != 0 {
			t.Fatalf("p after race = pending %d inflight %d, want 1/0", pending, inflight)
		}
		winner.Finish(Finish{})
		if pending, _, _ := allocationCountsForTest(t, e, ScopeKey{Provider: "p"}); pending != 0 {
			t.Fatalf("p after finish = pending %d, want 0", pending)
		}
	})

	t.Run("a losing nested branch keeps its hold", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{
			{Provider: "a"}: {Concurrency: 2},
			{Provider: "b"}: {Concurrency: 10},
		})
		owner := Holder{Session: "owner", Route: "route"}
		held := mustAcquire(t, e, owner, Want{Provider: "b"})
		held.Dispatched()
		held.Finish(Finish{Hold: &Hold{ExpiresAt: engineT0.Add(time.Minute)}})
		beforeHold, ok := holdForTest(e, owner)
		if !ok {
			t.Fatal("seed hold is missing")
		}

		root := selectionGroupForTest("root", "balanced",
			selectionGroupForTest("a-entry", "bound", selectionLeafForTest("a", "a", "")),
			selectionGroupForTest("b-entry", "first", selectionLeafForTest("b", "b", "")))
		selection, ticket, err := e.SelectAcquire(Holder{Session: "winner", Route: "route"}, root)
		if err != nil {
			t.Fatalf("SelectAcquire: %v", err)
		}
		if ticket == nil {
			t.Fatal("SelectAcquire returned no ticket")
		}
		assertSelectionForTest(t, "selection", selection, "a", "", []string{"root", "a-entry", "a"},
			[]SelectDecision{
				{NodeKey: "root", MemberKey: "a-entry", Comparison: "ratio"},
				{NodeKey: "a-entry", MemberKey: "a", Comparison: "bound"},
			})
		afterHold, ok := holdForTest(e, owner)
		if !ok || afterHold != beforeHold {
			t.Fatalf("losing branch hold changed: before %p after %p (present %t)", beforeHold, afterHold, ok)
		}
		if pending, inflight, holds := allocationCountsForTest(t, e, ScopeKey{Provider: "b"}); pending != 0 || inflight != 0 || holds != 1 {
			t.Fatalf("losing b = pending %d inflight %d holds %d, want 0/0/1", pending, inflight, holds)
		}
		if pending, inflight, _ := allocationCountsForTest(t, e, ScopeKey{Provider: "a"}); pending != 1 || inflight != 0 {
			t.Fatalf("winner a = pending %d inflight %d, want 1/0", pending, inflight)
		}
		ticket.Finish(Finish{})
	})
}

// TestAllocationCurrentEntryNotBackupPool pins that first exposes only its
// current entry, that sequential takes the first sendable member, and that a
// capacity-full member returns its existing reason instead of promoting an
// internal HTTP backup.
func TestAllocationCurrentEntryNotBackupPool(t *testing.T) {
	t.Run("first does not promote its internal backup", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{
			{Provider: "a"}: {Concurrency: 1},
			{Provider: "c"}: {Concurrency: 10},
		})
		seedSelectionTicketsForTest(t, e, "a", "", 1)
		seedSelectionTicketsForTest(t, e, "c", "", 3)
		root := selectionGroupForTest("root", "balanced",
			selectionGroupForTest("entry", "first",
				selectionLeafForTest("a", "a", ""),
				selectionLeafForTest("b", "b", "")),
			selectionLeafForTest("c", "c", ""))

		selection, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
		if err != nil {
			t.Fatalf("SelectAcquire: %v", err)
		}
		if ticket == nil {
			t.Fatal("SelectAcquire returned no ticket")
		}
		// If the idle backup b were promoted, the node would compare a=0, b=0,
		// c=3 and choose the backup. first must stay on its full current entry.
		assertSelectionForTest(t, "selection", selection, "c", "", []string{"root", "c"},
			[]SelectDecision{{NodeKey: "root", MemberKey: "c", Comparison: "ratio"}})
		if !allocationStateGoneForTest(e, ScopeKey{Provider: "b"}) {
			t.Fatal("backup b was observed or granted")
		}
		ticket.Finish(Finish{})
	})

	t.Run("full current entry returns full instead of promoting its backup", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{
			{Provider: "a"}: {Concurrency: 1},
			{Provider: "b"}: {Concurrency: 10},
		})
		seedSelectionTicketsForTest(t, e, "a", "", 1)
		root := selectionGroupForTest("root", "first",
			selectionLeafForTest("a", "a", ""),
			selectionLeafForTest("b", "b", ""))
		holder := Holder{Session: "observe", Route: "route"}

		reference, inspection, err := e.InspectSelect(holder, root)
		mustSelectFullForTest(t, err, false)
		if reference.Want.Provider != "" || len(reference.Path) != 0 || len(reference.Decisions) != 0 {
			t.Fatalf("full first reference = %+v, want no chosen path", reference)
		}
		if !reference.AsOf.Equal(engineT0) || !inspection.AsOf.Equal(reference.AsOf) {
			t.Fatalf("full first AsOf = %v, inspection AsOf = %v, want %v",
				reference.AsOf, inspection.AsOf, engineT0)
		}
		// The ready backend must stay visible to observation without becoming
		// this first node's current entry.
		if len(inspection.Entries) != 2 || inspection.Entries[0].Full == nil || inspection.Entries[1].Full != nil {
			t.Fatalf("full first inspection = %+v, want only the current entry full", inspection)
		}

		selection, ticket, err := e.SelectAcquire(holder, root)
		mustSelectFullForTest(t, err, false)
		if ticket != nil {
			t.Fatalf("full first grant returned ticket %+v", ticket)
		}
		if selection.Want.Provider != "" || len(selection.Path) != 0 || len(selection.Decisions) != 0 {
			t.Fatalf("full first grant = %+v, want no chosen path", selection)
		}
	})

	t.Run("sequential takes the first sendable member, not the least loaded", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{
			{Provider: "a"}: {Concurrency: 10},
			{Provider: "b"}: {Concurrency: 2},
		})
		seedSelectionTicketsForTest(t, e, "a", "", 5)
		root := selectionGroupForTest("root", "sequential",
			selectionLeafForTest("a", "a", ""),
			selectionLeafForTest("b", "b", ""))

		selection, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
		if err != nil {
			t.Fatalf("SelectAcquire: %v", err)
		}
		if ticket == nil {
			t.Fatal("SelectAcquire returned no ticket")
		}
		assertSelectionForTest(t, "selection", selection, "a", "", []string{"root", "a"},
			[]SelectDecision{{NodeKey: "root", MemberKey: "a", Comparison: "ordered"}})
		ticket.Finish(Finish{})
	})

	t.Run("sequential moves after a concurrency full member", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{
			{Provider: "a"}: {Concurrency: 1},
			{Provider: "b"}: {Concurrency: 10},
		})
		seedSelectionTicketsForTest(t, e, "a", "", 1)
		root := selectionGroupForTest("root", "sequential",
			selectionLeafForTest("a", "a", ""),
			selectionLeafForTest("b", "b", ""))

		selection, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
		if err != nil {
			t.Fatalf("SelectAcquire: %v", err)
		}
		if ticket == nil {
			t.Fatal("SelectAcquire returned no ticket")
		}
		assertSelectionForTest(t, "selection", selection, "b", "", []string{"root", "b"},
			[]SelectDecision{{NodeKey: "root", MemberKey: "b", Comparison: "ordered"}})
		ticket.Finish(Finish{})
	})

	t.Run("sequential moves after a rate full member", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{
			{Provider: "a"}: {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}},
		})
		seedSelectionTicketsForTest(t, e, "a", "", 1)
		root := selectionGroupForTest("root", "sequential",
			selectionLeafForTest("a", "a", ""),
			selectionLeafForTest("b", "b", ""))

		selection, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
		if err != nil {
			t.Fatalf("SelectAcquire: %v", err)
		}
		if ticket == nil {
			t.Fatal("SelectAcquire returned no ticket")
		}
		assertSelectionForTest(t, "selection", selection, "b", "", []string{"root", "b"},
			[]SelectDecision{{NodeKey: "root", MemberKey: "b", Comparison: "ordered"}})
		ticket.Finish(Finish{})
	})

	t.Run("sequential all full returns the first member's reason", func(t *testing.T) {
		e := newTestEngine(newFakeClock(engineT0))
		e.Publish(Config{
			{Provider: "a"}: {Concurrency: 1},
			{Provider: "b"}: {Concurrency: 1},
		})
		seedSelectionTicketsForTest(t, e, "a", "", 1)
		seedSelectionTicketsForTest(t, e, "b", "", 1)
		root := selectionGroupForTest("root", "sequential",
			selectionLeafForTest("a", "a", ""),
			selectionLeafForTest("b", "b", ""))

		_, ticket, err := e.SelectAcquire(Holder{Session: "pick", Route: "route"}, root)
		full := mustSelectFullForTest(t, err, false)
		if ticket != nil {
			t.Fatal("full sequential selection returned a ticket")
		}
		if full.RetryAt != nil {
			t.Fatalf("first-member concurrency full RetryAt = %v, want nil", *full.RetryAt)
		}
	})
}

// TestAllocationInspectSelectMatchesGrant pins that the read-only reference and
// the real grant share one pure selector and one ledger instant, and that the
// reference changes no hold, ticket, rate, queue or clock state.
func TestAllocationInspectSelectMatchesGrant(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(Config{
		{Provider: "a"}: {Concurrency: 2},
		{Provider: "b"}: {Concurrency: 10},
	})
	seedSelectionTicketsForTest(t, e, "a", "", 1)
	seedSelectionTicketsForTest(t, e, "b", "", 3)
	root := selectionGroupForTest("root", "balanced",
		selectionLeafForTest("a", "a", ""),
		selectionLeafForTest("b", "b", ""))
	holder := Holder{Session: "observer", Route: "route"}

	before := inspectEngineStateForTest(e, clock)
	reference, inspection, err := e.InspectSelect(holder, root)
	if err != nil {
		t.Fatalf("InspectSelect: %v", err)
	}
	if !inspection.AsOf.Equal(engineT0) {
		t.Fatalf("inspection AsOf = %v, want %v", inspection.AsOf, engineT0)
	}
	if len(inspection.Entries) != 2 {
		t.Fatalf("inspection entries = %d, want 2", len(inspection.Entries))
	}
	first := inspectEntryForTest(t, inspection, 0)
	if !first.Known || first.Full != nil {
		t.Fatalf("a entry = %+v, want known and not full", first)
	}
	inspectScopeLoadForTest(t, "a provider", first.Provider, ptr(int64(2)), 0, 1, 0, 0, 0, 1)
	second := inspectEntryForTest(t, inspection, 1)
	if !second.Known || second.Full != nil {
		t.Fatalf("b entry = %+v, want known and not full", second)
	}
	inspectScopeLoadForTest(t, "b provider", second.Provider, ptr(int64(10)), 0, 3, 0, 0, 0, 3)
	assertSelectionForTest(t, "reference", reference, "b", "", []string{"root", "b"},
		[]SelectDecision{{NodeKey: "root", MemberKey: "b", Comparison: "ratio"}})
	if !reference.AsOf.Equal(inspection.AsOf) {
		t.Fatalf("selection AsOf = %v, inspection AsOf = %v", reference.AsOf, inspection.AsOf)
	}

	after := inspectEngineStateForTest(e, clock)
	if before != after {
		t.Fatalf("InspectSelect changed engine state:\nbefore:\n%s\nafter:\n%s", before, after)
	}

	selection, ticket, err := e.SelectAcquire(holder, root)
	if err != nil {
		t.Fatalf("SelectAcquire: %v", err)
	}
	if ticket == nil {
		t.Fatal("SelectAcquire returned no ticket")
	}
	if !selection.AsOf.Equal(reference.AsOf) {
		t.Fatalf("grant AsOf = %v, reference AsOf = %v", selection.AsOf, reference.AsOf)
	}
	assertSelectionForTest(t, "grant", selection, reference.Want.Provider, reference.Want.Model,
		reference.Path, reference.Decisions)
	if ticket.provider != reference.Want.Provider || ticket.model != reference.Want.Model {
		t.Fatalf("ticket target = %s/%s, reference = %s/%s",
			ticket.provider, ticket.model, reference.Want.Provider, reference.Want.Model)
	}
	if pending, inflight, _ := allocationCountsForTest(t, e, ScopeKey{Provider: "a"}); pending != 1 || inflight != 0 {
		t.Fatalf("a after reference grant = pending %d inflight %d, want 1/0", pending, inflight)
	}
	if pending, inflight, _ := allocationCountsForTest(t, e, ScopeKey{Provider: "b"}); pending != 4 || inflight != 0 {
		t.Fatalf("b after reference grant = pending %d inflight %d, want 4/0", pending, inflight)
	}
	ticket.Finish(Finish{})
}

// TestAllocationInspectSelectQueuePreview pins the consultative boundary: the
// reference sees the ledger at entry, so a rate refill that is due but whose
// timer has not run can make it choose A even though the real grant first
// serves an older waiter and then chooses B. InspectSelect must not pre-grant
// that waiter or touch the queue, notification, timer or ledger.
func TestAllocationInspectSelectQueuePreview(t *testing.T) {
	clock := newFakeClock(engineT0)
	e := newTestEngine(clock)
	e.Publish(Config{
		{Provider: "a"}: {Rates: []Rate{{Unit: UnitRequests, Per: PerSecond, Limit: 1}}},
		{Provider: "b"}: {Concurrency: 4},
	})
	sent := mustAcquire(t, e, Holder{Session: "sent", Route: "route"}, Want{Provider: "a"})
	sent.Dispatched()
	sent.Finish(Finish{})
	seedSelectionTicketsForTest(t, e, "b", "", 1)
	root := selectionGroupForTest("root", "balanced",
		selectionLeafForTest("a", "a", ""),
		selectionLeafForTest("b", "b", ""))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := Holder{Session: "old", Route: "route"}
	oldOut := startWaitAfter(t, e, ctx, WaitSpec{
		Holder: old,
		Wants:  []Want{{Provider: "a"}},
		Hot:    0,
	}, engineT0.Add(60*time.Second))
	if got := clock.timerCount(); got != 1 {
		t.Fatalf("queued waiter armed %d timers, want one refill timer", got)
	}
	refill := clock.lastTimerForTest()
	clock.set(refill.at)

	before := inspectEngineStateForTest(e, clock)
	current := Holder{Session: "current", Route: "route"}
	reference, inspection, err := e.InspectSelect(current, root)
	if err != nil {
		t.Fatalf("InspectSelect: %v", err)
	}
	assertSelectionForTest(t, "reference", reference, "a", "", []string{"root", "a"},
		[]SelectDecision{{NodeKey: "root", MemberKey: "a", Comparison: "count"}})
	if !reference.AsOf.Equal(refill.at) || !inspection.AsOf.Equal(reference.AsOf) {
		t.Fatalf("reference AsOf = %v, inspection AsOf = %v, want %v",
			reference.AsOf, inspection.AsOf, refill.at)
	}
	if len(inspection.Entries) != 2 || inspection.Entries[0].Full != nil || inspection.Entries[1].Full != nil {
		t.Fatalf("inspection = %+v, want both entries sendable at the refill instant", inspection)
	}

	after := inspectEngineStateForTest(e, clock)
	if before != after {
		t.Fatalf("InspectSelect changed engine state:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if clock.lastTimerForTest() != refill || clock.timerCount() != 1 {
		t.Fatal("InspectSelect replaced or fired the queued waiter's refill timer")
	}
	e.mu.Lock()
	if len(e.waiters) != 1 || e.waiters[0].state != waitQueued || len(e.waiters[0].ch) != 0 {
		waiters := append([]*waiter(nil), e.waiters...)
		e.mu.Unlock()
		t.Fatalf("InspectSelect notified or removed the queued waiter: %+v", waiters)
	}
	e.mu.Unlock()

	// The real grant is not the same observation: grantLocked first serves the
	// older waiter its hot A, so the current request then chooses B.
	selection, ticket, err := e.SelectAcquire(current, root)
	if err != nil {
		t.Fatalf("SelectAcquire: %v", err)
	}
	if ticket == nil || ticket.provider != "b" {
		t.Fatalf("current ticket = %+v, want b after the older waiter took a", ticket)
	}
	assertSelectionForTest(t, "grant", selection, "b", "", []string{"root", "b"},
		[]SelectDecision{{NodeKey: "root", MemberKey: "b", Comparison: "ratio"}})

	oldTicket := requireWaitResult(t, receiveWait(t, oldOut), 0)
	if oldTicket.provider != "a" {
		t.Fatalf("older waiter ticket = %s/%s, want its hot a/", oldTicket.provider, oldTicket.model)
	}
	if pendingA, _, _ := allocationCountsForTest(t, e, ScopeKey{Provider: "a"}); pendingA != 1 {
		t.Fatalf("a occupancy after grant = %d, want the older waiter's one ticket", pendingA)
	}
	if pendingB, _, _ := allocationCountsForTest(t, e, ScopeKey{Provider: "b"}); pendingB != 2 {
		t.Fatalf("b occupancy after grant = %d, want the seed plus the current ticket", pendingB)
	}
	if got := queuedWaitersForTest(e); got != 0 {
		t.Fatalf("queued waiters after grant = %d, want 0", got)
	}

	oldTicket.Finish(Finish{})
	ticket.Finish(Finish{})
}
