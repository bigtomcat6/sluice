package modelcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sluice/internal/lifecycle"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// privateCacheDir returns a 0700 directory the platform private-file policy accepts.
func privateCacheDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func serviceWithMetadata(t *testing.T, raw string) *Service {
	t.Helper()
	m, err := ParseMetadata(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(Dependencies{})
	s.metadata = m
	s.metadataStamp = "2026-10-28T00:00:00Z"
	s.metadataRevision = strings.Repeat("a", 64)
	return s
}

func enrichItem(s *Service, base, id, official string) CatalogItem {
	item := baseItem(id)
	entry := &cacheEntry{base: base, official: official}
	s.enrichProviderItem(&item, entry, s.metadataSnapshot())
	return item
}

func aton(s string) int64 {
	n := int64(0)
	for _, r := range s {
		n = n*10 + int64(r-'0')
	}
	return n
}

func TestEnrichExactAndFallbackCatalogMatch(t *testing.T) {
	s := serviceWithMetadata(t, `{
		"openai":{"name":"OpenAI","api":"https://api.openai.com/v1","models":{
			"gpt-5":{"id":"gpt-5","limit":{"context":128000,"output":32000}}
		}},
		"reseller":{"name":"Reseller","api":"https://reseller.invalid/v1","models":{
			"gpt-5":{"id":"gpt-5","limit":{"context":128000,"output":16000}}
		}}
	}`)
	it := enrichItem(s, "https://api.openai.com/v1", "gpt-5", "openai")
	if it.CatalogMatch == nil || *it.CatalogMatch != "exact" || it.ContextLimit == nil || *it.ContextLimit != 128000 ||
		it.OutputLimit == nil || *it.OutputLimit != 32000 {
		t.Fatalf("exact: %+v", it)
	}
	it = enrichItem(s, "https://proxy.invalid/v1", "gpt-5", "")
	if it.CatalogMatch == nil || *it.CatalogMatch != "same_model" || it.ContextLimit == nil || *it.ContextLimit != 128000 ||
		it.OutputLimit == nil || *it.OutputLimit != 16000 {
		t.Fatalf("fallback: %+v", it)
	}
	if _, ok := it.Sources["context_limit"]; !ok {
		t.Fatalf("context_limit source missing: %+v", it.Sources)
	}
	if _, ok := it.Sources["output_limit"]; !ok {
		t.Fatalf("output_limit source missing: %+v", it.Sources)
	}
	// Enrichment copies values; it never aliases the shared metadata snapshot.
	row := s.metadata.providerRows["openai"][0]
	if it.ContextLimit == row.item.ContextLimit || it.OutputLimit == row.item.OutputLimit {
		t.Fatal("enrichment aliased metadata pointers")
	}
}

func TestEnrichAmbiguousExactSuppressesFallback(t *testing.T) {
	s := serviceWithMetadata(t, `{
		"openai":{"name":"OpenAI","api":"https://api.openai.com/v1","models":{
			"gpt-5":{"id":"gpt-5","limit":{"context":128000,"output":32000}}
		}},
		"reseller":{"name":"Reseller","api":"https://api.openai.com/v1","models":{
			"gpt-5":{"id":"gpt-5","limit":{"context":999,"output":999}}
		}}
	}`)
	it := enrichItem(s, "https://api.openai.com/v1", "gpt-5", "")
	if it.CatalogMatch != nil || it.ContextLimit != nil || it.OutputLimit != nil || !it.Ambiguous {
		t.Fatalf("ambiguous leaked: %+v", it)
	}
}

func TestEnrichVariantsNeverCross(t *testing.T) {
	s := serviceWithMetadata(t, `{
		"openai":{"name":"OpenAI","api":"","models":{
			"gpt-5":{"id":"gpt-5","limit":{"context":128000,"output":32000}},
			"gpt-5-mini":{"id":"gpt-5-mini","limit":{"context":64000,"output":16000}},
			"qwen3-coder":{"id":"qwen3-coder","limit":{"context":131072,"output":32768}},
			"qwen3-coder-plus":{"id":"qwen3-coder-plus","limit":{"context":262144,"output":65536}}
		}}
	}`)
	for _, tc := range []struct{ id, ctx, out string }{
		{"gpt-5", "128000", "32000"},
		{"gpt-5-mini", "64000", "16000"},
		{"qwen3-coder", "131072", "32768"},
		{"qwen3-coder-plus", "262144", "65536"},
	} {
		it := enrichItem(s, "https://proxy.invalid/v1", tc.id, "")
		if it.CatalogMatch == nil || *it.CatalogMatch != "same_model" || it.ContextLimit == nil || *it.ContextLimit != aton(tc.ctx) ||
			it.OutputLimit == nil || *it.OutputLimit != aton(tc.out) {
			t.Fatalf("%s: %+v", tc.id, it)
		}
	}
}

func TestEnrichContextOnlySynthesizesAndCaps(t *testing.T) {
	s := serviceWithMetadata(t, `{"p":{"name":"P","api":"","models":{"small":{"id":"small","limit":{"context":20000}},"big":{"id":"big","limit":{"context":8000,"output":64000}}}}}`)
	it := enrichItem(s, "https://proxy.invalid/v1", "small", "")
	if it.OutputLimit == nil || *it.OutputLimit != 20000 || !it.OutputDefaulted {
		t.Fatalf("synthesized: %+v", it)
	}
	it = enrichItem(s, "https://proxy.invalid/v1", "big", "")
	if it.OutputLimit == nil || *it.OutputLimit != 8000 {
		t.Fatalf("capped: %+v", it)
	}
}

func TestServiceAutoRefreshFreshCacheNeverDownloads(t *testing.T) {
	dir := privateCacheDir(t)
	raw := `{"p":{"name":"P","api":"https://p.invalid/v1","models":{"m":{"id":"m","limit":{"context":8192,"output":1024}}}}}`
	path := filepath.Join(dir, "metadata.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(path, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	s := NewService(Dependencies{CacheDir: dir, Now: func() time.Time { return now },
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return reply(raw), nil
		})})
	if s.metadataStamp == "" {
		t.Fatal("local cache not loaded")
	}
	s.AutoRefreshAsync()
	waitReady(t, s)
	if calls.Load() != 0 {
		t.Fatalf("cache younger than 24h started a download: calls=%d", calls.Load())
	}
	if !s.metadataReady() {
		t.Fatal("metadata not ready from cache")
	}
}

func TestServiceAutoRefreshStartsBackgroundDownloadAndWaits(t *testing.T) {
	dir := privateCacheDir(t)
	release := make(chan struct{})
	var calls atomic.Int32
	s := NewService(Dependencies{CacheDir: dir,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != MetadataURL {
				return nil, errors.New("unexpected " + r.URL.String())
			}
			calls.Add(1)
			<-release
			return reply(`{"p":{"name":"P","api":"https://p.invalid/v1","models":{"m":{"id":"m","limit":{"context":8192,"output":1024}}}}}`), nil
		})})
	s.AutoRefreshAsync()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		started := s.firstStarted
		s.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("auto refresh did not start")
		}
		time.Sleep(time.Millisecond)
	}
	// Describe's bounded wait expires while the flight is still blocked: the
	// result is an empty record, never an error or a fabricated value.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	res, err := s.Describe(ctx, "https://p.invalid/v1", []string{"m"}, time.Hour)
	if err != nil || len(res) != 1 || res[0].Match != "" || res[0].ContextLimit != nil {
		t.Fatalf("blocked describe: %+v %v", res, err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("bounded wait ignored: %s", elapsed)
	}
	close(release)
	waitReady(t, s)
	res, err = s.Describe(context.Background(), "https://p.invalid/v1", []string{"m"}, time.Minute)
	if err != nil || len(res) != 1 || res[0].Match != "exact" || res[0].ContextLimit == nil || *res[0].ContextLimit != 8192 {
		t.Fatalf("after release: %+v %v", res, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls=%d", calls.Load())
	}
}

func TestServiceAutoRefreshFailureCooldownSurvivesRestart(t *testing.T) {
	dir := privateCacheDir(t)
	raw := `{"p":{"name":"P","api":"https://p.invalid/v1","models":{"m":{"id":"m","limit":{"context":8192,"output":1024}}}}}`
	path := filepath.Join(dir, "metadata.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	base := time.Unix(100, 0)
	if err := os.Chtimes(path, base.Add(-25*time.Hour), base.Add(-25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	failing := func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 502, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	newService := func(now time.Time) *Service {
		return NewService(Dependencies{CacheDir: dir, Now: func() time.Time { return now }, Transport: roundTripFunc(failing)})
	}

	// First startup: genuine failure retains the old cache and writes the
	// failed-at sidecar.
	s := newService(base)
	s.AutoRefreshAsync()
	waitReady(t, s)
	if calls.Load() != 1 {
		t.Fatalf("first attempt calls=%d", calls.Load())
	}
	if len(s.metadata.providerRows["p"]) != 1 {
		t.Fatalf("old cache discarded on failure: %+v", s.metadata.providerRows)
	}
	if persisted, err := os.ReadFile(path); err != nil || string(persisted) != raw {
		t.Fatalf("automatic failure changed the previous cache: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, autoFailureFile)); err != nil {
		t.Fatalf("failed-at sidecar missing: %v", err)
	}
	// A second call in the same process never restarts the startup check.
	s.mu.Lock()
	s.metadataLoadedAt = base.Add(-25 * time.Hour)
	s.mu.Unlock()
	s.AutoRefreshAsync()
	waitReady(t, s)
	if calls.Load() != 1 {
		t.Fatalf("same-process retry: calls=%d", calls.Load())
	}

	// Restart at 59 minutes: the persisted cooldown still suppresses.
	restarted := newService(base.Add(59 * time.Minute))
	restarted.AutoRefreshAsync()
	waitReady(t, restarted)
	if calls.Load() != 1 {
		t.Fatalf("restart inside the cooldown retried: calls=%d", calls.Load())
	}

	// Restart at exactly 60 minutes: the cooldown has elapsed.
	restarted = newService(base.Add(60 * time.Minute))
	restarted.AutoRefreshAsync()
	waitReady(t, restarted)
	if calls.Load() != 2 {
		t.Fatalf("restart after the cooldown did not retry: calls=%d", calls.Load())
	}
}

func TestServiceAutoRefreshFailureKeepsMemoryCooldownWhenSidecarWriteFails(t *testing.T) {
	dir := privateCacheDir(t)
	raw := `{"p":{"name":"P","api":"https://p.invalid/v1","models":{"m":{"id":"m"}}}}`
	path := filepath.Join(dir, "metadata.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	if err := os.Chtimes(path, now.Add(-25*time.Hour), now.Add(-25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	s := NewService(Dependencies{CacheDir: dir, Now: func() time.Time { return now },
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 502, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
		})})
	s.commitMetadata = func(string, string) error { return errors.New("write refused") }
	s.AutoRefreshAsync()
	waitReady(t, s)
	s.mu.Lock()
	failedAt := s.autoFailedAt
	s.mu.Unlock()
	if failedAt.IsZero() || !failedAt.Equal(now) {
		t.Fatalf("in-memory cooldown not recorded: %v", failedAt)
	}
	if _, err := os.Stat(filepath.Join(dir, autoFailureFile)); !os.IsNotExist(err) {
		t.Fatalf("sidecar unexpectedly persisted: %v", err)
	}
}

func TestServiceAutoFailurePersistsUnderOriginalLeaseDuringDrain(t *testing.T) {
	dir := privateCacheDir(t)
	gate := lifecycle.NewGate(time.Now, nil, lifecycle.Startup{})
	released := make(chan error, 1)
	s := NewService(Dependencies{
		CacheDir: dir,
		AcquireMutation: func() (func(), error) {
			lease, err := gate.Enter(lifecycle.Mutation)
			if err != nil {
				return nil, err
			}
			return func() {
				_, err := os.Stat(filepath.Join(dir, autoFailureFile))
				lease.End()
				released <- err
			}, nil
		},
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			gate.BeginDrain()
			resp := reply("")
			resp.StatusCode = http.StatusBadGateway
			return resp, nil
		}),
	})
	s.AutoRefreshAsync()
	waitReady(t, s)
	select {
	case err := <-released:
		if err != nil {
			t.Fatalf("original lease released without a cooldown sidecar: %v", err)
		}
	default:
		t.Fatal("automatic attempt completed without releasing its lease")
	}
	restarted := NewService(Dependencies{CacheDir: dir})
	if restarted.autoFailedAt.IsZero() {
		t.Fatal("restart did not restore the cooldown")
	}
}

func TestServiceAutoRefreshShutdownCancellationDoesNotStartCooldown(t *testing.T) {
	dir := privateCacheDir(t)
	started := make(chan struct{})
	s := NewService(Dependencies{
		CacheDir: dir,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			close(started)
			<-r.Context().Done()
			return nil, r.Context().Err()
		}),
	})
	s.AutoRefreshAsync()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("automatic flight never started")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	waitReady(t, s)
	if _, err := os.Stat(filepath.Join(dir, autoFailureFile)); !os.IsNotExist(err) || !s.autoFailedAt.IsZero() {
		t.Fatalf("cancellation started cooldown: failed-at=%v, stat=%v", s.autoFailedAt, err)
	}
}

func TestServiceDescribeUsesLoadedMetadataWithoutFetch(t *testing.T) {
	var fetched atomic.Bool
	s := serviceWithMetadata(t, `{"p":{"name":"P","api":"https://p.invalid/v1","models":{"m":{"id":"m","limit":{"context":8192,"output":1024}}}}}`)
	s.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		fetched.Store(true)
		return reply("{}"), nil
	})}
	res, err := s.Describe(context.Background(), "https://p.invalid/v1", []string{"m"}, time.Minute)
	if err != nil || len(res) != 1 || res[0].Match != "exact" || res[0].ContextLimit == nil || *res[0].ContextLimit != 8192 {
		t.Fatalf("describe: %+v %v", res, err)
	}
	if fetched.Load() {
		t.Fatal("describe performed an upstream fetch")
	}
}

func waitReady(t *testing.T, s *Service) {
	t.Helper()
	s.mu.Lock()
	ch := s.firstReady
	s.mu.Unlock()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("firstReady never signaled")
	}
}

func TestPreviewWaitsBoundedPortionForInitialMetadata(t *testing.T) {
	dir := privateCacheDir(t)
	releaseMeta := make(chan struct{})
	var metaCalls atomic.Int32
	s := NewService(Dependencies{CacheDir: dir,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() == MetadataURL {
				metaCalls.Add(1)
				<-releaseMeta
				return reply(`{"p":{"name":"P","api":"https://p.invalid/v1","models":{"m":{"id":"m","limit":{"context":8192,"output":1024}}}}}`), nil
			}
			return reply(`{"data":[{"id":"m"}]}`), nil
		})})
	s.AutoRefreshAsync()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		started := s.firstStarted
		s.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("auto refresh did not start")
		}
		time.Sleep(time.Millisecond)
	}
	// A 600ms caller budget caps the enrichment wait at ~450ms, after which the
	// preview must succeed provider-only instead of failing or using all 8s.
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	start := time.Now()
	result, err := s.PreviewProvider(ctx, PreviewInput{BaseURL: "https://provider.invalid/v1", Credential: "K", Protocol: "openai-chat"})
	close(releaseMeta)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
		t.Fatalf("preview exceeded its caller budget: %s", elapsed)
	}
	if len(result.Items) != 1 || result.Items[0].UpstreamID != "m" || result.Items[0].ContextLimit != nil || result.Items[0].CatalogMatch != nil {
		t.Fatalf("provider-only preview: %+v", result.Items)
	}
	if metaCalls.Load() != 1 {
		t.Fatalf("metadata calls=%d", metaCalls.Load())
	}
	// The publication lands after the preview's cutoff. It must complete
	// normally and be visible to later local reads, never retroactively fail
	// the already-successful provider preview.
	waitReady(t, s)
	res, err := s.Describe(context.Background(), "https://p.invalid/v1", []string{"m"}, time.Minute)
	if err != nil || len(res) != 1 || res[0].Match != "exact" || res[0].ContextLimit == nil || *res[0].ContextLimit != 8192 {
		t.Fatalf("late publication not visible: %+v %v", res, err)
	}
}

func TestPreviewMetadataCutoffRejectsLatePublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewService(Dependencies{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return reply(`{"p":{"name":"P","api":"https://p.invalid/v1","models":{"m":{"id":"m","limit":{"context":8192}}}}}`), nil
		})})
		cutoff := time.Now()
		time.Sleep(time.Millisecond)
		if _, err := s.RefreshMetadata(context.Background()); err != nil {
			t.Fatal(err)
		}
		// Model a delayed snapshot read: publication was after the wait cutoff
		// but is already visible by the time the reader obtains the lock.
		if snap := s.awaitInitialMetadata(context.Background(), cutoff); snap.stamp != "" {
			t.Fatal("a late publication became eligible for this preview")
		}
		snap := s.awaitInitialMetadata(context.Background(), time.Now())
		match := snap.metadata.Describe("https://p.invalid/v1", "m")
		if match.ContextLimit == nil || *match.ContextLimit != 8192 {
			t.Fatalf("a later preview lost the valid snapshot: %+v", match)
		}
	})
}

func TestPreviewFallsBackWhenOptionalMetadataExhaustsBudget(t *testing.T) {
	s := serviceWithMetadata(t, `{"p":{"name":"P","api":"https://p.invalid/v1","models":{"m":{"id":"m","limit":{"context":8192}}}}}`)
	items, err := ParseProvider(strings.NewReader(`{"data":[{"id":"m","context_window":4096}]}`))
	if err != nil {
		t.Fatal(err)
	}
	// Hold the catalog lock until the response is ready. The provider fetch and
	// parse have already completed; only the optional snapshot read can block.
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	type receipt struct {
		result PreviewResult
		err    error
	}
	done := make(chan receipt, 1)
	go func() {
		result, err := s.completePreview(ctx, PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "synthetic"}, previewFetched{
			items: items, deadline: deadline, stamp: "2026-10-28T00:00:00Z",
		})
		done <- receipt{result, err}
	}()
	var result PreviewResult
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		result = got.result
	case <-time.After(2 * time.Second):
		t.Fatal("preview blocked on optional metadata past its deadline")
	}
	var wire PreviewResult
	if err := json.Unmarshal(result.Encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Items) != 1 || wire.Total != 1 || wire.Truncated || result.Deadline != deadline || len(result.Encoded) > PreviewMaxBytes {
		t.Fatalf("invalid fallback receipt: %+v", wire)
	}
	item := wire.Items[0]
	if item.UpstreamID != "m" || item.CatalogMatch != nil || item.ContextLimit != nil || item.Details == nil ||
		item.Details.ContextWindow == nil || *item.Details.ContextWindow != 4096 {
		t.Fatalf("fallback did not preserve the provider-only item: %+v", item)
	}
}

func TestPreviewEnrichmentPinsOneMetadataSnapshot(t *testing.T) {
	s := serviceWithMetadata(t, `{"p":{"name":"P","api":"https://p.invalid/v1","models":{"m":{"id":"m","limit":{"context":8192,"output":1024}}}}}`)
	s.previewClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return reply(`{"data":[{"id":"m"}]}`), nil
	})}
	// Publish a different immutable generation concurrently with enrichment.
	// A pinned snapshot must yield one coherent value, never a mix or a 503.
	done := make(chan struct{})
	go func() {
		defer close(done)
		next, err := ParseMetadata(strings.NewReader(`{"p":{"name":"P","api":"https://p.invalid/v1","models":{"m":{"id":"m","limit":{"context":16384,"output":2048}}}}}`))
		if err != nil {
			return
		}
		s.mu.Lock()
		s.metadata = next
		s.metadataStamp = "2026-10-29T00:00:00Z"
		s.mu.Unlock()
	}()
	result, err := s.PreviewProvider(context.Background(), PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "K", Protocol: "openai-chat"})
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 1 || result.Items[0].ContextLimit == nil {
		t.Fatalf("preview enrichment: %+v", result.Items)
	}
	switch *result.Items[0].ContextLimit {
	case 8192, 16384:
	default:
		t.Fatalf("mixed snapshot: %d", *result.Items[0].ContextLimit)
	}
}

func TestNormalizedIndexBuiltOnceByParseMetadata(t *testing.T) {
	m, err := ParseMetadata(strings.NewReader(`{"p":{"api":"https://p.invalid/v1","models":{"openai/gpt-5":{"id":"openai/gpt-5"},"gpt-5-mini":{"id":"gpt-5-mini"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.normalized["gpt-5"]) != 1 || len(m.normalized["gpt-5-mini"]) != 1 {
		t.Fatalf("normalized index: %+v", m.normalized)
	}
}

func TestCatalogItemAlwaysEmitsCatalogMatchAndOnlyTrueOutputDefaulted(t *testing.T) {
	unknown, err := json.Marshal(baseItem("unknown"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unknown), `"catalog_match":null`) {
		t.Fatalf("no-match item must emit catalog_match null: %s", unknown)
	}
	if strings.Contains(string(unknown), "output_defaulted") {
		t.Fatalf("output_defaulted must be omitted when false: %s", unknown)
	}
	s := serviceWithMetadata(t, `{"p":{"name":"P","api":"","models":{"small":{"id":"small","limit":{"context":20000}}}}}`)
	it := enrichItem(s, "https://proxy.invalid/v1", "small", "")
	matched, err := json.Marshal(it)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(matched), `"catalog_match":"same_model"`) || !strings.Contains(string(matched), `"output_defaulted":true`) {
		t.Fatalf("synthesized match wire: %s", matched)
	}
	exact := enrichItem(s, "https://unassigned.invalid/v1", "small", "")
	exact.CatalogMatch = nil
	exact.OutputDefaulted = false
	noDefault, err := json.Marshal(exact)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(noDefault), `"catalog_match":null`) || strings.Contains(string(noDefault), "output_defaulted") {
		t.Fatalf("null match wire: %s", noDefault)
	}
}
