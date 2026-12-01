package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"sluice/internal/catalog"
	"sluice/internal/configured"
	"sluice/internal/control"
	"reflect"
	"strings"
	"testing"
	"time"
)

func assertLatestIndependent(t *testing.T, p *SnapshotProducer) {
	t.Helper()
	before, _ := p.Latest(context.Background())
	oracle, err := json.Marshal(before) // freeze values independently of cloneSnapshot
	if err != nil {
		t.Fatal(err)
	}
	a, _ := p.Latest(context.Background())
	a.Providers[0].Models[0].ID = "mutated"
	a.Endpoints[0].Upstreams[0].Model = "mutated"
	a.Selections[0].FinishingSessions["constructor"] = 42
	if a.Selections[0].ResetFrom != nil {
		*a.Selections[0].ResetFrom = "mutated"
	}
	if len(a.RecentRequests) > 0 {
		if a.RecentRequests[0].Usage.PromptTokens != nil {
			*a.RecentRequests[0].Usage.PromptTokens = 42
		}
	}
	if a.UsageTodayUTC != nil && len(a.UsageTodayUTC.Providers) > 0 {
		v := &a.UsageTodayUTC.Providers[0]
		if v.CacheHitRate != nil {
			*v.CacheHitRate = 0.7
		}
		if v.PromptTokens != nil {
			*v.PromptTokens = 42
		}
	}
	after, _ := p.Latest(context.Background())
	got, err := json.Marshal(after)
	if err != nil || string(oracle) != string(got) {
		t.Fatal("Latest borrowed memory")
	}
}
func ptrFloat(v float64) *float64 { return &v }

// Each call allocates an independent, literal oracle; never clone with the
// production helper being tested. All final nullable fields are populated.
func populatedOwnershipSnapshot() control.Snapshot {
	s := control.Snapshot{
		APIVersion: 3, CoreBuild: control.CoreBuild{Version: Version, Commit: Commit},
		ServerEpoch: "11111111-1111-4111-8111-111111111111", Sequence: "1", GeneratedAt: "2026-10-07T08:00:00Z", ConfigRevision: strings.Repeat("a", 64), DataState: "ready",
		Status: control.Status{Ready: true}, Settings: control.Settings{ConfigPath: producerConfigPath, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788"},
		Providers:      []control.ProviderConfig{{ID: "a", Name: "A", API: "openai-compatible", CredentialSource: "env", BaseURL: "https://example.invalid/v1", CacheTTLSeconds: 300, Models: []control.ModelConfig{{ID: "model-a", Upstream: "model-a", ContextLimit: 8192, OutputLimit: 4096}}}},
		Endpoints:      []control.EndpointConfig{{ID: "deepseek", Default: "a", Models: []string{"model-a"}, Model: "model-a", ContextLimit: 8192, OutputLimit: 4096, Upstreams: []control.UpstreamConfig{{Provider: "a", Model: "model-a"}}, OpenCodeLimit: &control.OpenCodeLimit{Context: 8192, Input: ptrInt64(4096), Output: 4096}}},
		Selections:     []control.SelectionSummary{{Endpoint: "deepseek", Current: "a", Default: "a", Generation: "1", SelectedAt: "2026-10-07T08:00:00Z", ResetFrom: ptrString("removed"), FinishingSessions: map[string]int64{"historic": 1}}},
		Sessions:       []control.RoutingSession{{SessionHash: strings.Repeat("b", 64), Endpoint: "deepseek", Provider: "a", CreatedAt: "2026-10-07T08:00:00Z", LastActivityAt: "2026-10-07T08:00:00Z"}},
		RecentRequests: []control.RoutingRequest{{RequestID: strings.Repeat("c", 32), SessionHash: strings.Repeat("b", 64), Endpoint: "deepseek", Provider: "a", UpstreamModel: "model-a", Turn: "new_turn", Decision: "new_session", SelectionGeneration: "1", StartedAt: "2026-10-07T08:00:00Z", DispatchAt: ptrString("2026-10-07T08:00:00Z"), FirstByteAt: ptrString("2026-10-07T08:00:00.001Z"), FinishedAt: ptrString("2026-10-07T08:00:00.002Z"), DurationMS: ptrInt64(2), TTFTMS: ptrInt64(1), UpstreamStatus: ptrInt64(500), Status: "failed", CommitState: "yes", ErrorCode: ptrString("upstream_error"), Usage: control.Usage{PromptTokens: ptrInt64(10), CachedTokens: ptrInt64(5), OutputTokens: ptrInt64(2), State: ptrString("complete")}}},
		Counts:         control.Counts{SessionsTotal: ptrInt64(1), RequestsRetainedTotal: ptrInt64(1)},
		UsageTodayUTC:  &control.UsageToday{Day: "2026-10-07", Coverage: coverageRetained, Providers: []control.ProviderStats{{Provider: "a", Requests: 1, Errors: 1, CompleteUsageRequests: 1, PromptTokens: ptrInt64(10), CachedTokens: ptrInt64(5), OutputTokens: ptrInt64(2), CacheHitRate: ptrFloat(0.5)}}},
	}
	s.RouteStats = []control.RouteStats{{Endpoint: "removed", Provider: "historic", Model: "old-model", Requests: 1}}
	s.RouteStatsWindowSeconds = 900
	for i := range s.Sessions {
		s.Sessions[i].Model = "deepseek-v4.1-flash"
	}
	for i := range s.RecentRequests {
		s.RecentRequests[i].Model = "deepseek-v4.1-flash"
	}
	return s
}

func TestSnapshotCompositionPopulatedFinalDTOOwnership(t *testing.T) {
	raw, err := json.Marshal(populatedOwnershipSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := control.DecodeSnapshot(raw, control.CoreBuild{Version: Version, Commit: Commit}); err != nil {
		t.Fatal("ownership fixture is not the final DTO", err)
	}
	mutations := map[string]func(*control.Snapshot){
		"route stats":             func(s *control.Snapshot) { s.RouteStats[0].PromptTokens = 123 },
		"provider slice":          func(s *control.Snapshot) { s.Providers[0].Name = "mutated" },
		"model array":             func(s *control.Snapshot) { s.Providers[0].Models[0].ID = "mutated" },
		"endpoint slice":          func(s *control.Snapshot) { s.Endpoints[0].Default = "mutated" },
		"upstream array":          func(s *control.Snapshot) { s.Endpoints[0].Upstreams[0].Model = "mutated" },
		"open code limit":         func(s *control.Snapshot) { s.Endpoints[0].OpenCodeLimit.Context = 1 },
		"open code input pointee": func(s *control.Snapshot) { *s.Endpoints[0].OpenCodeLimit.Input = 42 },
		"selection slice":         func(s *control.Snapshot) { s.Selections[0].Current = "mutated" },
		"finishing map":           func(s *control.Snapshot) { s.Selections[0].FinishingSessions["historic"] = 42 },
		"reset pointee":           func(s *control.Snapshot) { *s.Selections[0].ResetFrom = "mutated" },
		"session array":           func(s *control.Snapshot) { s.Sessions[0].Provider = "mutated" },
		"request array":           func(s *control.Snapshot) { s.RecentRequests[0].Status = "mutated" },
		"dispatch pointee":        func(s *control.Snapshot) { *s.RecentRequests[0].DispatchAt = "mutated" },
		"finish pointee":          func(s *control.Snapshot) { *s.RecentRequests[0].FinishedAt = "mutated" },
		"first byte pointee":      func(s *control.Snapshot) { *s.RecentRequests[0].FirstByteAt = "mutated" },
		"duration pointee":        func(s *control.Snapshot) { *s.RecentRequests[0].DurationMS = 42 },
		"TTFT pointee":            func(s *control.Snapshot) { *s.RecentRequests[0].TTFTMS = 42 },
		"upstream status pointee": func(s *control.Snapshot) { *s.RecentRequests[0].UpstreamStatus = 42 },
		"error pointee":           func(s *control.Snapshot) { *s.RecentRequests[0].ErrorCode = "mutated" },
		"prompt pointee":          func(s *control.Snapshot) { *s.RecentRequests[0].Usage.PromptTokens = 42 },
		"cache pointee":           func(s *control.Snapshot) { *s.RecentRequests[0].Usage.CachedTokens = 42 },
		"output pointee":          func(s *control.Snapshot) { *s.RecentRequests[0].Usage.OutputTokens = 42 },
		"usage state pointee":     func(s *control.Snapshot) { *s.RecentRequests[0].Usage.State = "mutated" },
		"session count pointee":   func(s *control.Snapshot) { *s.Counts.SessionsTotal = 42 },
		"request count pointee":   func(s *control.Snapshot) { *s.Counts.RequestsRetainedTotal = 42 },
		"usage object":            func(s *control.Snapshot) { s.UsageTodayUTC.Day = "mutated" },
		"stats array":             func(s *control.Snapshot) { s.UsageTodayUTC.Providers[0].Provider = "mutated" },
		"stats prompt pointee":    func(s *control.Snapshot) { *s.UsageTodayUTC.Providers[0].PromptTokens = 42 },
		"stats cache pointee":     func(s *control.Snapshot) { *s.UsageTodayUTC.Providers[0].CachedTokens = 42 },
		"stats output pointee":    func(s *control.Snapshot) { *s.UsageTodayUTC.Providers[0].OutputTokens = 42 },
		"rate pointee":            func(s *control.Snapshot) { *s.UsageTodayUTC.Providers[0].CacheHitRate = 0.7 },
	}
	p, _, _, _ := hotProducer(t)
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			t.Run("cache", func(t *testing.T) {
				source, want := populatedOwnershipSnapshot(), populatedOwnershipSnapshot()
				p.latest.Store(&source)
				a, err := p.Latest(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				mutate(&a)
				b, _ := p.Latest(context.Background())
				if !reflect.DeepEqual(b, want) || !reflect.DeepEqual(source, want) {
					t.Fatal("Latest aliases populated cache", name)
				}
			})
			t.Run("snapshot input", func(t *testing.T) {
				source, want := populatedOwnershipSnapshot(), populatedOwnershipSnapshot()
				c := cloneSnapshot(source)
				mutate(&source)
				if !reflect.DeepEqual(c, want) {
					t.Fatal("clone aliases input", name)
				}
			})
		})
	}
}

func TestSnapshotCompositionDurableActivityControlsVisibleBound(t *testing.T) {
	d, st, q, path, runtime := hotHarnessRT(t, seams{})
	ctx := context.Background()
	request, err := d.validate(hotBody)
	if err != nil {
		t.Fatal(err)
	}
	hash := fmt.Sprintf("%064x", 1)
	sel, _, err := d.router.Begin(ctx, "deepseek", hash, request, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer d.router.End(sel, time.Now(), nil, false)
	base := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC).UnixMilli()
	for i := 2; i <= 102; i++ {
		snapshotTurn(t, st, i, "a", base+int64(i))
	}
	// Even a live observation cannot replace the durable cache anchor or promote
	// an old binding past the public top-N bound (§3.2 and §5.1).
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE session_bindings SET created_at_ms=1,last_activity_at_ms=1 WHERE session_hash=?`, hash); err != nil {
		t.Fatal(err)
	}
	p, err := newRoutingSnapshotProducer(hotConfig(t), producerConfigPath, st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	p.generate(ctx)
	s, err := p.Latest(ctx)
	if err != nil || s.DataState != "ready" || len(s.Sessions) != 100 || *s.Counts.SessionsTotal != 102 || !s.Truncated.Sessions || s.Sessions[0].SessionHash != fmt.Sprintf("%064x", 102) || s.Status.InflightRequests != 1 {
		t.Fatal("durable activity/order or global inflight lost", err)
	}
	for _, row := range s.Sessions {
		if row.SessionHash == hash {
			t.Fatal("runtime observation promoted an old cache anchor")
		}
	}
	// Restoring the actual admission anchor makes the row visible again.
	if _, err := db.Exec(`UPDATE session_bindings SET last_activity_at_ms=? WHERE session_hash=?`, sel.StartedAt.UnixMilli(), hash); err != nil {
		t.Fatal(err)
	}
	p.generate(ctx)
	s, _ = p.Latest(ctx)
	if s.Sessions[0].SessionHash != hash || s.Sessions[0].InflightRequests != 1 || s.Sessions[0].LastActivityAt != sel.StartedAt.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano) {
		t.Fatal("visible admission anchor/inflight lost")
	}
	if s.Sessions[0].CreatedAt != "1970-01-01T00:00:00.001Z" {
		t.Fatal("runtime invented durable metadata")
	}
	// A replaced binding must not borrow the old provider's inflight observation.
	if _, err := db.Exec(`UPDATE session_bindings SET provider_id='b' WHERE session_hash=?`, hash); err != nil {
		t.Fatal(err)
	}
	p.generate(ctx)
	s, _ = p.Latest(ctx)
	if s.Sessions[0].SessionHash != hash || s.Sessions[0].Provider != "b" || s.Sessions[0].InflightRequests != 0 || s.Status.InflightRequests != 1 {
		t.Fatal("replaced binding borrowed old provider inflight")
	}
}
func TestConfiguredSnapshotCompleteSQLCapacity(t *testing.T) {
	// The full 10,000/10,000 proof is TestHotSnapshotProducerTruncatesToBounds;
	// do not run its identical expensive fixture twice. Complement it at ±1.
	for _, tc := range []struct {
		sessions, requests int
		truncated          bool
	}{{99, 49, false}, {100, 50, false}, {101, 51, true}} {
		t.Run(fmt.Sprintf("%d/%d", tc.sessions, tc.requests), func(t *testing.T) {
			d, st, q, path, runtime := hotHarnessRT(t, seams{})
			now := time.Now().UnixMilli()
			for i := 1; i <= tc.sessions; i++ {
				snapshotTurn(t, st, i, "a", now+int64(i))
			}
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec(`DELETE FROM request_records WHERE request_id <= ?`, fmt.Sprintf("%032x", tc.sessions-tc.requests))
			db.Close()
			if err != nil {
				t.Fatal(err)
			}
			p, err := newRoutingSnapshotProducer(hotConfig(t), producerConfigPath, st, d, q, runtime)
			if err != nil {
				t.Fatal(err)
			}
			p.generate(context.Background())
			s, err := p.Latest(context.Background())
			if err != nil || s.DataState != "ready" || len(s.Sessions) != min(tc.sessions, 100) || len(s.RecentRequests) != min(tc.requests, 50) || *s.Counts.SessionsTotal != int64(tc.sessions) || *s.Counts.RequestsRetainedTotal != int64(tc.requests) || s.Truncated.Sessions != tc.truncated || s.Truncated.Requests != tc.truncated {
				t.Fatal("off-by-one SQL bounds", err, s.DataState)
			}
		})
	}
}
func TestConfiguredSnapshotLegacyLoadedFactsAndClone(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	snapshotTurn(t, st, 1, "historic", time.Now().UnixMilli())
	p.generate(context.Background())
	assertLatestIndependent(t, p)
}
func TestConfiguredSnapshotUnavailableKeepsSourceMeaning(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	st.Close()
	p.generate(context.Background())
	s, _ := p.Latest(context.Background())
	if s.DataState != "unavailable" || len(s.Providers) != 2 || len(s.Endpoints) != 1 || len(s.Selections) != 1 || !s.Status.Ready || s.Status.TelemetryDegraded {
		t.Fatal("unavailable changed loaded facts")
	}
	assertLatestIndependent(t, p)
}
func TestConfiguredLoadedRevisionIgnoresObservations(t *testing.T) {
	p, d, _, _ := hotProducer(t)
	p.generate(context.Background())
	before, _ := p.Latest(context.Background())
	if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	p.generate(context.Background())
	after, _ := p.Latest(context.Background())
	if before.ConfigRevision != after.ConfigRevision || after.Selections[0].Generation == before.Selections[0].Generation {
		t.Fatal("selection invented config revision")
	}
}
func TestConfiguredSnapshotDoesNotLeakPrivateIdentity(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	p.generate(context.Background())
	s, _ := p.Latest(context.Background())
	b, _ := json.Marshal(s)
	for _, v := range []string{"HOT_TEST_A", "HOT_TEST_B", "api_key", "credential_ref", "headers", "body"} {
		if strings.Contains(string(b), v) {
			t.Fatal("private graph field", v)
		}
	}
}
func TestConfiguredSnapshotGraphInputAndReturnedArraysAreIndependent(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	providers := p.runtime.Load().Graph().Providers()
	providers[0].Models[catalog.PublicModel] = configured.ModelSpec{}
	eps := p.runtime.Load().Graph().Endpoints()
	eps[0].Upstreams[0].Provider = "mutated"
	p.generate(context.Background())
	s, _ := p.Latest(context.Background())
	if s.Providers[0].Models[0].ContextLimit != 1000000 || s.Endpoints[0].Upstreams[0].Provider != "a" {
		t.Fatal("loaded graph ownership")
	}
}
