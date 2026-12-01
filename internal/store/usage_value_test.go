package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

// usageValueCutoff aligns a test time to the durable fact bucket boundary so
// both windows split exactly at the same edge archived facts use.
func usageValueCutoff(at int64) time.Time {
	return time.UnixMilli(usageFactBucketStart(at))
}

// usageValueCompat writes one legacy single-dispatch parent with an explicit
// wire model through the normal admission and completion paths.
func usageValueCompat(t *testing.T, s *Store, n int, provider, model, wire string, started int64, dispatch *bool, usage CompletionUsage) {
	t.Helper()
	in := usageStartInput(n, "value-endpoint", provider, model, started)
	in.UpstreamModel = wire
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	c := Completion{
		RequestID: in.RequestID, FinishedAtMS: ptrI(started + 100), Status: "completed", CommitState: "yes",
		DispatchStarted: dispatch, Usage: usage,
	}
	if dispatch != nil && *dispatch {
		c.UpstreamStatus = ptrI(200)
	}
	if err := s.Complete(context.Background(), c); err != nil {
		t.Fatal(err)
	}
}

// usageValueGroup finds exactly one requested identity in a result set.
func usageValueGroup(t *testing.T, groups []UsageValueGroup, provider, model string) UsageValueGroup {
	t.Helper()
	found := false
	var out UsageValueGroup
	for _, g := range groups {
		if g.ProviderID == provider && g.ModelID == model {
			if found {
				t.Fatalf("multiple groups provider=%q model=%q in %+v", provider, model, groups)
			}
			out, found = g, true
		}
	}
	if !found {
		t.Fatalf("missing group provider=%q model=%q in %+v", provider, model, groups)
	}
	return out
}

// usageValueGroups finds every knowledge subgroup for one provider/model.
func usageValueGroups(t *testing.T, groups []UsageValueGroup, provider, model string) []UsageValueGroup {
	t.Helper()
	var out []UsageValueGroup
	for _, g := range groups {
		if g.ProviderID == provider && g.ModelID == model {
			out = append(out, g)
		}
	}
	if len(out) == 0 {
		t.Fatalf("missing groups provider=%q model=%q in %+v", provider, model, groups)
	}
	return out
}

// TestUsageValueGroupsArchiveCurrentBoundary verifies that retained detail and
// archived UTC facts are both folded into the same group totals, that the
// recent window follows the normalized cutoff, and that buckets at or after
// the cutoff are excluded.
func TestUsageValueGroupsArchiveCurrentBoundary(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()

	cutoffMS := usageFactBucketStart(usageFixtureBaseMS + 100*usageFactBucketMS)
	dayMS := int64(24 * time.Hour / time.Millisecond)
	cutoff := time.UnixMilli(cutoffMS)

	// Archive two requests on one model: one outside Last30Days and one inside.
	usageValueCompat(t, s, 9001, "provider-a", "model-archived", "wire-a", cutoffMS-40*dayMS, boolPtr(true),
		usageCompleteUsage(ptrI(30), ptrI(10), ptrI(20), "complete"))
	usageValueCompat(t, s, 9005, "provider-a", "model-archived", "wire-a", cutoffMS-10*dayMS, boolPtr(true),
		usageCompleteUsage(ptrI(4), ptrI(1), ptrI(2), "complete"))
	if _, err := s.RunRetention(ctx, cutoffMS); err != nil {
		t.Fatalf("retention: %v", err)
	}

	// An old retained row already outside Last30Days, plus a recent row inside
	// it, and a row admitted exactly at the cutoff that must be excluded.
	usageValueCompat(t, s, 9002, "provider-a", "model-retained", "wire-a", cutoffMS-40*dayMS-60*60*1000, boolPtr(true),
		usageCompleteUsage(ptrI(20), ptrI(8), ptrI(12), "complete"))
	usageValueCompat(t, s, 9003, "provider-a", "model-retained", "wire-a", cutoffMS-2*60*60*1000, boolPtr(true),
		usageCompleteUsage(ptrI(10), ptrI(4), ptrI(6), "complete"))
	usageValueCompat(t, s, 9004, "provider-a", "model-retained", "wire-a", cutoffMS, boolPtr(true),
		usageCompleteUsage(ptrI(40), ptrI(11), ptrI(12), "complete"))

	groups, err := s.ReadUsageValueGroups(ctx, []string{"provider-a"}, time.UnixMilli(cutoffMS+5*60*1000))
	if err != nil {
		t.Fatalf("read groups: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("groups = %+v", groups)
	}

	archived := usageValueGroup(t, groups, "provider-a", "model-archived")
	if archived.Cumulative.Candidates != 2 || archived.Cumulative.Prompt != 34 ||
		archived.Cumulative.Cached != 11 || archived.Cumulative.Output != 22 || !archived.Cumulative.Known ||
		!archived.Cumulative.Valid || !archived.Cumulative.CachePairValid {
		t.Fatalf("archived cumulative = %+v", archived.Cumulative)
	}
	if archived.Last30Days.Candidates != 1 || archived.Last30Days.Prompt != 4 ||
		archived.Last30Days.Cached != 1 || archived.Last30Days.Output != 2 || !archived.Last30Days.Known {
		t.Fatalf("archived last30 = %+v", archived.Last30Days)
	}

	// The old retained row still carries an exact dispatch wire, but pricing
	// uses the current model mapping, so it shares this model's identity.
	old := usageValueGroup(t, groups, "provider-a", "model-retained")
	if old.Cumulative.Candidates != 2 || old.Cumulative.Prompt != 30 ||
		old.Cumulative.Cached != 12 || old.Cumulative.Output != 18 || !old.Cumulative.Known {
		t.Fatalf("retained cumulative = %+v", old.Cumulative)
	}
	if old.Last30Days.Candidates != 1 || old.Last30Days.Prompt != 10 ||
		old.Last30Days.Cached != 4 || old.Last30Days.Output != 6 || !old.Last30Days.Known {
		t.Fatalf("retained last30 = %+v", old.Last30Days)
	}
	// The cutoff-exact row is absent: total retained prompt would be 70.
	if old.Cumulative.Prompt != 30 {
		t.Fatalf("cutoff-exact request was counted: %+v", old.Cumulative)
	}

	// Empty provider list short-circuits before opening a transaction.
	empty, err := s.ReadUsageValueGroups(ctx, nil, cutoff)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty providers = %+v err=%v", empty, err)
	}
}

// TestUsageValueGroupsAttemptVsParentDedup ensures a failover parent is
// counted through its attempts only, never again as a compatibility unit.
func TestUsageValueGroupsAttemptVsParentDedup(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()

	started := usageFixtureBaseMS + 10*24*60*60*1000
	parent := usageAddAttemptChain(t, s, 2, "value-endpoint", "model-x", started, "used")
	if parent.AttemptCount != 2 {
		t.Fatalf("attempt count = %d", parent.AttemptCount)
	}

	cutoff := usageValueCutoff(started + 30*24*60*60*1000)
	groups, err := s.ReadUsageValueGroups(ctx, []string{"chain-1", "chain-2"}, cutoff)
	if err != nil {
		t.Fatalf("read groups: %v", err)
	}
	// Two distinct providers, each with exactly one dispatched attempt. A
	// parent compatibility unit would add a second candidate on chain-1.
	if len(groups) != 2 {
		t.Fatalf("groups = %+v", groups)
	}
	for _, g := range groups {
		if g.Cumulative.Candidates != 1 || !g.Cumulative.Valid {
			t.Fatalf("provider %s cumulative = %+v", g.ProviderID, g.Cumulative)
		}
	}
	// The first attempt was dispatched but reported no usage: its token
	// candidate is unknown, not zero. The second attempt is complete. If the
	// parent row were also counted, chain-1 would show two candidates.
	unknown := usageValueGroup(t, groups, "chain-1", "model-x")
	if unknown.Cumulative.Prompt != 0 || unknown.Cumulative.Known || unknown.Cumulative.CachePairValid ||
		unknown.Cumulative.PromptKnown != 0 || unknown.Cumulative.OutputKnown != 0 {
		t.Fatalf("failed attempt = %+v", unknown.Cumulative)
	}
	known := usageValueGroup(t, groups, "chain-2", "model-x")
	if known.Cumulative.Prompt != 10 || known.Cumulative.Cached != 2 || known.Cumulative.Output != 5 ||
		!known.Cumulative.Known || !known.Cumulative.CachePairValid ||
		known.Cumulative.PromptKnown != 1 || known.Cumulative.CachedKnown != 1 || known.Cumulative.OutputKnown != 1 {
		t.Fatalf("completed attempt = %+v", known.Cumulative)
	}
}

// TestUsageValueGroupsUnknownCacheVsRealZero distinguishes a missing cached
// token observation from a real zero. A unit with nil CachedTokens makes the
// group's cache pair invalid and the candidate incomplete, while an explicit
// zero cache keeps the pair valid.
func TestUsageValueGroupsUnknownCacheVsRealZero(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()

	base := usageFixtureBaseMS + 5*24*60*60*1000
	usageValueCompat(t, s, 9201, "provider-unknown", "model-u", "wire-u", base, boolPtr(true),
		usageCompleteUsage(ptrI(10), nil, ptrI(5), "complete"))
	usageValueCompat(t, s, 9202, "provider-zero", "model-z", "wire-z", base, boolPtr(true),
		usageCompleteUsage(ptrI(8), ptrI(0), ptrI(4), "complete"))
	// A dispatch that never happened is a real zero, not an unknown probe.
	usageValueCompat(t, s, 9203, "provider-nosend", "model-n", "wire-n", base, boolPtr(false),
		CompletionUsage{})
	cutoff := usageValueCutoff(base + 2*24*60*60*1000)
	groups, err := s.ReadUsageValueGroups(ctx, []string{"provider-unknown", "provider-zero", "provider-nosend"}, cutoff)
	if err != nil {
		t.Fatalf("read groups: %v", err)
	}
	if len(groups) != 3 {
		t.Fatalf("groups = %+v", groups)
	}

	unknown := usageValueGroup(t, groups, "provider-unknown", "model-u")
	if unknown.Cumulative.Candidates != 1 || unknown.Cumulative.Prompt != 10 || unknown.Cumulative.Cached != 0 ||
		unknown.Cumulative.Output != 5 || unknown.Cumulative.Known || unknown.Cumulative.CachePairValid {
		t.Fatalf("unknown cache = %+v", unknown.Cumulative)
	}

	zero := usageValueGroup(t, groups, "provider-zero", "model-z")
	if zero.Cumulative.Candidates != 1 || zero.Cumulative.Prompt != 8 || zero.Cumulative.Cached != 0 ||
		zero.Cumulative.Output != 4 || !zero.Cumulative.Known || !zero.Cumulative.CachePairValid {
		t.Fatalf("real zero cache = %+v", zero.Cumulative)
	}

	noSend := usageValueGroup(t, groups, "provider-nosend", "model-n")
	if noSend.Cumulative.Candidates != 0 || noSend.Cumulative.Prompt != 0 || noSend.Cumulative.Cached != 0 ||
		noSend.Cumulative.Output != 0 || !noSend.Cumulative.Known || !noSend.Cumulative.CachePairValid {
		t.Fatalf("no-send zero = %+v", noSend.Cumulative)
	}
}

// TestUsageValueGroupsCacheExceedsPrompt covers the cache-exceeds-prompt
// ambiguity at the archived-fact boundary. The request table forbids such a
// row, so the case is reachable only when a durable fact already carries an
// inconsistent cached sum; the group must refuse the split rather than price a
// negative uncached input.
func TestUsageValueGroupsCacheExceedsPrompt(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()

	base := usageFactBucketStart(usageFixtureBaseMS)
	usageValueCompat(t, s, 9501, "provider-f", "model-f", "wire-f", base+30*60*1000, boolPtr(true),
		usageCompleteUsage(ptrI(10), ptrI(4), ptrI(5), "complete"))
	if _, err := s.RunRetention(ctx, base+4*usageFactBucketMS+usageDetailRetentionMS); err != nil {
		t.Fatalf("retention: %v", err)
	}
	var raw string
	if err := s.db.QueryRow("SELECT unit_stats FROM usage_utc_units LIMIT 1").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	fact, err := decodeUsageUnitFact(raw)
	if err != nil {
		t.Fatal(err)
	}
	fact.Cached.Sum = 99
	tampered, err := json.Marshal(fact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE usage_utc_units SET unit_stats=?", string(tampered)); err != nil {
		t.Fatal(err)
	}

	groups, err := s.ReadUsageValueGroups(ctx, []string{"provider-f"}, usageValueCutoff(base+8*usageFactBucketMS))
	if err != nil {
		t.Fatalf("read groups: %v", err)
	}
	g := usageValueGroup(t, groups, "provider-f", "model-f")
	// The cached and output sums remain independently known; only the
	// prompt/cached split is invalid and must stay unpriced.
	if g.Cumulative.Candidates != 1 || g.Cumulative.Prompt != 10 || g.Cumulative.Cached != 99 ||
		g.Cumulative.Output != 5 || !g.Cumulative.Known || g.Cumulative.CachePairValid ||
		g.Cumulative.CachedKnown != 1 || g.Cumulative.OutputKnown != 1 {
		t.Fatalf("cache exceeds prompt = %+v", g.Cumulative)
	}
}

// TestUsageValueGroupsCurrentMappingMergesWiresAndCompaction proves that a
// historical dispatch wire never forks the current model identity and that the
// same fact/model remains matched before and after archival compaction.
func TestUsageValueGroupsCurrentMappingMergesWiresAndCompaction(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()

	base := usageFactBucketStart(usageFixtureBaseMS + 12*24*60*60*1000)
	usageValueCompat(t, s, 9401, "provider-e", "model-e", "wire-one", base, boolPtr(true),
		usageCompleteUsage(ptrI(1), ptrI(0), ptrI(1), "complete"))
	usageValueCompat(t, s, 9402, "provider-e", "model-e", "wire-two", base+60*60*1000, boolPtr(true),
		usageCompleteUsage(ptrI(2), ptrI(1), ptrI(1), "complete"))

	cutoff := usageValueCutoff(base + 2*60*60*1000)
	before, err := s.ReadUsageValueGroups(ctx, []string{"provider-e"}, cutoff)
	if err != nil {
		t.Fatalf("read before compaction: %v", err)
	}
	if len(before) != 1 {
		t.Fatalf("before compaction groups = %+v", before)
	}
	want := before[0].Cumulative
	if want.Candidates != 2 || want.Prompt != 3 || want.Cached != 1 || want.Output != 2 ||
		!want.Known || !want.CachePairValid || want.PromptKnown != 2 {
		t.Fatalf("before compaction cumulative = %+v", want)
	}

	if _, err := s.RunRetention(ctx, base+usageDetailRetentionMS+usageFactBucketMS); err != nil {
		t.Fatalf("retention: %v", err)
	}
	after, err := s.ReadUsageValueGroups(ctx, []string{"provider-e"}, cutoff)
	if err != nil {
		t.Fatalf("read after compaction: %v", err)
	}
	if len(after) != 1 {
		t.Fatalf("after compaction groups = %+v", after)
	}
	got := after[0].Cumulative
	if got.Candidates != want.Candidates || got.Prompt != want.Prompt || got.Cached != want.Cached ||
		got.Output != want.Output || got.PromptKnown != want.PromptKnown || got.CachedKnown != want.CachedKnown ||
		got.OutputKnown != want.OutputKnown || got.Known != want.Known ||
		got.CachePairValid != want.CachePairValid || got.Valid != want.Valid {
		t.Fatalf("compaction changed fact/model: before=%+v after=%+v", want, got)
	}
}

// TestUsageValueGroupsMissingUsageKeepsKnownSubgroup proves a dispatched attempt
// with unavailable usage does not wipe a fully known record for the same
// provider/model.
func TestUsageValueGroupsMissingUsageKeepsKnownSubgroup(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()

	base := usageFactBucketStart(usageFixtureBaseMS + 16*24*60*60*1000)
	usageValueCompat(t, s, 9411, "provider-h", "model-h", "wire-h", base, boolPtr(true),
		usageCompleteUsage(ptrI(10), ptrI(2), ptrI(5), "complete"))
	usageValueCompat(t, s, 9412, "provider-h", "model-h", "wire-h", base+60*1000, boolPtr(true),
		CompletionUsage{})

	groups, err := s.ReadUsageValueGroups(ctx, []string{"provider-h"}, usageValueCutoff(base+60*60*1000))
	if err != nil {
		t.Fatalf("read groups: %v", err)
	}
	subgroups := usageValueGroups(t, groups, "provider-h", "model-h")
	if len(subgroups) != 2 {
		t.Fatalf("knowledge subgroups = %+v", subgroups)
	}
	var known UsageValueTokens
	for _, group := range subgroups {
		if group.Cumulative.Known {
			known = group.Cumulative
		}
	}
	if known.Candidates != 1 || known.Prompt != 10 || known.Cached != 2 || known.Output != 5 ||
		known.PromptKnown != 1 || known.CachedKnown != 1 || known.OutputKnown != 1 {
		t.Fatalf("known subgroup lost = %+v (all=%+v)", known, subgroups)
	}
}

// TestUsageValueGroupsArchivedMixedFactsKeepExactTerms checks that an archived
// mixed fact keeps exactly the terms its counters prove. The prompt and output
// sums cover every candidate; the cached term stays unknown and is not inferred
// from a partial aggregate.
func TestUsageValueGroupsArchivedMixedFactsKeepExactTerms(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()

	base := usageFactBucketStart(usageFixtureBaseMS + 20*24*60*60*1000)
	usageValueCompat(t, s, 9421, "provider-i", "model-i", "wire-i", base, boolPtr(true),
		usageCompleteUsage(ptrI(10), ptrI(2), ptrI(5), "complete"))
	usageValueCompat(t, s, 9422, "provider-i", "model-i", "wire-i", base+60*1000, boolPtr(true),
		usageCompleteUsage(ptrI(7), nil, ptrI(3), "complete"))
	if _, err := s.RunRetention(ctx, base+usageDetailRetentionMS+usageFactBucketMS); err != nil {
		t.Fatalf("retention: %v", err)
	}

	groups, err := s.ReadUsageValueGroups(ctx, []string{"provider-i"}, usageValueCutoff(base+2*usageFactBucketMS))
	if err != nil {
		t.Fatalf("read groups: %v", err)
	}
	subgroups := usageValueGroups(t, groups, "provider-i", "model-i")
	if len(subgroups) != 2 {
		t.Fatalf("archived knowledge profiles = %+v", subgroups)
	}
	var full, partial UsageValueTokens
	for _, group := range subgroups {
		if group.Cumulative.CachePairValid {
			full = group.Cumulative
		} else {
			partial = group.Cumulative
		}
	}
	if full.Candidates != 1 || full.Prompt != 10 || full.Cached != 2 || full.Output != 5 ||
		!full.Known || full.PromptKnown != 1 || full.CachedKnown != 1 || full.OutputKnown != 1 {
		t.Fatalf("fully known archive = %+v", full)
	}
	if partial.Candidates != 1 || partial.Prompt != 7 || partial.Cached != 0 || partial.Output != 3 ||
		partial.Known || partial.CachePairValid || !partial.Valid ||
		partial.PromptKnown != 1 || partial.CachedKnown != 0 || partial.OutputKnown != 1 {
		t.Fatalf("partial archive = %+v", partial)
	}
}

// TestUsageValueGroupsArchivedMergedFactKeepsExactTerms covers the same
// archived parent fingerprint merging two candidates into one durable fact.
// Prompt and output counters still cover both candidates, while the cached
// counter covers only one and must remain unknown without inferring a partial
// aggregate cost.
func TestUsageValueGroupsArchivedMergedFactKeepsExactTerms(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()

	base := usageFactBucketStart(usageFixtureBaseMS + 22*24*60*60*1000)
	for _, tc := range []struct {
		n                   int
		prompt, cached, out *int64
	}{
		{9431, ptrI(10), ptrI(2), ptrI(5)},
		{9432, ptrI(7), nil, ptrI(3)},
	} {
		in := usageStartInput(tc.n, "value-endpoint", "provider-j", "model-j", base)
		in.Binding.SessionHash = testHash("usage-merged-session")
		in.UpstreamModel = "wire-j"
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		if err := s.Complete(ctx, Completion{
			RequestID: in.RequestID, FinishedAtMS: ptrI(base + 100), Status: "completed", CommitState: "yes",
			DispatchStarted: boolPtr(true), UpstreamStatus: ptrI(200),
			Usage: usageCompleteUsage(tc.prompt, tc.cached, tc.out, "complete"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.RunRetention(ctx, base+usageDetailRetentionMS+usageFactBucketMS); err != nil {
		t.Fatalf("retention: %v", err)
	}

	groups, err := s.ReadUsageValueGroups(ctx, []string{"provider-j"}, usageValueCutoff(base+2*usageFactBucketMS))
	if err != nil {
		t.Fatalf("read groups: %v", err)
	}
	g := usageValueGroup(t, groups, "provider-j", "model-j")
	got := g.Cumulative
	if got.Candidates != 2 || got.Prompt != 17 || got.Cached != 2 || got.Output != 8 ||
		!got.Valid || got.Known || got.CachePairValid ||
		got.PromptKnown != 2 || got.CachedKnown != 1 || got.OutputKnown != 2 {
		t.Fatalf("merged archived fact = %+v", got)
	}
}

// TestUsageValueGroupsExcludedProvider confirms the reader filters to the
// requested provider set after reading all evidence.
func TestUsageValueGroupsExcludedProvider(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()

	base := usageFixtureBaseMS + 8*24*60*60*1000
	usageValueCompat(t, s, 9301, "provider-c", "model-c", "wire-c", base, boolPtr(true),
		usageCompleteUsage(ptrI(5), ptrI(1), ptrI(3), "complete"))
	usageValueCompat(t, s, 9302, "provider-d", "model-d", "wire-d", base, boolPtr(true),
		usageCompleteUsage(ptrI(7), ptrI(2), ptrI(4), "complete"))

	cutoff := usageValueCutoff(base + 2*24*60*60*1000)
	groups, err := s.ReadUsageValueGroups(ctx, []string{"provider-c"}, cutoff)
	if err != nil {
		t.Fatalf("read groups: %v", err)
	}
	if len(groups) != 1 || groups[0].ProviderID != "provider-c" {
		t.Fatalf("groups = %+v", groups)
	}
	if groups[0].Cumulative.Prompt != 5 || groups[0].Cumulative.Cached != 1 || groups[0].Cumulative.Output != 3 {
		t.Fatalf("provider-c cumulative = %+v", groups[0].Cumulative)
	}
	if _, err := s.ReadUsageValueGroups(ctx, []string{"Bad ID"}, cutoff); err == nil {
		t.Fatal("invalid provider ID was accepted")
	}
	if _, err := s.ReadUsageValueGroups(ctx, []string{"provider-c"}, time.Time{}); err == nil {
		t.Fatal("zero cutoff was accepted")
	}
}

// TestUsageValueGroupsIgnoreLegacyCalendar proves the reader never mixes the
// old local-calendar archive into the UTC estimate. A large legacy-only day must
// not add tokens to a provider whose retained detail is the only evidence.
func TestUsageValueGroupsIgnoreLegacyCalendar(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()

	base := usageFixtureBaseMS + 14*24*60*60*1000
	usageValueCompat(t, s, 9601, "provider-g", "model-g", "wire-g", base, boolPtr(true),
		usageCompleteUsage(ptrI(5), ptrI(1), ptrI(3), "complete"))

	cutoff := usageValueCutoff(base + 2*24*60*60*1000)
	date := cutoff.UTC().Format(time.DateOnly)
	if _, err := s.db.Exec(`INSERT INTO usage_calendar_days
		(date,logical_requests,filtered_pruned,input_sum,input_known,input_candidate,input_unknown,input_overflow,
		 output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown)
		VALUES(?,1,0,999999,1,1,0,0,0,1,1,0,0,1,0)`, date); err != nil {
		t.Fatalf("seed legacy day: %v", err)
	}

	groups, err := s.ReadUsageValueGroups(ctx, []string{"provider-g"}, cutoff)
	if err != nil {
		t.Fatalf("read groups: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("groups = %+v", groups)
	}
	if got := groups[0].Cumulative; got.Prompt != 5 || got.Cached != 1 || got.Output != 3 {
		t.Fatalf("legacy day leaked into cumulative = %+v", got)
	}
}

// TestUsageValueTotalsOverflow checks the checked per-group sums: a second
// safe-integer contribution must mark the window unknown instead of wrapping.
func TestUsageValueTotalsOverflow(t *testing.T) {
	var totals usageValueTotals
	max := maxUsageSafeInteger
	totals.add(usageUnitFact{
		Input:  usageTokenFact{Sum: max, Known: 1, Candidate: 1},
		Output: usageTokenFact{Known: 1, Candidate: 1},
		Cached: usageTokenFact{Known: 1, Candidate: 1},
	})
	totals.add(usageUnitFact{
		Input:  usageTokenFact{Sum: max, Known: 1, Candidate: 1},
		Output: usageTokenFact{Known: 1, Candidate: 1},
		Cached: usageTokenFact{Known: 1, Candidate: 1},
	})
	got := totals.result()
	if got.Candidates != 2 || got.Valid || got.Known || got.CachePairValid {
		t.Fatalf("overflow totals = %+v", got)
	}
}
