package pii

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guard"
)

func TestGuardChunkOverlapMasksAndRestoresUnion(t *testing.T) {
	kit := newGuardBackendFixture(t)
	kit.backend.cacheKey = func() ([]byte, error) { return []byte("synthetic-guard-cache-key"), nil }
	const (
		address = "West Quay Rd Morgan Lane"
		person  = "Morgan Lane Lee"
		union   = "West Quay Rd Morgan Lane Lee"
		tail    = " trailing synthetic marker"
		name    = "LocalOfficeName: xy"
		key     = "xy-4kAL89q24kAL89q227"
	)
	prefix := strings.Repeat("x", guardPieceBytes-len(address)-1) + " "
	shapePrefix := strings.Repeat("x", guardPieceBytes-len(name)-1) + " "
	kit.detector.spans = func(piece string) ([]guard.Span, error) {
		if len(piece) == guardPieceBytes {
			start := 8168
			if strings.HasSuffix(piece, name) {
				start = len(shapePrefix)
			}
			return []guard.Span{{Start: start, End: 8192, Label: "private_address", Score: 0.95}}, nil
		}
		if at := strings.Index(piece, person); at >= 0 {
			return []guard.Span{
				{Start: at, End: at + len(person), Label: "private_person", Score: 0.95},
				{Start: at - 16, End: at + len(person) + 5, Label: "url", Score: 0.99},
			}, nil
		}
		if at := strings.Index(piece, key); at >= 0 {
			return []guard.Span{{Start: at, End: at + len(key), Label: "common_secret", Score: 0.95}}, nil
		}
		return nil, nil
	}
	ctx := context.Background()
	base := t.TempDir()
	anchor, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal("case=overlap-open-anchor")
	}
	defer anchor.Close()
	repo, err := privacy.OpenRepository(filepath.Join(base, "state"), privacy.RepositoryOptions{DurableAncestor: anchor})
	if err != nil {
		t.Fatalf("case=overlap-open-repository code=%s", findCode(err))
	}
	defer repo.Close()
	svc, err := privacy.NewService(ctx, repo, privacy.ServiceDeps{Guard: kit.backend})
	if err != nil {
		t.Fatalf("case=overlap-open-service code=%s", findCode(err))
	}
	defer svc.Close(ctx)

	content := prefix + union + tail
	for _, tc := range []struct {
		name, action, allow, word, visibleSuffix, code string
		preserveFormat                                 bool
	}{
		{name: "both mask", visibleSuffix: tail},
		{name: "cached spans both mask", visibleSuffix: tail},
		{name: "person allowed", allow: person, visibleSuffix: " Lee" + tail},
		{name: "person warns", action: "warn", visibleSuffix: " Lee" + tail},
		{name: "person blocks", action: "block", code: privacy.CodeBlocked},
		{name: "conflicting word mask must not lose coverage", word: "Lane Lee" + tail, code: privacy.CodeConfigurationUnavailable},
		{name: "format preserving union must not emit the newly included name", preserveFormat: true, code: privacy.CodeConfigurationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := svc.Inspect()
			settings := doc.Settings
			settings.Enabled, settings.Personal, settings.ModelEnabled = true, true, true
			settings.ModelID = privacy.ModelAstrLinkGuard
			settings.PreserveFormat = tc.preserveFormat
			settings.Actions = map[string]string{}
			if tc.action != "" {
				settings.Actions["PERSON"] = tc.action
			}
			settings.Allow, settings.Words = nil, nil
			if tc.allow != "" {
				settings.Allow = []string{tc.allow}
			}
			if tc.word != "" {
				settings.Words = []string{tc.word}
			}
			if _, err := svc.Update(ctx, privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings}); err != nil {
				t.Fatalf("case=overlap-update code=%s", findCode(err))
			}
			input := content
			if tc.preserveFormat {
				input = shapePrefix + "LocalOfficeName: " + key + tail
			}
			body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + input + `"}]}`)
			prep, err := svc.Prepare(ctx, svc.Freeze(), privacy.RequestMeta{SessionHMAC: "synthetic-" + tc.name}, body)
			defer prep.Close()
			if tc.code != "" {
				if findCode(err) != tc.code || prep.Body() != nil || prep.Restorer() != nil {
					t.Fatalf("want closed request (%s), got code=%s body=%t restorer=%t", tc.code, findCode(err), prep.Body() != nil, prep.Restorer() != nil)
				}
				return
			}
			if err != nil {
				t.Fatalf("case=overlap-prepare code=%s", findCode(err))
			}
			var sent struct{ Messages []struct{ Content string } }
			if err := json.Unmarshal(prep.Body(), &sent); err != nil || len(sent.Messages) != 1 {
				t.Fatal("invalid outgoing body")
			}
			hits := prep.Hits()
			if len(hits) != 1 || hits[0].Kind != "ADDRESS" || hits[0].Placeholder == "" ||
				sent.Messages[0].Content != prefix+hits[0].Placeholder+tc.visibleSuffix {
				t.Fatal("outgoing body did not mask exactly the policy's actionable range")
			}
			restored, err := prep.Restorer().RestoreText(sent.Messages[0].Content, privacy.PlainText)
			if err != nil || restored.Text != content {
				t.Fatal("masked text did not round-trip")
			}
		})
	}
	if calls := kit.detector.callCount(); calls != 4 {
		t.Fatalf("want two piece reads per distinct text, got %d reads", calls)
	}
}

// A realistic agent request carries code, tool output and mixed-language prose
// well inside the guard's documented byte bound but far over what one model
// call can tokenize. The request is split into bounded pieces and merged back,
// so it is read instead of refused. These tests cover the planning and the
// merge without the pinned weights; guard_roundtrip_test.go proves the same
// path with the real model.
func TestPlanGuardPiecesCutsLongTextAtRuneBoundaries(t *testing.T) {
	text := strings.Repeat("日本語のテキストとEnglish words. ", 2000)
	if len(text) <= guardPieceBytes {
		t.Fatalf("fixture is not long enough: %d bytes", len(text))
	}
	pieces := planGuardPieces([]string{text}, []int{0})
	if len(pieces) < 2 {
		t.Fatalf("case=guard-pieces-not-cut count=%d", len(pieces))
	}
	covered := 0
	for i, piece := range pieces {
		if piece.text != 0 || piece.start >= piece.end || piece.end > len(text) {
			t.Fatalf("case=guard-piece-out-of-range index=%d", i)
		}
		if piece.end-piece.start > guardPieceBytes {
			t.Fatalf("case=guard-piece-too-large index=%d bytes=%d", i, piece.end-piece.start)
		}
		if !utf8.RuneStart(text[piece.start]) || (piece.end < len(text) && !utf8.RuneStart(text[piece.end])) {
			t.Fatalf("case=guard-piece-splits-rune index=%d", i)
		}
		if i > 0 {
			previous := pieces[i-1]
			if previous.end < piece.start {
				t.Fatalf("case=guard-piece-gap index=%d", i)
			}
			// The overlap keeps a value cut by one piece's end whole in the next.
			if piece.start == previous.start {
				t.Fatalf("case=guard-piece-no-progress index=%d", i)
			}
		}
		if i == len(pieces)-1 {
			covered = piece.end
		}
	}
	if covered != len(text) {
		t.Fatalf("case=guard-pieces-do-not-cover-end end=%d want=%d", covered, len(text))
	}
}

func TestPlanGuardPiecesKeepsShortTextsWhole(t *testing.T) {
	texts := []string{"hello", "联系人：张三", "", "tail"}
	pieces := planGuardPieces(texts, []int{0, 1, 3})
	want := []guardPiece{{text: 0, start: 0, end: 5}, {text: 1, start: 0, end: len(texts[1])}, {text: 3, start: 0, end: 4}}
	if !reflect.DeepEqual(pieces, want) {
		t.Fatalf("case=guard-short-pieces count=%d", len(pieces))
	}
}

func TestGuardCallBudgetTracksCores(t *testing.T) {
	if got, want := guardCallBytes(), guardCallBudget(guard.Cores()); got != want {
		t.Fatalf("startup guardCallBytes=%d, want %d for Cores()=%d", got, want, guard.Cores())
	}
	for _, c := range []struct {
		cores, want int
	}{
		{1, 8 << 10},
		{6, 8 << 10},
		{7, 16 << 10},
		{8, 16 << 10},
		{9, 16 << 10},
		{10, 24 << 10},
		{11, 24 << 10},
		{12, 24 << 10},
	} {
		if got := guardCallBudget(c.cores); got != c.want {
			t.Fatalf("cores=%d budget=%d, want %d", c.cores, got, c.want)
		}
	}
}

// One call never exceeds the per-call byte bound, while many short texts still
// travel together: batching is what keeps a long history from costing one call
// per message.
func TestPlanGuardCallsBatchesShortTextsAndBoundsLongOnes(t *testing.T) {
	short := make([]string, 64)
	for i := range short {
		short[i] = "short text "
	}
	long := strings.Repeat("dense", guardPieceBytes)
	texts := append(append([]string{}, short...), long)
	pending := make([]int, len(texts))
	for i := range pending {
		pending[i] = i
	}
	pieces := planGuardPieces(texts, pending)
	calls := planGuardCalls(texts, pieces)
	if len(calls) < 2 {
		t.Fatalf("case=guard-calls-not-split count=%d", len(calls))
	}
	var lastShortCall, longCalls int
	for _, call := range calls {
		total := 0
		for _, piece := range call {
			total += piece.end - piece.start
		}
		if total > guardCallBytes() {
			t.Fatalf("case=guard-call-too-large bytes=%d pieces=%d budget=%d", total, len(call), guardCallBytes())
		}
		if call[0].text < len(short) {
			lastShortCall = len(call)
			continue
		}
		longCalls++
	}
	if lastShortCall < 2 {
		t.Fatalf("case=guard-short-texts-not-batched pieces_in_last_short_call=%d", lastShortCall)
	}
	if longCalls < 2 {
		t.Fatalf("case=guard-long-text-not-cut calls=%d", longCalls)
	}
}

// A call is bounded by its input count as well as its raw bytes. Empty and
// tiny texts add inputs without adding bytes, so many of them must be spread
// over calls instead of all reaching one detector work unit.
func TestPlanGuardCallsBoundsPieceCount(t *testing.T) {
	count := 2*guard.MaxBatchTexts + 1
	texts := make([]string, count)
	pending := make([]int, count)
	for i := range pending {
		pending[i] = i
	}
	calls := planGuardCalls(texts, planGuardPieces(texts, pending))
	want := []int{guard.MaxBatchTexts, guard.MaxBatchTexts, 1}
	if len(calls) != len(want) {
		t.Fatalf("case=guard-call-count calls=%d want=%d", len(calls), len(want))
	}
	for i, call := range calls {
		if len(call) != want[i] {
			t.Fatalf("case=guard-call-count-shape call=%d pieces=%d want=%d", i, len(call), want[i])
		}
	}
}

// Pieces of one text can report the same value twice, and an ignored
// private_url/private_date reading can overlap an actionable email, person or
// secret. A merge must never widen or relabel an actionable detection with the
// ignored reading's range or confidence.
func TestMergeGuardSpansKeepsIgnoredAndActionableSeparate(t *testing.T) {
	spans := []guard.Span{
		{Start: 10, End: 40, Label: "url", Score: 0.99},
		{Start: 14, End: 28, Label: "email", Score: 0.90},
		{Start: 14, End: 28, Label: "email", Score: 0.95},
	}
	got := mergeGuardSpans(spans)
	want := []guard.Span{
		{Start: 10, End: 40, Label: "url", Score: 0.99},
		{Start: 14, End: 28, Label: "email", Score: 0.95},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("case=guard-merge-labels count=%d", len(got))
	}
	if got := mergeGuardSpans(nil); len(got) != 0 {
		t.Fatalf("case=guard-merge-empty count=%d", len(got))
	}
}

// A value cut by one piece's end is whole in the next: same-label readings that
// touch or overlap are one detection, keeping the union and the higher
// confidence. Distinct labels are never joined, whatever their ranges.
func TestMergeGuardSpansJoinsSameLabelAcrossCut(t *testing.T) {
	spans := []guard.Span{
		{Start: 4, End: 8, Label: "phone", Score: 0.85},
		{Start: 0, End: 4, Label: "phone", Score: 0.95},
		{Start: 12, End: 20, Label: "private_person", Score: 0.90},
		{Start: 16, End: 24, Label: "private_person", Score: 0.82},
		{Start: 30, End: 34, Label: "phone", Score: 0.90},
		{Start: 34, End: 38, Label: "email", Score: 0.90},
		// Different raw labels that map to the same parent kind.
		{Start: 40, End: 48, Label: "account", Score: 0.90},
		{Start: 48, End: 56, Label: "payment_card", Score: 0.95},
	}
	got := mergeGuardSpans(spans)
	want := []guard.Span{
		{Start: 0, End: 8, Label: "phone", Score: 0.95},
		{Start: 12, End: 24, Label: "private_person", Score: 0.90},
		{Start: 30, End: 34, Label: "phone", Score: 0.90},
		{Start: 34, End: 38, Label: "email", Score: 0.90},
		{Start: 40, End: 56, Label: "account", Score: 0.95},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("case=guard-merge-cut count=%d", len(got))
	}
}

// A wider ignored label and a narrower actionable label read from overlapping
// pieces must both survive to the parent engine: the ignored label is dropped
// there, leaving the actionable detection able to mask its value.
func TestGuardBackendSplitTextPreservesActionableSpanUnderIgnoredOne(t *testing.T) {
	kit := newGuardBackendFixture(t)
	kit.detector.budget = guardCallBytes()
	const email = "bob@example.com"
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		at := strings.Index(text, email)
		if at < 0 {
			return nil, nil
		}
		start, end := max(0, at-40), min(len(text), at+len(email)+40)
		return []guard.Span{
			{Start: start, End: end, Label: "url", Score: 0.95},
			{Start: at, End: at + len(email), Label: "email", Score: 0.90},
		}, nil
	}
	long := strings.Repeat("plain agent output line\n", guardPieceBytes/len("plain agent output line\n")+1)
	long = long[:guardPieceBytes-200] + email + strings.Repeat(" tail", 200)
	matches, err := kit.find(t, context.Background(), []string{long})
	if err != nil {
		t.Fatalf("case=guard-split-overlap code=%s", findCode(err))
	}
	if len(matches) != 1 {
		t.Fatalf("case=guard-split-overlap-shape matches=%d", len(matches))
	}
	var foundEmail bool
	for _, span := range matches[0] {
		if span.Label != "private_email" {
			continue
		}
		if long[span.Start:span.End] != email {
			t.Fatalf("case=guard-email-widened start=%d end=%d", span.Start, span.End)
		}
		foundEmail = true
	}
	if !foundEmail {
		t.Fatalf("case=guard-split-email-lost spans=%d", len(matches[0]))
	}
}

// A below-threshold reading is dropped while it is still relative to its own
// piece, before any merge, so a high-confidence reading of another range from the
// neighbouring piece can never raise it ("borrow" its score) into an actionable
// detection.
func TestGuardBackendSplitTextDoesNotLiftLowConfidenceSpan(t *testing.T) {
	kit := newGuardBackendFixture(t)
	kit.detector.budget = guardCallBytes()
	const email = "bob@example.com"
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		at := strings.Index(text, email)
		if at < 0 {
			return nil, nil
		}
		return []guard.Span{
			// Below the publisher's threshold on its own: it must stay dropped
			// even when an ignored label reads the same range with high
			// confidence. The old lossy merge relabelled and kept it.
			{Start: at, End: at + len(email), Label: "email", Score: guard.MinScore - 0.05},
			{Start: at, End: at + len(email), Label: "url", Score: 0.99},
		}, nil
	}
	long := strings.Repeat("plain agent output line\n", guardPieceBytes/len("plain agent output line\n")+1)
	long = long[:guardPieceBytes-200] + email + strings.Repeat(" tail", 200)
	matches, err := kit.find(t, context.Background(), []string{long})
	if err != nil {
		t.Fatalf("case=guard-low-confidence code=%s", findCode(err))
	}
	for _, span := range matches[0] {
		if span.Label == "private_email" {
			t.Fatalf("case=guard-low-confidence-lifted")
		}
	}
}

// A long input is read in overlapping pieces. The raw per-piece result is
// validated before anything is merged or thresholded, so a non-finite score can
// never be laundered by an overlapping span; the whole request fails closed
// without partial matches.
func TestGuardBackendSplitTextRejectsInvalidRawSpan(t *testing.T) {
	kit := newGuardBackendFixture(t)
	kit.detector.budget = guardCallBytes()
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		if strings.Contains(text, "Alice") {
			return []guard.Span{
				{Start: 0, End: 5, Label: "private_person", Score: 0.95},
				{Start: 0, End: 5, Label: "private_person", Score: math.NaN()},
			}, nil
		}
		return nil, nil
	}
	long := strings.Repeat("agent output\n", guardPieceBytes/len("agent output\n")+1) + "Alice"
	matches, err := kit.find(t, context.Background(), []string{long})
	if matches != nil || findCode(err) != privacy.CodeConfigurationUnavailable {
		t.Fatalf("case=guard-invalid-span matches=%d code=%s", len(matches), findCode(err))
	}
	if guardFailures(kit.backend) != 1 {
		t.Fatalf("case=guard-invalid-span-failures fails=%d", guardFailures(kit.backend))
	}
}

// A text that fits one piece must keep exactly the spans its single read
// reported. Merging is only for a text that was split, so no adjacent-but-
// distinct spans are ever combined on the ordinary path.
func TestGuardBackendSinglePieceTextIsNotMerged(t *testing.T) {
	kit := newGuardBackendFixture(t)
	// Two touching spans of the same label, which the merge would join.
	kit.detector.spans = func(string) ([]guard.Span, error) {
		return []guard.Span{
			{Start: 0, End: 4, Label: "phone", Score: 0.95},
			{Start: 4, End: 8, Label: "phone", Score: 0.95},
		}, nil
	}
	matches, err := kit.find(t, context.Background(), []string{"abcdefgh"})
	if err != nil {
		t.Fatalf("case=guard-single-piece code=%s", findCode(err))
	}
	if len(matches) != 1 || len(matches[0]) != 2 {
		t.Fatalf("case=guard-single-piece-merged spans=%d", len(matches[0]))
	}
}

// A planning pass snapshots the budget current at that moment: a later mode
// change affects the next plan, never calls that were already sealed.
func TestGuardCallBytesSnapshotsBudgetWhenPlanning(t *testing.T) {
	if got, want := guardCallBytes(), guardCallBudget(guard.Cores()); got != want {
		t.Fatalf("current guardCallBytes=%d, want %d", got, want)
	}
	was := guardCallBytes
	defer func() { guardCallBytes = was }()

	texts := []string{strings.Repeat("a", 20<<10)}
	pending := []int{0}
	pieces := planGuardPieces(texts, pending)
	guardCallBytes = func() int { return 8 << 10 }
	small := planGuardCalls(texts, pieces)
	if len(small) < 2 {
		t.Fatalf("case=guard-budget-snapshot small calls=%d", len(small))
	}
	sealed := append([][]guardPiece(nil), small...)

	guardCallBytes = func() int { return 24 << 10 }
	large := planGuardCalls(texts, pieces)
	if len(large) != 1 {
		t.Fatalf("case=guard-budget-snapshot large calls=%d want=1", len(large))
	}
	if !reflect.DeepEqual(small, sealed) {
		t.Fatalf("case=guard-budget-snapshot sealed calls were repacked")
	}
}
