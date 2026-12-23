package app

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"sluice/internal/control"
	"sluice/internal/session"
	"sluice/internal/store"
)

const (
	producerConfigPath = "/tmp/router-test.toml"
	controlToken       = "TEST_CONTROL_TOKEN"
	rawSessionSentinel = "TEST_ONLY_RAW_SESSION_INTEGRATION_2d1e"
)

func hotProducer(t *testing.T) (*SnapshotProducer, *Dispatcher, *store.Store, *store.CompletionQueue) {
	t.Helper()
	p, d, st, q, _ := hotProducerRT(t)
	return p, d, st, q
}

// hotProducerRT additionally returns the single Runtime the producer and its
// dispatcher share, so callers never build a second runtime authority.
func hotProducerRT(t *testing.T) (*SnapshotProducer, *Dispatcher, *store.Store, *store.CompletionQueue, *session.Runtime) {
	t.Helper()
	d, st, q, _, runtime := hotHarnessRT(t, seams{})
	p, err := newRoutingSnapshotProducer(hotConfig(t), producerConfigPath, st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Stop(); p.Wait(context.Background()) })
	return p, d, st, q, runtime
}
func startControl(t *testing.T, p *SnapshotProducer) *httptest.Server {
	t.Helper()
	s := httptest.NewUnstartedServer(nil)
	s.Config.Handler = control.NewHandler(p, controlToken, s.Listener.Addr().String())
	s.Start()
	t.Cleanup(s.Close)
	return s
}
func controlGET(t *testing.T, s *httptest.Server, path string) *http.Response {
	t.Helper()
	r, err := http.NewRequest("GET", s.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+controlToken)
	resp, err := s.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}
func readSSE(t *testing.T, r *bufio.Reader) (string, string) {
	t.Helper()
	event, data := "", ""
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" && data != "" {
			return event, data
		}
		if strings.HasPrefix(line, "event: ") {
			event = strings.TrimPrefix(line, "event: ")
		}
		if strings.HasPrefix(line, "data: ") {
			data = strings.TrimPrefix(line, "data: ")
		}
	}
}
func snapshotTurnInput(n int, provider string, at int64) store.TurnStartInput {
	return store.TurnStartInput{RequestID: fmt.Sprintf("%032x", n), Binding: store.TurnBinding{ModelID: "deepseek-v4.1-flash", SessionHash: fmt.Sprintf("%064x", n), EndpointID: "deepseek", ProviderID: provider, CreatedAtMS: at, LastActivityAtMS: at}, UpstreamModel: "example/model", ConfigRevision: strings.Repeat("a", 64), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: at}
}
func snapshotTurn(t *testing.T, st *store.Store, n int, provider string, at int64) store.TurnStartInput {
	t.Helper()
	in := snapshotTurnInput(n, provider, at)
	if err := st.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	return in
}
func TestSnapshotProducerIntegration(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	now := time.Now().UTC()
	in := snapshotTurn(t, st, 1, "historic", now.UnixMilli())
	if err := st.Complete(context.Background(), store.Completion{RequestID: in.RequestID, Status: "completed", CommitState: "yes", FinishedAtMS: ptrInt64(now.UnixMilli() + 1), Usage: store.CompletionUsage{PromptTokens: ptrInt64(40), CachedTokens: ptrInt64(20), OutputTokens: ptrInt64(4), State: ptrString("complete")}}); err != nil {
		t.Fatal(err)
	}
	p.generate(context.Background())
	s := startControl(t, p)
	rest := controlGET(t, s, "/api/v3/snapshot")
	b, _ := io.ReadAll(rest.Body)
	rest.Body.Close()
	// The two env accounts, fixed declaration limits and matching build are a
	// decoder-compatible projection, so the strict frozen API2 contract must
	// accept the real wire bytes. The incompatible zero-account and managed_local
	// cases are proven separately by TestSchema3StaticBudgetWithoutAPI2Gate.
	got, err := control.DecodeSnapshot(b, control.CoreBuild{Version: Version, Commit: Commit})
	if err != nil || got.RecentRequests[0].Provider != "historic" || got.UsageTodayUTC == nil || len(got.UsageTodayUTC.Providers) != 1 || got.UsageTodayUTC.Providers[0].CacheHitRate == nil || *got.UsageTodayUTC.Providers[0].CacheHitRate != 0.5 {
		t.Fatal("real REST", err)
	}
	events := controlGET(t, s, "/api/v3/events")
	defer events.Body.Close()
	event, data := readSSE(t, bufio.NewReader(events.Body))
	if event != "snapshot" || data != string(b) {
		t.Fatal("REST/SSE differed")
	}
}
func TestSnapshotProducerEmptyStateExact(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	p.generate(context.Background())
	s, err := p.Latest(context.Background())
	if err != nil || s.DataState != "ready" || !s.Status.Ready || s.Counts.SessionsTotal == nil || *s.Counts.SessionsTotal != 0 || s.UsageTodayUTC == nil || len(s.Providers) != 2 || len(s.Endpoints) != 1 || len(s.Selections) != 1 {
		t.Fatal("truthful empty store", err)
	}
	b, _ := json.Marshal(s)
	for _, key := range []string{"registry", "configured", "legacy_settings", "routing_mode", "session_idle_ttl_seconds", "offering", "price"} {
		if strings.Contains(string(b), `"`+key+`"`) {
			t.Fatal("old wire", key)
		}
	}
}
func TestSnapshotProducerUnavailableOnStoreFailure(t *testing.T) {
	p, d, st, q := hotProducer(t)
	st.Close()
	if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err == nil {
		t.Fatal("closed store published selection")
	}
	p.generate(context.Background())
	s, _ := p.Latest(context.Background())
	if s.DataState != "unavailable" || !s.Status.Ready || s.Status.TelemetryDegraded || q.TelemetryDegraded() || s.Counts.SessionsTotal != nil || s.UsageTodayUTC != nil || s.Selections[0].Current != "a" {
		t.Fatal("read failure influenced admission/queue/selection")
	}
}
func TestSnapshotProducerRESTUsesCache(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	p.generate(context.Background())
	before, _ := p.Latest(context.Background())
	snapshotTurn(t, st, 1, "a", time.Now().UnixMilli())
	server := startControl(t, p)
	resp := controlGET(t, server, "/api/v3/snapshot")
	defer resp.Body.Close()
	var got control.Snapshot
	json.NewDecoder(resp.Body).Decode(&got)
	if got.Sequence != before.Sequence || *got.Counts.RequestsRetainedTotal != 0 {
		t.Fatal("REST rebuilt cache")
	}
}
func TestSnapshotProducerGenerationIsolation(t *testing.T) {
	p, d, st, _ := hotProducer(t)
	in := snapshotTurn(t, st, 1, "historic", time.Now().UnixMilli())
	if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	p.generate(context.Background())
	s, _ := p.Latest(context.Background())
	if s.Selections[0].Generation != "2" || s.RecentRequests[0].SelectionGeneration != "1" || s.RecentRequests[0].Provider != in.Binding.ProviderID {
		t.Fatal("frozen request rewritten")
	}
}
func TestSnapshotProducerHeartbeatRate(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	p.Start(context.Background())
	s, _ := p.Latest(context.Background())
	time.Sleep(100 * time.Millisecond)
	same, _ := p.Latest(context.Background())
	if same.Sequence != s.Sequence {
		t.Fatal("more than 1Hz")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		next, _ := p.Latest(context.Background())
		if next.Sequence != "1" {
			if next.Sequence != "2" || next.ServerEpoch != s.ServerEpoch {
				t.Fatal("ordering")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no heartbeat")
		}
		time.Sleep(time.Millisecond)
	}
}
func TestSnapshotProducerRequestFormatsAndBounds(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	now := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	in := snapshotTurn(t, st, 1, "a", now.Add(-16*time.Minute).UnixMilli())
	if err := st.Complete(context.Background(), store.Completion{RequestID: in.RequestID, Status: "completed", CommitState: "yes", FinishedAtMS: ptrInt64(in.StartedAtMS + 1), DurationMS: ptrInt64(jsMaxSafeInteger + 1), TTFTMS: ptrInt64(0), Usage: store.CompletionUsage{PromptTokens: ptrInt64(jsMaxSafeInteger + 1), CachedTokens: ptrInt64(0), OutputTokens: ptrInt64(0), State: ptrString("complete")}}); err != nil {
		t.Fatal(err)
	}
	p.generate(context.Background())
	s, _ := p.Latest(context.Background())
	r := s.RecentRequests[0]
	if r.DurationMS != nil || r.Usage.PromptTokens != nil || r.TTFTMS == nil || *r.TTFTMS != 0 || r.DispatchAt != nil || r.UpstreamStatus != nil || r.SelectionGeneration != "1" {
		t.Fatal("nullable metric rounded/coerced")
	}
	if s.UsageTodayUTC.Providers[0].PromptTokens != nil || s.UsageTodayUTC.Providers[0].CachedTokens == nil || *s.UsageTodayUTC.Providers[0].CacheHitRate != 0 {
		t.Fatal("day safe bounds/known cached zero")
	}
}
func TestSnapshotProducerSentinelsAbsent(t *testing.T) {
	TestHotLogRealRelayFrozenFactsAndAllPrivateSurfaces(t)
}
func TestHotSnapshotProducerTruncatesToBounds(t *testing.T) {
	if raceEnabled {
		// The ordinary run holds the full read to the product's 1s bound. Race
		// instrumentation multiplies that CPU time, so on a slow runner the
		// bound measures the host. A fake clock does not advance while the read
		// is working, which leaves the capacity invariants and race checks.
		synctest.Test(t, testHotSnapshotProducerTruncatesToBounds)
		return
	}
	testHotSnapshotProducerTruncatesToBounds(t)
}
func testHotSnapshotProducerTruncatesToBounds(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	now := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC).UnixMilli()
	p.now = func() time.Time { return time.UnixMilli(now) }
	// Real retained capacity spans UTC days. Keep ALL 10,000 bindings/requests,
	// including 51 day rows (one outside the visible 50). The independent 1,800
	// historical-provider test proves whole-day cardinality/size, while this
	// fixture proves full binding reads, retained totals and 100/50 wire bounds.
	// Combining every worst-case read cost in a single instrumented 1s Tx
	// tests legitimate load-unavailability, not these capacity invariants.
	input := make([]store.TurnStartInput, 0, 10000)
	for i := 1; i <= 10000; i++ {
		at := now + int64(i)
		if i <= 9949 {
			at -= int64(24 * time.Hour / time.Millisecond)
		}
		input = append(input, snapshotTurnInput(i, "a", at))
	}
	if err := st.StartTurnBatch(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	data, err := st.ReadRoutingSnapshot(context.Background(), now)
	t.Logf("full 10,000 binding/request Store read: %s, error=%v", time.Since(started), err)
	if err != nil {
		t.Fatal("full-capacity read failed", err)
	}
	if len(data.Bindings) != 10000 || len(data.RecentRequests) != 50 || data.SessionsTotal != 10000 || data.RequestsRetainedTotal != 10000 {
		t.Fatal("full Store capacity was silently dropped")
	}
	if len(data.Providers) != 1 || data.Providers[0].Requests != 51 || data.Providers[0].UnknownUsageRequests != 51 {
		t.Fatal("day aggregate omitted the 51st retained row")
	}
	for i, binding := range data.Bindings {
		if binding.SessionHash != fmt.Sprintf("%064x", 10000-i) || binding.ProviderID != "a" || binding.EndpointID != "deepseek" {
			t.Fatal("unseen binding/order/metadata lost", i)
		}
	}
	started = time.Now()
	p.generate(context.Background())
	t.Logf("full-capacity producer publication: %s", time.Since(started))
	s, _ := p.Latest(context.Background())
	if s.DataState != "ready" || len(s.Sessions) != 100 || len(s.RecentRequests) != 50 || *s.Counts.SessionsTotal != 10000 || *s.Counts.RequestsRetainedTotal != 10000 || !s.Truncated.Sessions || !s.Truncated.Requests {
		t.Fatal("10000 capacity confused with displayed 100", s.DataState, len(s.Sessions))
	}
	if s.Sessions[0].SessionHash != fmt.Sprintf("%064x", 10000) {
		t.Fatal("numeric newest not first")
	}
}
func TestHotSnapshotNumericFractionalTimeOrder(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	base := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC).UnixMilli()
	snapshotTurn(t, st, 1, "a", base)
	snapshotTurn(t, st, 2, "a", base+1)
	p.generate(context.Background())
	s, _ := p.Latest(context.Background())
	if s.Sessions[0].SessionHash != fmt.Sprintf("%064x", 2) {
		t.Fatal("lexicographic fractional timestamp order")
	}
}
func TestSnapshotProducerLatestDeepCopy(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	snapshotTurn(t, st, 1, "a", time.Now().UnixMilli())
	p.generate(context.Background())
	assertLatestIndependent(t, p)
}
func TestSnapshotProducerLatestRaceSafe(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	p.generate(context.Background())
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				s, _ := p.Latest(context.Background())
				s.Providers[0].Models[0].ID = "mutated"
				s.Selections[0].FinishingSessions["constructor"] = 1
			}
		}()
	}
	for i := 0; i < 50; i++ {
		p.generate(context.Background())
	}
	wg.Wait()
	s, _ := p.Latest(context.Background())
	if s.Providers[0].Models[0].ID == "mutated" || len(s.Selections[0].FinishingSessions) != 0 {
		t.Fatal("cache ownership")
	}
}
func TestHotSnapshotWholeByteBoundary(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	s := p.routingStaticSnapshot(time.Now())
	clearProviderCapabilities(&s)
	s.DataState = "ready"
	s.Counts = control.Counts{SessionsTotal: ptrInt64(0), RequestsRetainedTotal: ptrInt64(0)}
	s.UsageTodayUTC = &control.UsageToday{Day: "2026-10-07", Coverage: coverageRetained, Providers: []control.ProviderStats{}}
	base, _ := json.Marshal(s)
	row := control.ProviderStats{Provider: strings.Repeat("p", 64), Requests: 1, UnknownUsageRequests: 1}
	one, _ := json.Marshal(row)
	n := (control.MaxSnapshotBytes-len(base))/(len(one)+1) - 1 // leave padding room for the two budget cases below
	for i := 0; i < n; i++ {
		r := row
		r.Provider = fmt.Sprintf("p%063d", i)
		s.UsageTodayUTC.Providers = append(s.UsageTodayUTC.Providers, r)
	}
	raw, _ := json.Marshal(s)
	s.Settings.ConfigPath += strings.Repeat("x", control.MaxSnapshotBytes-len(raw))
	raw, _ = json.Marshal(s)
	if len(raw) != 524288 {
		t.Fatal("oracle", len(raw))
	}
	if got := boundRoutingSnapshot(s); got.DataState != "ready" || len(got.UsageTodayUTC.Providers) != n {
		t.Fatal("exact boundary refused")
	}
	c := control.ModelCapabilities{Tools: true, Images: true}
	flags, _ := json.Marshal(c)
	c.ImageUpstream = ptrBool(true)
	c.RefreshedAt = ptrString("2026-11-24T10:00:00Z")
	t.Run("optional capabilities must not displace base history", func(t *testing.T) {
		server := startControl(t, p)
		for _, tc := range []struct {
			name     string
			headroom int
			wantCaps bool
		}{
			{"strip only evidence", len(`,"capabilities":`) + len(flags), true},
			{"strip whole object", 0, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				candidate := s
				candidate.Settings.ConfigPath = candidate.Settings.ConfigPath[:len(candidate.Settings.ConfigPath)-tc.headroom]
				candidate.Providers = append([]control.ProviderConfig(nil), s.Providers...)
				candidate.Providers[0].Models = append([]control.ModelConfig(nil), s.Providers[0].Models...)
				caps := c
				candidate.Providers[0].Models[0].Capabilities = &caps
				got := boundRoutingSnapshot(candidate)
				p.latest.Store(got)
				resp := controlGET(t, server, "/api/v3/snapshot")
				defer resp.Body.Close()
				raw, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != http.StatusOK || len(raw) != control.MaxSnapshotBytes {
					t.Fatalf("snapshot status=%d size=%d err=%v", resp.StatusCode, len(raw), err)
				}
				var wire control.Snapshot
				if err := json.Unmarshal(raw, &wire); err != nil {
					t.Fatal(err)
				}
				if wire.DataState != "ready" || wire.UsageTodayUTC == nil || len(wire.UsageTodayUTC.Providers) != n {
					t.Fatal("optional capabilities displaced valid history")
				}
				gotCaps := wire.Providers[0].Models[0].Capabilities
				if (gotCaps != nil) != tc.wantCaps || gotCaps != nil && (!gotCaps.Tools || !gotCaps.Images || gotCaps.ImageUpstream != nil) {
					t.Fatalf("wire capabilities = %+v", gotCaps)
				}
			})
		}
	})
	t.Run("draining still fits with optional capabilities removed", func(t *testing.T) {
		candidate := cloneSnapshot(s)
		headroom := len(`,"capabilities":`) + len(flags)
		candidate.Settings.ConfigPath = candidate.Settings.ConfigPath[:len(candidate.Settings.ConfigPath)-headroom]
		candidate.Providers[0].Models[0].Capabilities = &control.ModelCapabilities{Tools: true, Images: true}
		p.latest.Store(boundRoutingSnapshot(candidate))
		at, err := time.Parse(time.RFC3339Nano, candidate.GeneratedAt)
		if err != nil {
			t.Fatal(err)
		}
		p.now = func() time.Time { return at }
		p.freezeDraining(0)
		resp := controlGET(t, startControl(t, p), "/api/v3/snapshot")
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK || len(raw) > control.MaxSnapshotBytes {
			t.Fatalf("draining snapshot status=%d size=%d err=%v", resp.StatusCode, len(raw), err)
		}
		var wire control.Snapshot
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatal(err)
		}
		if wire.Status.Ready || wire.DataState != control.DataStateReady || wire.UsageTodayUTC == nil || len(wire.UsageTodayUTC.Providers) != n || wire.Providers[0].Models[0].Capabilities != nil {
			t.Fatal("draining snapshot displaced valid history")
		}
	})
	s.Settings.ConfigPath += "x"
	raw, _ = json.Marshal(s)
	if len(raw) != 524289 {
		t.Fatal("oracle", len(raw))
	}
	got := boundRoutingSnapshot(s)
	if got.DataState != "unavailable" || got.UsageTodayUTC != nil || !got.Status.Ready || len(got.Providers) != 2 {
		t.Fatal("over boundary partial/closed")
	}
	b, _ := json.Marshal(got)
	if len(b) > control.MaxSnapshotBytes {
		t.Fatal("fallback oversized")
	}
	server := startControl(t, p)
	p.latest.Store(got)
	rest := controlGET(t, server, "/api/v3/snapshot")
	out, _ := io.ReadAll(rest.Body)
	rest.Body.Close()
	if !reflect.DeepEqual(out, b) {
		t.Fatal("REST stale/partial")
	}
	events := controlGET(t, server, "/api/v3/events")
	defer events.Body.Close()
	_, frame := readSSE(t, bufio.NewReader(events.Body))
	if frame != string(b) {
		t.Fatal("SSE stale/partial")
	}
}
func TestSnapshotProducerWaitNeverStarted(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	if err := p.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func TestSnapshotProducerWaitJoinsAfterStop(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	p.Start(context.Background())
	p.Stop()
	if err := p.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func TestSnapshotProducerWaitRespectsContext(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	p.Start(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if p.Wait(ctx) != context.Canceled {
		t.Fatal("wait ignored caller cancellation")
	}
}
func TestSnapshotProducerStopBeforeStartTerminalizes(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	p.Stop()
	p.Start(context.Background())
	if _, err := p.Latest(context.Background()); err != control.ErrSnapshotUnavailable {
		t.Fatal("stopped restarted")
	}
}
func TestSnapshotProducerWaitBeforeStartTerminalizes(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	p.Wait(context.Background())
	p.Start(context.Background())
	if _, err := p.Latest(context.Background()); err != control.ErrSnapshotUnavailable {
		t.Fatal("waited restarted")
	}
}
func TestSnapshotProducerConcurrentLifecycle(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 3 {
			case 0:
				p.Start(context.Background())
			case 1:
				p.Stop()
			case 2:
				p.Wait(context.Background())
			}
		}(i)
	}
	wg.Wait()
	p.Stop()
	p.Wait(context.Background())
}
