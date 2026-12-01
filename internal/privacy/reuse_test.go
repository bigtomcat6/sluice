package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
)

// reuseModel is a narrow ModelFinder + CachedFinder double. cache holds the
// results its own detector already read; Find only answers texts missing from
// it and records what the current detector was asked to read. It never claims a
// real detector, artifact, process or cache file.
type reuseModel struct {
	identity     ModelIdentity
	installed    bool
	generation   uint64
	installEpoch uint64

	mu          sync.Mutex
	cache       map[string][]Found
	chunked     map[string]bool
	findSpans   func(text string) []Found
	findErr     error
	findCalls   int
	cachedCalls int
	findTexts   [][]string
	// afterCached runs at the end of a cache lookup, before its caller may hand
	// the result off, so a test can deterministically interleave a reset,
	// removal or reinstall with a paused lookup.
	afterCached func()

	// cacheResult overrides the cache answer for malformed-input tests.
	cacheResult *CachedFindResult
	cacheErr    error
}

func (m *reuseModel) Find(_ context.Context, texts []string, _ Priority, expected ModelIdentity) (FindResult, error) {
	m.mu.Lock()
	m.findCalls++
	m.findTexts = append(m.findTexts, append([]string(nil), texts...))
	identity, spansFor, stored, err := m.identity, m.findSpans, m.cache, m.findErr
	m.mu.Unlock()
	if identity != expected {
		return FindResult{Matches: make([][]Found, len(texts)), ModelArtifact: identity}, unavailableReasonError(ReasonDetectorFailure)
	}
	matches := make([][]Found, len(texts))
	m.mu.Lock()
	for index, text := range texts {
		if spans, ok := stored[text]; ok {
			matches[index] = spans
			continue
		}
		var spans []Found
		if spansFor != nil {
			spans = spansFor(text)
		}
		matches[index] = spans
		stored[text] = spans
	}
	m.mu.Unlock()
	return FindResult{Matches: matches, ModelArtifact: identity}, err
}

func (m *reuseModel) FindCached(_ context.Context, texts []string, expected ModelIdentity) (CachedFindResult, error) {
	m.mu.Lock()
	m.cachedCalls++
	override, cacheErr := m.cacheResult, m.cacheErr
	proof := CachedProof{Generation: m.generation, InstallEpoch: m.installEpoch}
	identity, hook := m.identity, m.afterCached
	if override != nil {
		m.mu.Unlock()
		return *override, cacheErr
	}
	result := CachedFindResult{
		Matches:       make([][]Found, len(texts)),
		Hits:          make([]bool, len(texts)),
		Proof:         proof,
		ModelArtifact: identity,
	}
	for index, text := range texts {
		spans, ok := m.cache[text]
		if !ok {
			continue
		}
		result.Matches[index] = spans
		result.Hits[index] = true
		if m.chunked[text] {
			if result.Chunked == nil {
				result.Chunked = make([]bool, len(texts))
			}
			result.Chunked[index] = true
		}
	}
	m.mu.Unlock()
	if expected != identity {
		return CachedFindResult{ModelArtifact: identity}, &Error{Code: CodeConfigurationUnavailable}
	}
	if hook != nil {
		hook()
	}
	return result, cacheErr
}

func (m *reuseModel) seed(text string, spans []Found, chunked bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cache == nil {
		m.cache = make(map[string][]Found)
	}
	if m.chunked == nil {
		m.chunked = make(map[string]bool)
	}
	m.cache[text] = spans
	m.chunked[text] = chunked
}

func (m *reuseModel) stats() (find, cached int, texts [][]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	copied := make([][]string, len(m.findTexts))
	for i := range m.findTexts {
		copied[i] = append([]string(nil), m.findTexts[i]...)
	}
	return m.findCalls, m.cachedCalls, copied
}

func reuseSourceFor(m *reuseModel) ReuseSource {
	return ReuseSource{
		Identity: m.identity,
		Finder:   m,
		Available: func(proof CachedProof) bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.installed && proof.Generation == m.generation && proof.InstallEpoch == m.installEpoch
		},
	}
}

func newReuseModel(t *testing.T, id string, spans func(string) []Found) *reuseModel {
	t.Helper()
	return &reuseModel{
		identity:  testModelArtifactFor(id),
		installed: true,
		cache:     make(map[string][]Found),
		findSpans: spans,
	}
}

func testModelArtifactFor(id string) ModelIdentity {
	identity := testModelArtifact()
	identity.ModelSHA256 = "synthetic-model-sha-" + id
	identity.DetectorVersion = "synthetic-detector-" + id
	return identity
}

func markerSpans(marker, label string) func(string) []Found {
	return func(text string) []Found {
		at := strings.Index(text, marker)
		if at < 0 {
			return nil
		}
		return []Found{{Start: at, End: at + len(marker), Label: label}}
	}
}

func chatMessages(t *testing.T, body []byte) []string {
	t.Helper()
	var decoded struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("case=reuse-body-decode")
	}
	out := make([]string, len(decoded.Messages))
	for i := range decoded.Messages {
		out[i] = decoded.Messages[i].Content
	}
	return out
}

func reuseChatBody(contents ...string) []byte {
	var b strings.Builder
	b.WriteString(`{"model":"m","messages":[`)
	for i, content := range contents {
		if i > 0 {
			b.WriteString(",")
		}
		encoded, _ := json.Marshal(content)
		b.WriteString(`{"role":"user","content":`)
		b.Write(encoded)
		b.WriteString("}")
	}
	b.WriteString("]}")
	return []byte(b.String())
}

// TestEngineReuseKeepsHistoryBytesAndSendsOnlyNewTexts is the switch contract:
// after A read a session, a request on B reuses A's result for the old message,
// sends only the new message to B, never calls or loads A, and keeps the old
// message's masked bytes identical to the pre-switch send. Switching back then
// reuses B's result for the newer text while A's own cache settles the older
// one, byte for byte.
func TestEngineReuseKeepsHistoryBytesAndSendsOnlyNewTexts(t *testing.T) {
	oldText := "employee Alice Example"
	newText := "employee Bob Example"
	a := newReuseModel(t, "a", markerSpans("Alice Example", "private_person"))
	b := newReuseModel(t, "b", markerSpans("Bob Example", "private_person"))
	policy := privacyTestPolicy(t, func(s *Settings) { s.Personal = true; s.ModelEnabled = true })

	// Before the switch: A reads the old history and produces the sent body.
	first, err := NewEngine(mustEngineStore(t), a).MaskJSON(context.Background(), policyWithModelIdentity(policy, a.identity), Scope{SessionHMAC: "reuse-switch"}, reuseChatBody(oldText), RequestPriority)
	if err != nil {
		t.Fatalf("case=reuse-first-failed code=%s", privacyErrorCode(t, err))
	}
	firstBody := first.Body()
	first.Close()
	firstMessages := chatMessages(t, firstBody)
	if len(firstMessages) != 1 || !strings.Contains(firstMessages[0], "{{PERSON_") {
		t.Fatal("case=reuse-first-not-masked")
	}

	// After the switch: only the new message reaches B; A is cache-only.
	second, err := NewEngine(mustEngineStore(t), b).
		WithCachedReuse(reuseSourceFor(a)).
		MaskJSON(context.Background(), policyWithModelIdentity(policy, b.identity), Scope{SessionHMAC: "reuse-switch"}, reuseChatBody(oldText, newText), RequestPriority)
	if err != nil {
		t.Fatalf("case=reuse-second-failed code=%s", privacyErrorCode(t, err))
	}
	secondBody := second.Body()
	stats := second.Stats()
	second.Close()
	secondMessages := chatMessages(t, secondBody)
	if len(secondMessages) != 2 {
		t.Fatalf("case=reuse-second-messages count=%d", len(secondMessages))
	}
	if secondMessages[0] != firstMessages[0] {
		t.Fatalf("case=reuse-history-bytes-changed first_len=%d second_len=%d", len(firstMessages[0]), len(secondMessages[0]))
	}
	if !strings.Contains(secondMessages[1], "{{PERSON_") || secondMessages[1] == firstMessages[0] {
		t.Fatal("case=reuse-new-text-not-masked")
	}
	if stats.ReusedTexts != 1 || stats.ReusedModel != a.identity {
		t.Fatalf("case=reuse-stats count=%d identity_match=%t", stats.ReusedTexts, stats.ReusedModel == a.identity)
	}
	if find, _, texts := a.stats(); find != 1 || len(texts) != 1 {
		t.Fatalf("case=reuse-alternate-called find=%d", find)
	}
	if find, _, texts := b.stats(); find != 1 || len(texts) != 1 || len(texts[0]) != 1 || texts[0][0] != newText {
		t.Fatalf("case=reuse-current-texts find=%d texts=%d", find, len(texts))
	}

	// Switching back: A's own cache settles the old text and B's cache settles
	// the text B read. A is not asked to scan anything again.
	beforeSwitchBack, _, _ := a.stats()
	third, err := NewEngine(mustEngineStore(t), a).
		WithCachedReuse(reuseSourceFor(b)).
		MaskJSON(context.Background(), policyWithModelIdentity(policy, a.identity), Scope{SessionHMAC: "reuse-switch"}, reuseChatBody(oldText, newText), RequestPriority)
	if err != nil {
		t.Fatalf("case=reuse-third-failed code=%s", privacyErrorCode(t, err))
	}
	thirdBody := third.Body()
	thirdStats := third.Stats()
	third.Close()
	if !bytes.Equal(thirdBody, secondBody) {
		t.Fatal("case=reuse-switch-back-bytes-changed")
	}
	if thirdStats.ReusedTexts != 1 || thirdStats.ReusedModel != b.identity {
		t.Fatalf("case=reuse-switch-back-stats count=%d identity_match=%t", thirdStats.ReusedTexts, thirdStats.ReusedModel == b.identity)
	}
	if find, _, _ := a.stats(); find != beforeSwitchBack {
		t.Fatalf("case=reuse-switch-back-alternate-scanned find=%d want=%d", find, beforeSwitchBack)
	}
	if find, _, _ := b.stats(); find != 1 {
		t.Fatalf("case=reuse-switch-back-source-scanned find=%d", find)
	}
}

// TestEngineReuseEmptyResultIsAValidHit keeps the approved "the old detector
// read this and found nothing" result: it is a hit, not a miss, so the current
// detector is neither called nor loaded for that text.
func TestEngineReuseEmptyResultIsAValidHit(t *testing.T) {
	text := "old text with nothing the old detector flagged"
	a := newReuseModel(t, "a", nil)
	a.seed(text, nil, false)
	b := newReuseModel(t, "b", markerSpans("nothing", "private_person"))
	policy := privacyTestPolicy(t, func(s *Settings) { s.Personal = true; s.ModelEnabled = true })
	body := reuseChatBody(text)

	prep, err := NewEngine(mustEngineStore(t), b).
		WithCachedReuse(reuseSourceFor(a)).
		MaskJSON(context.Background(), policyWithModelIdentity(policy, b.identity), Scope{SessionHMAC: "reuse-empty"}, body, RequestPriority)
	if err != nil {
		t.Fatalf("case=reuse-empty-failed code=%s", privacyErrorCode(t, err))
	}
	defer prep.Close()
	if got := prep.Stats(); got.ReusedTexts != 1 || got.ReusedModel != a.identity {
		t.Fatalf("case=reuse-empty-stats count=%d", got.ReusedTexts)
	}
	if !bytes.Equal(prep.Body(), body) {
		t.Fatal("case=reuse-empty-changed-body")
	}
	if find, _, _ := b.stats(); find != 0 {
		t.Fatalf("case=reuse-empty-current-scanned find=%d", find)
	}
}

// TestEngineReuseStaleSourceIsAMiss proves the removal handoff fence: a cache
// answer read while the source stops being installed is discarded, so the text
// is read by the current detector before dispatch.
func TestEngineReuseStaleSourceIsAMiss(t *testing.T) {
	text := "employee Alice Example"
	a := newReuseModel(t, "a", markerSpans("Alice Example", "private_person"))
	a.seed(text, []Found{{Start: 9, End: 22, Label: "private_person"}}, false)
	a.installed = false
	b := newReuseModel(t, "b", markerSpans("Alice Example", "private_person"))
	policy := privacyTestPolicy(t, func(s *Settings) { s.Personal = true; s.ModelEnabled = true })

	prep, err := NewEngine(mustEngineStore(t), b).
		WithCachedReuse(reuseSourceFor(a)).
		MaskJSON(context.Background(), policyWithModelIdentity(policy, b.identity), Scope{SessionHMAC: "reuse-stale"}, reuseChatBody(text), RequestPriority)
	if err != nil {
		t.Fatalf("case=reuse-stale-failed code=%s", privacyErrorCode(t, err))
	}
	defer prep.Close()
	if got := prep.Stats(); got.ReusedTexts != 0 || got.ReusedModel != (ModelIdentity{}) {
		t.Fatalf("case=reuse-stale-stats count=%d", got.ReusedTexts)
	}
	if find, _, texts := b.stats(); find != 1 || len(texts[0]) != 1 || texts[0][0] != text {
		t.Fatalf("case=reuse-stale-current-not-asked find=%d", find)
	}
}

// TestEngineReusePausedLookupProofIsRevalidated proves the handoff is decided
// after the read: a reset or remove/reinstall that lands while the lookup is
// paused invalidates the copied proof, so the result becomes a miss instead of
// stale bytes being sent. No-hit lookups do not perform the availability check.
func TestEngineReusePausedLookupProofIsRevalidated(t *testing.T) {
	text := "employee Alice Example"
	policy := privacyTestPolicy(t, func(s *Settings) { s.Personal = true; s.ModelEnabled = true })
	cases := map[string]func(a *reuseModel){
		"cache reset": func(a *reuseModel) {
			a.mu.Lock()
			a.generation++
			a.mu.Unlock()
		},
		"remove and reinstall": func(a *reuseModel) {
			a.mu.Lock()
			a.installed, a.generation, a.installEpoch = false, a.generation+1, a.installEpoch+1
			a.installed = true
			a.mu.Unlock()
		},
	}
	for name, interleave := range cases {
		t.Run(name, func(t *testing.T) {
			a := newReuseModel(t, "a", nil)
			a.seed(text, []Found{{Start: 9, End: 22, Label: "private_person"}}, false)
			a.afterCached = func() { interleave(a) }
			b := newReuseModel(t, "b", markerSpans("Alice Example", "private_person"))
			prep, err := NewEngine(mustEngineStore(t), b).
				WithCachedReuse(reuseSourceFor(a)).
				MaskJSON(context.Background(), policyWithModelIdentity(policy, b.identity), Scope{SessionHMAC: "reuse-paused"}, reuseChatBody(text), RequestPriority)
			if err != nil {
				t.Fatalf("case=reuse-paused-failed code=%s", privacyErrorCode(t, err))
			}
			defer prep.Close()
			if got := prep.Stats(); got.ReusedTexts != 0 || got.ReusedModel != (ModelIdentity{}) {
				t.Fatalf("case=reuse-paused-stats count=%d", got.ReusedTexts)
			}
			if find, _, texts := b.stats(); find != 1 || len(texts[0]) != 1 || texts[0][0] != text {
				t.Fatalf("case=reuse-paused-current-not-asked find=%d", find)
			}
		})
	}

	t.Run("no hit skips availability", func(t *testing.T) {
		a := newReuseModel(t, "a", markerSpans("Alice Example", "private_person"))
		a.installed = false
		checks := 0
		source := reuseSourceFor(a)
		source.Available = func(CachedProof) bool { checks++; return false }
		b := newReuseModel(t, "b", markerSpans("Alice Example", "private_person"))
		prep, err := NewEngine(mustEngineStore(t), b).
			WithCachedReuse(source).
			MaskJSON(context.Background(), policyWithModelIdentity(policy, b.identity), Scope{SessionHMAC: "reuse-no-hit"}, reuseChatBody(text), RequestPriority)
		if err != nil {
			t.Fatalf("case=reuse-no-hit-failed code=%s", privacyErrorCode(t, err))
		}
		defer prep.Close()
		if checks != 0 {
			t.Fatalf("case=reuse-no-hit-available-checked count=%d", checks)
		}
	})
}

func TestEngineReuseIgnoresCorruptionFromStaleSource(t *testing.T) {
	const text = "employee Alice Example"
	for _, stale := range []string{"uninstalled", "reset", "replaced install"} {
		t.Run(stale, func(t *testing.T) {
			a := newReuseModel(t, "a", nil)
			a.cacheResult = &CachedFindResult{
				Matches: make([][]Found, 1), Hits: []bool{false}, Malformed: []bool{true}, ModelArtifact: a.identity,
			}
			switch stale {
			case "uninstalled":
				a.installed = false
			case "reset":
				a.generation++
			case "replaced install":
				a.installEpoch++
			}
			b := newReuseModel(t, "b", markerSpans("Alice Example", "private_person"))
			policy := privacyTestPolicy(t, func(s *Settings) { s.Personal = true; s.ModelEnabled = true })
			prep, err := NewEngine(mustEngineStore(t), b).WithCachedReuse(reuseSourceFor(a)).
				MaskJSON(context.Background(), policyWithModelIdentity(policy, b.identity), Scope{SessionHMAC: "reuse-stale-corrupt"}, reuseChatBody(text), RequestPriority)
			if err != nil {
				t.Fatalf("stale corruption prevented a current scan: %v", err)
			}
			defer prep.Close()
			if find, _, _ := b.stats(); find != 1 || prep.Stats().ReusedTexts != 0 || bytes.Contains(prep.Body(), []byte("Alice Example")) {
				t.Fatal("expected a fresh masked result, not a reuse")
			}
		})
	}
}

// TestEngineReuseMalformedResultFailsClosed covers the malformed-hit rules: a
// foreign identity, a misaligned batch, a chunk flag on a miss, an out-of-range
// span and an unknown label are detector failures, never a silent fallback.
func TestEngineReuseMalformedResultFailsClosed(t *testing.T) {
	text := "employee Alice Example"
	cases := map[string]func(a *reuseModel){
		"identity": func(a *reuseModel) {
			result := a.cacheResult
			foreign := a.identity
			foreign.ModelSHA256 = "other-model"
			result.ModelArtifact = foreign
		},
		"batch": func(a *reuseModel) {
			a.cacheResult.Matches = a.cacheResult.Matches[:0]
		},
		"chunk-on-miss": func(a *reuseModel) {
			a.cacheResult.Hits = []bool{false}
			a.cacheResult.Chunked = []bool{true}
		},
		"span-range": func(a *reuseModel) {
			a.cacheResult.Matches = [][]Found{{{Start: 0, End: len(text) + 1, Label: "private_person"}}}
		},
		"unknown-label": func(a *reuseModel) {
			a.cacheResult.Matches = [][]Found{{{Start: 0, End: 8, Label: "not-a-label"}}}
		},
		"malformed-scope": func(a *reuseModel) {
			a.cacheResult.Hits = []bool{false}
			a.cacheResult.Malformed = []bool{true}
		},
		"malformed-batch": func(a *reuseModel) {
			a.cacheResult.Malformed = []bool{true, false}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			a := newReuseModel(t, "a", nil)
			a.cacheResult = &CachedFindResult{
				Matches:       [][]Found{{{Start: 0, End: 8, Label: "private_person"}}},
				Hits:          []bool{true},
				ModelArtifact: a.identity,
			}
			mutate(a)
			b := newReuseModel(t, "b", markerSpans("Alice Example", "private_person"))
			policy := privacyTestPolicy(t, func(s *Settings) { s.Personal = true; s.ModelEnabled = true })
			prep, err := NewEngine(mustEngineStore(t), b).
				WithCachedReuse(reuseSourceFor(a)).
				MaskJSON(context.Background(), policyWithModelIdentity(policy, b.identity), Scope{SessionHMAC: "reuse-malformed"}, reuseChatBody(text), RequestPriority)
			if prep != nil {
				defer prep.Close()
			}
			var privacyErr *Error
			if !errors.As(err, &privacyErr) || privacyErr.Code != CodeConfigurationUnavailable {
				t.Fatalf("case=reuse-malformed-code err=%v", err)
			}
			if prep == nil || prep.Body() != nil {
				t.Fatal("case=reuse-malformed-dispatched")
			}
			if find, _, _ := b.stats(); find != 0 {
				t.Fatalf("case=reuse-malformed-fallback-scanned find=%d", find)
			}
		})
	}
}

// TestEngineReuseKeepsChunkedFlags proves the reused long-text flag takes the
// source's own planning: a preserved chunk flag passes the existing validation,
// while a resolution that cannot cover the guard's cross-kind union fails
// closed through preserveChunkedMasks.
func TestEngineReuseKeepsChunkedFlags(t *testing.T) {
	longText := strings.Repeat("x", 10) + " alpha Beta " + strings.Repeat("y", 4096)
	base := privacyTestPolicy(t, func(s *Settings) { s.Personal = true; s.ModelEnabled = true })

	t.Run("preserved", func(t *testing.T) {
		a := newReuseModel(t, "a", nil)
		a.seed(longText, []Found{{Start: 17, End: 21, Label: "private_person"}}, true)
		b := newReuseModel(t, "b", nil)
		prep, err := NewEngine(mustEngineStore(t), b).
			WithCachedReuse(reuseSourceFor(a)).
			MaskJSON(context.Background(), policyWithModelIdentity(base, b.identity), Scope{SessionHMAC: "reuse-chunked"}, reuseChatBody(longText), RequestPriority)
		if err != nil {
			t.Fatalf("case=reuse-chunked-failed code=%s", privacyErrorCode(t, err))
		}
		defer prep.Close()
		if prep.Stats().ReusedTexts != 1 || !bytes.Contains(prep.Body(), []byte("{{PERSON_")) {
			t.Fatal("case=reuse-chunked-not-masked")
		}
	})

	t.Run("blocked by a format-preserving secret", func(t *testing.T) {
		// The cached guard result has a long SECRET mask containing a shorter
		// PERSON mask. With preserve_format a visible secret is not a full mask,
		// so the existing chunked-mask validation must refuse the union rather
		// than widen an unrelated selection.
		at := 11
		a := newReuseModel(t, "a", nil)
		a.seed(longText, []Found{
			{Start: at, End: at + 10, Label: "secret"},
			{Start: at + 6, End: at + 10, Label: "private_person"},
		}, true)
		b := newReuseModel(t, "b", nil)
		plain := privacyTestPolicy(t, func(s *Settings) {
			s.Personal = true
			s.ModelEnabled = true
		})
		control, err := NewEngine(mustEngineStore(t), b).
			WithCachedReuse(reuseSourceFor(a)).
			MaskJSON(context.Background(), policyWithModelIdentity(plain, b.identity), Scope{SessionHMAC: "reuse-chunked-control"}, reuseChatBody(longText), RequestPriority)
		if err != nil {
			t.Fatalf("case=reuse-chunked-control-failed code=%s", privacyErrorCode(t, err))
		}
		control.Close()

		policy := privacyTestPolicy(t, func(s *Settings) {
			s.Personal = true
			s.ModelEnabled = true
			s.PreserveFormat = true
		})
		prep, err := NewEngine(mustEngineStore(t), b).
			WithCachedReuse(reuseSourceFor(a)).
			MaskJSON(context.Background(), policyWithModelIdentity(policy, b.identity), Scope{SessionHMAC: "reuse-chunked-blocked"}, reuseChatBody(longText), RequestPriority)
		if prep != nil {
			defer prep.Close()
		}
		if err == nil || prep == nil || prep.Body() != nil {
			t.Fatal("case=reuse-chunked-blocked-dispatched")
		}
	})
}

// TestEngineUnscannedTextStillBlocks proves the unchanged rule 3: a text neither
// detector read is only sent to the current detector, and a failure there still
// blocks dispatch.
func TestEngineUnscannedTextStillBlocks(t *testing.T) {
	text := "employee Alice Example"
	a := newReuseModel(t, "a", nil)
	b := newReuseModel(t, "b", markerSpans("Alice Example", "private_person"))
	b.findErr = timeoutError()
	policy := privacyTestPolicy(t, func(s *Settings) { s.Personal = true; s.ModelEnabled = true })
	prep, err := NewEngine(mustEngineStore(t), b).
		WithCachedReuse(reuseSourceFor(a)).
		MaskJSON(context.Background(), policyWithModelIdentity(policy, b.identity), Scope{SessionHMAC: "reuse-unscanned"}, reuseChatBody(text), RequestPriority)
	if prep != nil {
		defer prep.Close()
	}
	if err == nil || prep == nil || prep.Body() != nil {
		t.Fatal("case=reuse-unscanned-dispatched")
	}
	if find, _, texts := b.stats(); find != 1 || len(texts[0]) != 1 || texts[0][0] != text {
		t.Fatalf("case=reuse-unscanned-current-not-asked find=%d", find)
	}
}

// TestEngineReuseCurrentCacheWins keeps rule 1 ahead of rule 2: when both
// detectors hold the same text, the current detector's result is used and the
// other source is not even asked, so the bytes cannot drift while both caches
// hold the text.
func TestEngineReuseCurrentCacheWins(t *testing.T) {
	text := "employee Alice Example"
	current := newReuseModel(t, "b", nil)
	current.seed(text, []Found{{Start: 9, End: 22, Label: "private_person"}}, false)
	other := newReuseModel(t, "a", nil)
	other.seed(text, []Found{{Start: 0, End: 8, Label: "private_address"}}, false)
	policy := privacyTestPolicy(t, func(s *Settings) { s.Personal = true; s.ModelEnabled = true })

	prep, err := NewEngine(mustEngineStore(t), current).
		WithCachedReuse(reuseSourceFor(other)).
		MaskJSON(context.Background(), policyWithModelIdentity(policy, current.identity), Scope{SessionHMAC: "reuse-precedence"}, reuseChatBody(text), RequestPriority)
	if err != nil {
		t.Fatalf("case=reuse-precedence-failed code=%s", privacyErrorCode(t, err))
	}
	defer prep.Close()
	if stats := prep.Stats(); stats.ReusedTexts != 0 {
		t.Fatalf("case=reuse-precedence-reused count=%d", stats.ReusedTexts)
	}
	if hits := prep.Hits(); len(hits) != 1 || hits[0].Kind != "PERSON" {
		t.Fatalf("case=reuse-precedence-kind hits=%d", len(hits))
	}
	if find, _, _ := current.stats(); find != 0 {
		t.Fatalf("case=reuse-precedence-current-scanned find=%d", find)
	}
	if _, cached, _ := other.stats(); cached != 0 {
		t.Fatalf("case=reuse-precedence-other-consulted calls=%d", cached)
	}

	// With both caches holding the same text differently, the active detector's
	// result decides the bytes; the other source is never consulted.
	baseline, err := NewEngine(mustEngineStore(t), current).
		MaskJSON(context.Background(), policyWithModelIdentity(policy, current.identity), Scope{SessionHMAC: "reuse-precedence"}, reuseChatBody(text), RequestPriority)
	if err != nil {
		t.Fatalf("case=reuse-precedence-baseline-failed code=%s", privacyErrorCode(t, err))
	}
	defer baseline.Close()
	if !bytes.Equal(prep.Body(), baseline.Body()) {
		t.Fatal("case=reuse-precedence-bytes-changed")
	}
}
