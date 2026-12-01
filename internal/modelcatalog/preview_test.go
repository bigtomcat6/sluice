package modelcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPreviewProviderEnrichesFromLoadedSnapshotWithoutCaching(t *testing.T) {
	cacheDir := t.TempDir()
	var calls []string
	s := NewService(Dependencies{CacheDir: cacheDir, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r.URL.String())
		if r.Header.Get("Authorization") != "Bearer SENTINEL" {
			t.Fatalf("credential header: %q", r.Header.Get("Authorization"))
		}
		return reply(`{"data":[{"id":"m1","name":"Provider Name","context_window":4096,"max_output_tokens":512,"tool_call":true,"input_modalities":[],"output_modalities":[]}]}`), nil
	})})
	metadata, err := ParseMetadata(strings.NewReader(`{"official":{"api":"https://p.invalid/v1","models":{"m1":{"id":"m1","name":"Official","limit":{"context":8192,"output":1024},"cost":{"input":"0","output":"2.5"},"tool_call":true}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	s.metadata = metadata
	s.metadataStamp = "2026-11-25T00:00:00Z"
	s.metadataStale = false
	in := PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "SENTINEL", Protocol: "openai-chat", Preset: "official", OfficialProvider: "official"}
	result, err := s.PreviewProvider(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "loaded" || result.Total != 1 || result.Truncated || len(result.Items) != 1 {
		t.Fatalf("result: %+v", result)
	}
	item := result.Items[0]
	if item.UpstreamID != "m1" || item.Name == nil || *item.Name != "Provider Name" {
		t.Fatalf("item identity: %+v", item)
	}
	if item.ContextLimit == nil || *item.ContextLimit != 8192 || item.OutputLimit == nil || *item.OutputLimit != 1024 {
		t.Fatalf("metadata enrichment: %+v", item)
	}
	if item.ListPrice == nil || item.ListPrice.Input == nil || *item.ListPrice.Input != "0" || item.ListPrice.Output == nil || *item.ListPrice.Output != "2.5" {
		t.Fatalf("list price enrichment: %+v", item.ListPrice)
	}
	if item.Capabilities.Tools == nil || !*item.Capabilities.Tools {
		t.Fatalf("capability enrichment: %+v", item.Capabilities)
	}
	for _, field := range []string{"upstream_id", "name", "details"} {
		source, ok := item.Sources[field]
		if !ok || source.FetchedAt == "" || source.Status != "fresh" {
			t.Fatalf("provider source %s not stamped: %+v", field, item.Sources)
		}
	}
	// Preview writes no provider cache; the same service still reports a fresh
	// identity as not loaded.
	page, err := s.Read("unrelated", PageQuery{})
	if err != nil || page.Status != "not_loaded" || len(page.Items) != 0 {
		t.Fatalf("preview wrote cache: %+v %v", page, err)
	}
	s.mu.Lock()
	cacheEntries, cacheBytes := len(s.cache), s.cacheBytes
	s.mu.Unlock()
	if cacheEntries != 0 || cacheBytes != 0 {
		t.Fatalf("cache entries=%d bytes=%d", cacheEntries, cacheBytes)
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("preview wrote disk: %v", entries)
	}
	if len(calls) != 1 || calls[0] != "https://p.invalid/v1/models" {
		t.Fatalf("preview requests: %v", calls)
	}
	if strings.Contains(fmt.Sprintf("%+v %#v", in, in), "SENTINEL") {
		t.Fatal("preview input formatter leaks credential")
	}
}

func TestPreviewProviderSourceMetadataMatchesSavedDecodedRows(t *testing.T) {
	fixed := time.Date(2026, 11, 26, 1, 2, 3, 0, time.UTC)
	s := NewService(Dependencies{Now: func() time.Time { return fixed }, Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return reply(`{"data":[{"id":"m1","name":"Provider Name","context_window":4096,"max_output_tokens":512,"tool_call":true,"input_modalities":[],"output_modalities":[]}]}`), nil
	})})
	metadata, err := ParseMetadata(strings.NewReader(`{"official":{"api":"https://p.invalid/v1","models":{"m1":{"id":"m1","name":"Official","limit":{"context":8192,"output":1024},"cost":{"input":"0","output":"2.5"},"tool_call":true}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	s.metadata = metadata
	s.metadataStamp = "2026-11-26T00:00:00Z"
	s.metadataStale = false
	if _, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "saved", BaseURL: "https://p.invalid/v1", Credential: "K", OfficialProvider: "official"}); err != nil {
		t.Fatal(err)
	}
	saved, err := s.ReadCatalog(ReadInput{Identity: "saved", BaseURL: "https://p.invalid/v1"})
	if err != nil || len(saved.Items) != 1 {
		t.Fatalf("saved page: %+v %v", saved, err)
	}
	preview, err := s.PreviewProvider(context.Background(), PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "K", Protocol: "openai-chat", Preset: "official", OfficialProvider: "official"})
	if err != nil || len(preview.Items) != 1 {
		t.Fatalf("preview: %+v %v", preview, err)
	}
	if !reflect.DeepEqual(saved.Items[0], preview.Items[0]) {
		t.Fatalf("preview item differs from saved decoded row:\nsaved:   %+v\npreview: %+v", saved.Items[0], preview.Items[0])
	}
}

func TestPreviewProviderJoinsIdenticalFlightsAndThrottlesCompletedRepeats(t *testing.T) {
	now := time.Unix(100, 0)
	var calls atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	s := NewService(Dependencies{Now: func() time.Time { return now }, Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		<-release
		return reply(`{"data":[{"id":"m1"}]}`), nil
	})})
	in := PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "SENTINEL", Protocol: "openai-chat"}
	key := s.digest("preview-fetch", "https://p.invalid/v1", in.Credential)
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := s.PreviewProvider(context.Background(), in)
			results <- err
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		waiters := 0
		if f := s.previewFlights[key]; f != nil {
			waiters = f.waiters
		}
		s.mu.Unlock()
		if waiters == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("identical preview requests did not join one flight")
		}
		time.Sleep(time.Millisecond)
	}
	releaseOnce.Do(func() { close(release) })
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls=%d", calls.Load())
	}
	if _, err := s.PreviewProvider(context.Background(), in); !errors.Is(err, ErrThrottled) {
		t.Fatalf("completed repeat: %v", err)
	}
	now = now.Add(5 * time.Second)
	if _, err := s.PreviewProvider(context.Background(), in); err != nil || calls.Load() != 2 {
		t.Fatalf("post-interval repeat: %v calls=%d", err, calls.Load())
	}
}

func TestPreviewProviderDifferentRequestsDoNotBlockOrThrottle(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	s := NewService(Dependencies{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.Header.Get("Authorization") == "Bearer FIRST" {
			<-release
		}
		return reply(`{"data":[{"id":"m1"}]}`), nil
	})})
	done := make(chan error, 1)
	go func() {
		_, err := s.PreviewProvider(context.Background(), PreviewInput{BaseURL: "https://a.invalid/v1", Credential: "FIRST", Protocol: "openai-chat"})
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		flights := len(s.previewFlights)
		s.mu.Unlock()
		if flights == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first preview did not start")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := s.PreviewProvider(context.Background(), PreviewInput{BaseURL: "https://b.invalid/v1", Credential: "SECOND", Protocol: "openai-chat"}); err != nil {
		t.Fatalf("distinct request blocked: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls=%d", calls.Load())
	}
}

func TestPreviewProviderCumulativeRawBudget(t *testing.T) {
	var pages atomic.Int32
	s := NewService(Dependencies{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		n := pages.Add(1)
		body := fmt.Sprintf(`{"data":[{"id":"m%d"}],"has_more":true,"last_id":"m%d"}`, n, n)
		if len(body) > ProviderMaxBytes {
			t.Fatal("test page exceeds the provider page bound")
		}
		body += strings.Repeat(" ", ProviderMaxBytes-len(body))
		return reply(body), nil
	})})
	_, err := s.PreviewProvider(context.Background(), PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "SENTINEL", Protocol: "openai-chat"})
	if err == nil || !errors.Is(err, ErrInvalid) || strings.Contains(err.Error(), "SENTINEL") {
		t.Fatalf("raw budget failure: %v", err)
	}
	// Eight full pages consume the cumulative 16 MiB; the ninth is refused
	// before another upstream read.
	if pages.Load() != 8 {
		t.Fatalf("pages=%d", pages.Load())
	}
}

func TestPreviewProviderItemAndEncodedBounds(t *testing.T) {
	var raw strings.Builder
	raw.WriteString(`{"data":[`)
	for i := 0; i < PreviewMaxItems+1; i++ {
		if i > 0 {
			raw.WriteByte(',')
		}
		fmt.Fprintf(&raw, `{"id":"m%d"}`, i)
	}
	raw.WriteString(`]}`)
	s := NewService(Dependencies{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return reply(raw.String()), nil
	})})
	result, err := s.PreviewProvider(context.Background(), PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "k", Protocol: "openai-chat"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Total != PreviewMaxItems+1 || len(result.Items) != PreviewMaxItems || !result.Truncated {
		t.Fatalf("item bound: total=%d len=%d truncated=%v", result.Total, len(result.Items), result.Truncated)
	}

	items := make([]CatalogItem, PreviewMaxItems)
	id := strings.Repeat("x", 4096)
	for i := range items {
		items[i] = baseItem(id + fmt.Sprint(i))
		items[i].Name = new(string)
		*items[i].Name = strings.Repeat("n", 256)
	}
	bounded, err := boundPreviewResult(context.Background(), items, len(items))
	if err != nil {
		t.Fatal(err)
	}
	encoded := bounded.Encoded
	var wire PreviewResult
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if len(encoded) > PreviewMaxBytes || !wire.Truncated || wire.Total != len(items) || len(wire.Items) != len(bounded.Items) || len(wire.Items) >= len(items) {
		t.Fatalf("encoded bound: bytes=%d total=%d len=%d truncated=%v", len(encoded), wire.Total, len(wire.Items), wire.Truncated)
	}
}

func TestPreviewProviderFailureDoesNotEchoCredential(t *testing.T) {
	s := NewService(Dependencies{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 403, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":"SENTINEL"}`))}, nil
	})})
	in := PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "SENTINEL", Protocol: "openai-chat"}
	_, err := s.PreviewProvider(context.Background(), in)
	if err == nil || !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "SENTINEL") {
		t.Fatalf("failure: %v", err)
	}
	var detail *DetailError
	if !errors.As(err, &detail) || strings.Contains(detail.Detail, "SENTINEL") || len(detail.Detail) > 256 {
		t.Fatalf("detail: %#v", detail)
	}
	for _, list := range []string{
		`{"data":[{"id":"SENTINEL"}]}`,
		`{"data":[{"id":"m1","name":"SENTINEL"}]}`,
	} {
		echo := NewService(Dependencies{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return reply(list), nil
		})})
		if result, err := echo.PreviewProvider(context.Background(), in); err == nil || !errors.Is(err, ErrInvalid) {
			t.Fatalf("echoed credential accepted: %+v %v", result, err)
		}
	}
}

func TestPreviewThrottleStartsAtCompletion(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Unix(100, 0).UnixNano())
	release := make(chan struct{})
	var calls atomic.Int32
	s := NewService(Dependencies{Now: func() time.Time { return time.Unix(0, now.Load()) }, Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		<-release
		return reply(`{"data":[{"id":"m1"}]}`), nil
	})})
	in := PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "K", Protocol: "openai-chat"}
	done := make(chan error, 1)
	go func() {
		_, err := s.PreviewProvider(context.Background(), in)
		done <- err
	}()
	key := s.digest("preview-fetch", "https://p.invalid/v1", in.Credential)
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		started := s.previewFlights[key] != nil
		s.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("preview did not start")
		}
		time.Sleep(time.Millisecond)
	}
	// The flight started at 100 but completes at 104. A start-time throttle
	// would allow 105; the ruling requires waiting five seconds after completion.
	now.Store(time.Unix(104, 0).UnixNano())
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	now.Store(time.Unix(105, 0).UnixNano())
	if _, err := s.PreviewProvider(context.Background(), in); !errors.Is(err, ErrThrottled) {
		t.Fatalf("repeat 1s after completion: %v", err)
	}
	now.Store(time.Unix(108, int64(999*time.Millisecond)).UnixNano())
	if _, err := s.PreviewProvider(context.Background(), in); !errors.Is(err, ErrThrottled) {
		t.Fatalf("repeat 4.999s after completion: %v", err)
	}
	now.Store(time.Unix(109, 0).UnixNano())
	if _, err := s.PreviewProvider(context.Background(), in); err != nil || calls.Load() != 2 {
		t.Fatalf("repeat 5s after completion: %v calls=%d", err, calls.Load())
	}
}

func TestPreviewFailureAlsoStartsCompletionThrottle(t *testing.T) {
	now := time.Unix(100, 0)
	var calls atomic.Int32
	s := NewService(Dependencies{Now: func() time.Time { return now }, Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})})
	in := PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "K", Protocol: "openai-chat"}
	if _, err := s.PreviewProvider(context.Background(), in); err == nil {
		t.Fatal("expected failure")
	}
	if _, err := s.PreviewProvider(context.Background(), in); !errors.Is(err, ErrThrottled) {
		t.Fatalf("failure repeat: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls=%d", calls.Load())
	}
	now = now.Add(5 * time.Second)
	if _, err := s.PreviewProvider(context.Background(), in); err == nil || calls.Load() != 2 {
		t.Fatalf("post-interval failure: %v calls=%d", err, calls.Load())
	}
}

func TestPreviewFlightCapacityPreservesQuietPeriods(t *testing.T) {
	ctx := context.Background()
	var seconds atomic.Int64
	seconds.Store(100)
	s := NewService(Dependencies{Now: func() time.Time { return time.Unix(seconds.Load(), 0) }})
	run := func(key string, work func(context.Context) (any, error)) error {
		_, err := s.runPreview(ctx, key, 5*time.Second, 3*time.Second, work)
		return err
	}
	work := func(context.Context) (any, error) { return nil, nil }
	for i := 0; i < 255; i++ {
		if err := run(fmt.Sprint(i), work); err != nil {
			t.Fatal(err)
		}
		seconds.Store(101)
	}
	started, release := make(chan struct{}), make(chan struct{})
	releaseFlight := sync.OnceFunc(func() { close(release) })
	defer releaseFlight()
	done := make(chan error, 2)
	go func() {
		done <- run("active", func(ctx context.Context) (any, error) {
			close(started)
			select {
			case <-release:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("last slot was not admitted: %v", err)
	}
	if err := run("new", work); !errors.Is(err, ErrThrottled) {
		t.Errorf("new flight took an already reserved slot: %v", err)
	}
	if err := run("0", work); !errors.Is(err, ErrThrottled) {
		t.Error("recent completion lost its quiet period")
	}
	go func() {
		done <- run("active", func(context.Context) (any, error) { return nil, errors.New("joined work ran twice") })
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		f := s.previewFlights["active"]
		joined := f != nil && f.waiters == 2
		s.mu.Unlock()
		if joined {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("active flight could not be joined at capacity: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("join did not reach the active flight")
		}
		time.Sleep(time.Millisecond)
	}
	releaseFlight()
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	seconds.Store(105)
	if err := run("new", work); err != nil {
		t.Fatalf("expired slot not reclaimed: %v", err)
	}
	if err := run("1", work); !errors.Is(err, ErrThrottled) {
		t.Error("unexpired slot was reclaimed")
	}
}

func TestPreviewConcurrentEquivalentPresetAndCustomShareFetch(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	var ticks atomic.Int64
	s := NewService(Dependencies{Now: func() time.Time { return time.Unix(100+ticks.Add(1), 0) }, Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		<-release
		return reply(`{"data":[{"id":"m1","name":"Provider Name","context_window":4096,"max_input_tokens":2048,"max_output_tokens":512}]}`), nil
	})})
	metadata, err := ParseMetadata(strings.NewReader(`{"official":{"api":"https://p.invalid/v1","models":{"m1":{"id":"m1","name":"Official","limit":{"context":8192,"output":1024},"tool_call":true,"cost":{"input":"0"}}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	s.metadata = metadata
	s.metadataStamp = "2026-11-26T00:00:00Z"
	a := PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "K", Protocol: "openai-chat", Preset: "official", OfficialProvider: "official"}
	b := PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "K", Protocol: "anthropic-messages"}
	type outcome struct {
		preset bool
		result PreviewResult
		err    error
	}
	outcomes := make(chan outcome, 2)
	for _, in := range []PreviewInput{a, b} {
		in := in
		go func() {
			result, err := s.PreviewProvider(context.Background(), in)
			outcomes <- outcome{preset: in.OfficialProvider != "", result: result, err: err}
		}()
	}
	key := s.digest("preview-fetch", "https://p.invalid/v1", "K")
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		waiters := 0
		if f := s.previewFlights[key]; f != nil {
			waiters = f.waiters
		}
		s.mu.Unlock()
		if waiters == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("equivalent preset/custom requests did not join")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	var presetResult, customResult PreviewResult
	for i := 0; i < 2; i++ {
		out := <-outcomes
		if out.err != nil {
			t.Fatal(out.err)
		}
		if out.preset {
			presetResult = out.result
		} else {
			customResult = out.result
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls=%d", calls.Load())
	}
	if presetResult.Items[0].Details == nil || presetResult.Items[0].Details.Comparison.OfficialProvider == nil || *presetResult.Items[0].Details.Comparison.OfficialProvider != "official" {
		t.Fatalf("preset enrichment: %+v", presetResult.Items[0])
	}
	if customResult.Items[0].Details == nil || customResult.Items[0].Details.Comparison.OfficialProvider != nil {
		t.Fatalf("custom enrichment leaked preset identity: %+v", customResult.Items[0])
	}
	if presetResult.Items[0].Name == nil || customResult.Items[0].Name == nil || presetResult.Items[0].Name == customResult.Items[0].Name {
		t.Fatal("callers share mutable item pointers")
	}
	*presetResult.Items[0].Name = "changed"
	if *customResult.Items[0].Name != "Provider Name" {
		t.Fatal("caller mutation crossed the shared fetch")
	}
	preset, custom := presetResult.Items[0], customResult.Items[0]
	if stamp := preset.Sources["upstream_id"].FetchedAt; stamp == "" || stamp != custom.Sources["upstream_id"].FetchedAt {
		t.Error("joined callers do not report the same fetch timestamp")
	}
	*preset.Details.ContextWindow, *preset.Details.MaxInputTokens, *preset.Details.MaxOutputTokens = 0, 0, 0
	if *custom.Details.ContextWindow != 4096 || *custom.Details.MaxInputTokens != 2048 || *custom.Details.MaxOutputTokens != 512 {
		t.Error("provider details share limit pointers")
	}
	*preset.ContextLimit, *preset.OutputLimit, *preset.Capabilities.Tools, *preset.ListPrice.Input = 0, 0, false, "changed"
	if *custom.ContextLimit != 8192 || *custom.OutputLimit != 1024 || !*custom.Capabilities.Tools || *custom.ListPrice.Input != "0" {
		t.Error("joined callers share enriched metadata pointers")
	}
	snapshot := MatchMetadata(a.BaseURL, "m1", metadata).Item
	if *snapshot.ContextLimit != 8192 || *snapshot.OutputLimit != 1024 || !*snapshot.Capabilities.Tools || *snapshot.ListPrice.Input != "0" {
		t.Error("caller mutation changed the public metadata snapshot")
	}
}

func TestPreviewFailureDetailIsFixedClassOrStatus(t *testing.T) {
	t.Run("http status", func(t *testing.T) {
		var calls atomic.Int32
		s := NewService(Dependencies{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":"provider prose"}`))}, nil
		})})
		_, err := s.PreviewProvider(context.Background(), PreviewInput{BaseURL: "https://p.invalid/api", Credential: "K", Protocol: "openai-chat"})
		var detail *DetailError
		if !errors.As(err, &detail) || detail.Detail != "HTTP 404" || strings.Contains(err.Error(), "provider prose") || strings.Contains(err.Error(), "https://") {
			t.Fatalf("detail: %#v %v", detail, err)
		}
		if calls.Load() == 0 {
			t.Fatal("no candidate attempted")
		}
	})
	t.Run("pagination fragments", func(t *testing.T) {
		s := NewService(Dependencies{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return reply(`{"data":[{"id":"m1"}],"has_more":true,"last_id":"stalled"}`), nil
		})})
		_, err := s.PreviewProvider(context.Background(), PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "K", Protocol: "openai-chat"})
		var detail *DetailError
		if !errors.As(err, &detail) || detail.Detail != "invalid model list" ||
			strings.Contains(err.Error(), "pagination") || strings.Contains(err.Error(), "stalled") || strings.Contains(err.Error(), "https://") {
			t.Fatalf("detail: %#v %v", detail, err)
		}
	})
}

func TestPreviewRawBudgetChargesOversizedReadAndStopsCandidates(t *testing.T) {
	var calls atomic.Int32
	s := NewService(Dependencies{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return reply(`{"data":[]}`), nil
	})})
	remaining := int64(5)
	_, err := s.fetchModelListWithin(context.Background(), "https://p.invalid/api", "K", &remaining)
	var detail *DetailError
	if !errors.As(err, &detail) || !errors.Is(err, ErrInvalid) || detail.Detail != "response over the size bound" {
		t.Fatalf("budget error: %#v %v", detail, err)
	}
	if remaining != -1 || calls.Load() != 1 {
		t.Fatalf("remaining=%d calls=%d", remaining, calls.Load())
	}
}

type previewRedirectBody struct {
	reads, closes int
}

func (b *previewRedirectBody) Read([]byte) (int, error) { b.reads++; return 0, io.EOF }
func (b *previewRedirectBody) Close() error             { b.closes++; return nil }

func TestPreviewDoesNotDrainRedirectBody(t *testing.T) {
	for _, location := range []string{"/models-next", "https://other.invalid/models-next", "http://p.invalid/models-next"} {
		t.Run(location, func(t *testing.T) {
			body := &previewRedirectBody{}
			calls := 0
			s := NewService(Dependencies{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return &http.Response{StatusCode: 307, Header: http.Header{"Location": {location}}, Body: body, ContentLength: -1}, nil
				}
				return reply(`{"data":[]}`), nil
			})})
			_, err := s.PreviewProvider(context.Background(), PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "synthetic"})
			if location == "/models-next" {
				if err != nil || calls != 2 {
					t.Fatalf("same-origin redirect not followed: calls=%d err=%v", calls, err)
				}
			} else if !errors.Is(err, ErrUnavailable) || calls != 1 {
				t.Fatalf("cross-origin redirect not rejected: calls=%d err=%v", calls, err)
			}
			if body.reads != 0 || body.closes != 1 {
				t.Fatalf("redirect body reads=%d closes=%d", body.reads, body.closes)
			}
		})
	}
}

func TestPreviewLateSuccessIsNotReturned(t *testing.T) {
	s := NewService(Dependencies{})
	result, err := s.runPreview(context.Background(), "late", 5*time.Second, 10*time.Millisecond, func(context.Context) (any, error) {
		time.Sleep(30 * time.Millisecond)
		return "late success", nil
	})
	var detail *DetailError
	if err == nil || result != nil || !errors.Is(err, ErrUnavailable) || !errors.As(err, &detail) || detail.Detail != "timed out" {
		t.Fatalf("late success returned: %#v %#v", result, err)
	}
}

func TestPreviewReflectedCredentialInProviderData(t *testing.T) {
	in := PreviewInput{BaseURL: "https://p.invalid/v1", Credential: "SECRET", Protocol: "openai-chat"}
	for _, list := range []string{
		`{"data":[{"id":"prefix-SECRET-suffix"}]}`,
		`{"data":[{"id":"m1","name":"model SECRET name"}]}`,
		`{"data":[{"id":"m1","input_modalities":["text","image/SECRET"]}]}`,
	} {
		s := NewService(Dependencies{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return reply(list), nil
		})})
		if result, err := s.PreviewProvider(context.Background(), in); err == nil || !errors.Is(err, ErrInvalid) {
			t.Fatalf("provider reflection accepted: %+v %v", result, err)
		}
	}
	// A credential that equals a built-in field/source/status name must not
	// reject ordinary provider rows; those fixed markers are not provider data.
	for _, credential := range []string{"source", "status", "fresh", "provider", "catalog"} {
		s := NewService(Dependencies{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return reply(`{"data":[{"id":"m1","name":"Model One","context_window":4096,"tool_call":true}]}`), nil
		})})
		local := in
		local.Credential = credential
		if result, err := s.PreviewProvider(context.Background(), local); err != nil || len(result.Items) != 1 {
			t.Fatalf("built-in marker %q rejected: %+v %v", credential, result, err)
		}
	}
}

func TestPreviewGuardsFinalDerivedStrings(t *testing.T) {
	sentinel := "test-marker"
	for _, item := range []CatalogItem{
		{SuggestedID: sentinel},
		{Name: &sentinel},
		{Details: &CatalogItemDetails{Comparison: CatalogItemComparison{OfficialProvider: &sentinel}}},
	} {
		if !previewLeaksCredential([]CatalogItem{item}, sentinel) {
			t.Error("final variable string was not checked")
		}
	}
}
