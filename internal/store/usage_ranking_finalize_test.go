package store

import (
	"fmt"
	"slices"
	"testing"
)

// TestUsageRankingFinalizeKeepsUnknownGroups pins both ranking implementations:
// only a numeric overflow makes a dimension unavailable. An unknown token value
// keeps its key, sorts after every numeric value and stays in top/Other, while
// the typed missing-identity row remains last.
func TestUsageRankingFinalizeKeepsUnknownGroups(t *testing.T) {
	parent := usageParentForTest("completed", 1000, 2000)
	legacyUnit := func(key string, tokens *int64) usageUnit {
		unit := usageUnitForTest(boolPtr(true), "completed", completeUsage(tokens, ptrI(0), ptrI(0), "complete"))
		unit.View.Provider = usageStringPtr(key)
		return unit
	}
	legacy := func() *usageDimension {
		d := newUsageDimension("tokens")
		for i := 0; i < 21; i++ {
			unit := legacyUnit(fmt.Sprintf("key-%02d", i), ptrI(int64(100-i)))
			if err := d.addParent(parent, []usageUnit{unit}, []usageUnit{unit}, usageProviderIdentity); err != nil {
				t.Fatal(err)
			}
		}
		unknownTokens := legacyUnit("unknown-tokens", nil)
		if err := d.addParent(parent, []usageUnit{unknownTokens}, []usageUnit{unknownTokens}, usageProviderIdentity); err != nil {
			t.Fatal(err)
		}
		missing := legacyUnit("", nil)
		missing.View.Provider = nil
		if err := d.addParent(parent, []usageUnit{missing}, []usageUnit{missing}, usageProviderIdentity); err != nil {
			t.Fatal(err)
		}
		return d
	}
	weightedFact := func(tokens *int64) usageUnitFact {
		fact := usageUnitFact{DispatchCandidates: 1, DispatchConfirmed: 1, PerformanceCandidate: 1, KnownTokensUnknown: 1}
		if tokens == nil {
			fact.Input = usageTokenFact{Candidate: 1, Unknown: 1}
			fact.Output = usageTokenFact{Candidate: 1, Unknown: 1}
		} else {
			fact.Input = usageTokenFact{Sum: *tokens, Known: 1, Candidate: 1}
			fact.Output = usageTokenFact{Candidate: 1, Unknown: 1}
		}
		return fact
	}
	weighted := func() *usageWeightedDimension {
		d := newUsageWeightedDimension("tokens")
		add := func(key string, fact usageUnitFact) {
			acc, err := d.group(key)
			if err != nil {
				t.Fatal(err)
			}
			if err := acc.addGroup(usageParentFact{Logical: 1, Completed: 1}, []usageUnitFact{fact}, 1); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 21; i++ {
			add(fmt.Sprintf("key-%02d", i), weightedFact(ptrI(int64(100-i))))
		}
		add("unknown-tokens", weightedFact(nil))
		if d.unknown == nil {
			d.unknown = &usageWeightedAccumulator{}
		}
		if err := d.unknown.addGroup(usageParentFact{Logical: 1, Completed: 1}, []usageUnitFact{weightedFact(nil)}, 1); err != nil {
			t.Fatal(err)
		}
		return d
	}
	check := func(t *testing.T, keys, top []string, other bool, ranking UsageRanking) {
		t.Helper()
		if len(keys) != 22 || !slices.Contains(keys, "unknown-tokens") || keys[len(keys)-1] != "unknown-tokens" {
			t.Fatalf("keys = %v, want 21 numeric keys then the unknown-token key", keys)
		}
		if len(top) != 20 || !other {
			t.Fatalf("top/other = %d/%v, want 20/true", len(top), other)
		}
		if len(ranking.Items) != 22 {
			t.Fatalf("ranking items = %d, want 20 keys + Other + Unknown", len(ranking.Items))
		}
		if ranking.Items[20].Selector.Mode != "other" || ranking.Items[21].Selector.Mode != "unknown" {
			t.Fatalf("ranking tail = %+v, want Other then Unknown", ranking.Items[20:])
		}
	}
	overflowLegacy := func() *usageDimension {
		d := newUsageDimension("tokens")
		for i := 0; i < 2; i++ {
			unit := legacyUnit("overflow", ptrI(maxUsageSafeInteger))
			if err := d.addParent(parent, []usageUnit{unit}, []usageUnit{unit}, usageProviderIdentity); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	overflowWeighted := func() *usageWeightedDimension {
		d := newUsageWeightedDimension("tokens")
		acc, err := d.group("overflow")
		if err != nil {
			t.Fatal(err)
		}
		fact := weightedFact(ptrI(1))
		fact.Input.Overflow = true
		if err := acc.addGroup(usageParentFact{Logical: 1, Completed: 1}, []usageUnitFact{fact}, 1); err != nil {
			t.Fatal(err)
		}
		return d
	}

	t.Run("legacy", func(t *testing.T) {
		d := legacy()
		result := d.finalize()
		if result.unavailable {
			t.Fatal("unknown tokens made the dimension unavailable")
		}
		check(t, result.keys, result.top, result.otherNeeded, usageDimensionRanking(d, result, nil))

		d = overflowLegacy()
		result = d.finalize()
		if !result.unavailable || len(result.keys) != 0 || len(result.top) != 0 {
			t.Fatalf("overflow result = %+v, want an unavailable dimension", result)
		}
		if ranking := usageDimensionRanking(d, result, nil); ranking.Availability != usageNumericUnavailable || len(ranking.Items) != 0 {
			t.Fatalf("overflow ranking = %+v", ranking)
		}
	})

	t.Run("weighted", func(t *testing.T) {
		d := weighted()
		result := d.finalize()
		if result.unavailable {
			t.Fatal("unknown tokens made the dimension unavailable")
		}
		check(t, result.keys, result.top, result.otherNeeded, usageWeightedDimensionRanking(d, result, nil))

		d = overflowWeighted()
		result = d.finalize()
		if !result.unavailable || len(result.keys) != 0 || len(result.top) != 0 {
			t.Fatalf("overflow result = %+v, want an unavailable dimension", result)
		}
		if ranking := usageWeightedDimensionRanking(d, result, nil); ranking.Availability != usageNumericUnavailable || len(ranking.Items) != 0 {
			t.Fatalf("overflow ranking = %+v", ranking)
		}
	})
}
