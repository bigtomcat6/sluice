package control

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func maxConfiguredSnapshot(t testing.TB) Snapshot {
	t.Helper()
	s := staticSnapshot()
	s.GeneratedAt = "9999-12-31T23:59:59.99999999999999Z"
	s.Sequence = "9223372036854775807"
	s.CoreBuild = CoreBuild{strings.Repeat("<", 256), strings.Repeat("&", 256)}
	s.Settings.ConfigPath = strings.Repeat("<", 4096)
	s.Providers = []ProviderConfig{}
	s.Endpoints = []EndpointConfig{}
	s.Selections = []SelectionSummary{}
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("%064d", i)
		s.Providers = append(s.Providers, ProviderConfig{ID: id, Name: strings.Repeat("<", 256), API: "openai-compatible", CredentialSource: "opencode", BaseURL: "https://example.invalid/v1", CacheTTLSeconds: 300, Models: []ModelConfig{{ID: strings.Repeat("m", 64), Upstream: strings.Repeat("<", 256), ContextLimit: 2147483647, OutputLimit: 2147483647}}})
		s.Providers[len(s.Providers)-1].CredentialState = "locally_available"
	}
	for i := 0; i < 16; i++ {
		id := fmt.Sprintf("e%031d", i)
		ep := EndpointConfig{ID: id, Default: s.Providers[0].ID, ContextLimit: 2147483647, OutputLimit: 2147483647, Upstreams: []UpstreamConfig{}}
		ep.Models = []string{s.Providers[0].Models[0].ID}
		ep.Model = ep.Models[0]
		finish := map[string]int64{}
		for j, p := range s.Providers {
			ep.Upstreams = append(ep.Upstreams, UpstreamConfig{p.ID, p.Models[0].ID})
			if j > 0 {
				finish[p.ID] = 10000
			}
		}
		s.Endpoints = append(s.Endpoints, ep)
		s.Selections = append(s.Selections, SelectionSummary{Endpoint: id, Current: ep.Default, Default: ep.Default, Generation: s.Sequence, SelectedAt: s.GeneratedAt, ResetFrom: ptr(strings.Repeat("r", 64)), FinishingSessions: finish})
	}
	const safe = int64(9007199254740991)
	for i := 0; i < 100; i++ {
		s.Sessions = append(s.Sessions, RoutingSession{SessionHash: fmt.Sprintf("%064x", i), Endpoint: s.Endpoints[i%16].ID, Provider: s.Providers[i%8].ID, CreatedAt: s.GeneratedAt, LastActivityAt: s.GeneratedAt, InflightRequests: safe})
	}
	for i := 0; i < 50; i++ {
		s.RecentRequests = append(s.RecentRequests, RoutingRequest{RequestID: fmt.Sprintf("%032x", i), SessionHash: s.Sessions[i].SessionHash, Endpoint: s.Sessions[i].Endpoint, Provider: s.Sessions[i].Provider, UpstreamModel: strings.Repeat("<", 256), Turn: "continuation", Decision: "turn_continuation", SelectionGeneration: s.Sequence, StartedAt: s.GeneratedAt, DispatchAt: ptr(s.GeneratedAt), FinishedAt: ptr(s.GeneratedAt), FirstByteAt: ptr(s.GeneratedAt), DurationMS: ptr(safe), TTFTMS: ptr(safe), UpstreamStatus: ptr(safe), Status: "interrupted", CommitState: "unknown", ErrorCode: ptr(strings.Repeat("a", 64)), Usage: Usage{PromptTokens: ptr(safe), CachedTokens: ptr(safe), OutputTokens: ptr(safe), State: ptr("complete")}})
	}
	s.Counts = Counts{ptr(int64(10000)), ptr(int64(50000))}
	s.Truncated = Truncated{Sessions: true, Requests: true, RouteStats: true}
	for i := range s.Sessions {
		s.Sessions[i].Model = strings.Repeat("m", 64)
	}
	for i := range s.RecentRequests {
		s.RecentRequests[i].Model = strings.Repeat("m", 64)
		s.RecentRequests[i].FirstTextAtMS = ptr(safe)
		s.RecentRequests[i].AnswerGenerationMS = ptr(safe)
		s.RecentRequests[i].Usage.ReasoningTokens = ptr(safe)
	}
	for i := 0; i < 200; i++ {
		s.RouteStats = append(s.RouteStats, RouteStats{Endpoint: fmt.Sprintf("%064d", i), Provider: strings.Repeat("p", 64), Model: strings.Repeat("m", 64), Requests: safe, UsageCompleteRequests: safe, PromptTokens: safe, CachedTokens: safe, SpeedRequests: safe, SpeedOutputTokens: safe, GenerationMS: safe, AnswerSpeedRequests: safe, AnswerSpeedOutputTokens: safe, AnswerGenerationMS: safe})
	}
	s.UsageTodayUTC = &UsageToday{Day: "9999-12-31", Coverage: "retained_records", Providers: []ProviderStats{{Provider: "historic", Requests: 1, CompleteUsageRequests: 1, PromptTokens: ptr(safe), CachedTokens: ptr(safe), OutputTokens: ptr(safe), CacheHitRate: ptr(1.0)}}}
	return s
}

// TestConfiguredSnapshotWorstCaseWithWaitingFits512KiB reserves the additive
// pre-admission wait collection inside the same complete-snapshot budget. Every
// other row is already at its widest legal width, so the 50-item collection
// plus one extra byte must still fit and one over the cap must not.
func TestConfiguredSnapshotWorstCaseWithWaitingFits512KiB(t *testing.T) {
	s := maxConfiguredSnapshot(t)
	elapsed := "9223372036854775807"
	waits := make([]AllocationWaitWire, 8)
	for i := range waits {
		waits[i] = AllocationWaitWire{Attempt: int64(i/2 + 1), Kind: "capacity", ElapsedMS: &elapsed}
		if i%2 == 1 {
			waits[i].Kind = "upstream_429"
		}
	}
	s.AllocationWaiting = &AllocationWaiting{Items: make([]WaitingAllocation, 50)}
	for i := range s.AllocationWaiting.Items {
		s.AllocationWaiting.Items[i] = WaitingAllocation{
			RequestID: fmt.Sprintf("%032x", i), SessionHash: strings.Repeat("f", 64),
			Endpoint: strings.Repeat("e", 64), Model: strings.Repeat("m", 64),
			ReceivedAt: s.GeneratedAt,
			Allocation: AllocationObservation{
				State: "waiting_capacity", Scope: "allocation", Reason: "initial",
				Path: nil, Attempts: []AllocationAttemptWire{},
				Waits: waits, Revision: elapsed, Generation: elapsed,
			},
		}
	}
	b, err := marshalSnapshot(s)
	if err != nil || len(b) > MaxSnapshotBytes {
		t.Fatalf("widest legal waiting collection does not fit: bytes=%d err=%v", len(b), err)
	}
	t.Logf("widest legal snapshot with 50 waiting rows: %d bytes (cap %d)", len(b), MaxSnapshotBytes)
	if _, err := DecodeSnapshot(b, s.CoreBuild); err != nil {
		t.Fatalf("widest legal waiting snapshot is not decodable: %v", err)
	}
}

func TestConfiguredSnapshotWorstCaseFits512KiB(t *testing.T) {
	for _, text := range []string{strings.Repeat("<", 256), strings.Repeat(">", 256), strings.Repeat("&", 256), strings.Repeat("\u2028", 85) + "<", strings.Repeat("\u2029", 85) + "&", strings.Repeat("界", 85) + ">"} {
		s := maxConfiguredSnapshot(t)
		for i := range s.Providers {
			s.Providers[i].Name = text
		}
		for i := range s.RecentRequests {
			s.RecentRequests[i].UpstreamModel = text
		}
		b, err := marshalSnapshot(s)
		if err != nil || len(b) > MaxSnapshotBytes {
			t.Fatal("capacity", len(b), err)
		}
		got, err := DecodeSnapshot(b, s.CoreBuild)
		if err != nil || !reflect.DeepEqual(got, s) {
			t.Fatal("lost rows/fields", err)
		}
		if len(got.Sessions) != 100 || len(got.RecentRequests) != 50 || len(got.Selections) != 16 || len(got.Providers) != 8 {
			t.Fatal("rows dropped")
		}
		t.Log("real JSON bytes", len(b))
	}
}
func TestConfiguredSnapshotLegacyCommonBudget(t *testing.T) {
	s := maxConfiguredSnapshot(t)
	b, _ := json.Marshal(s)
	var o map[string]json.RawMessage
	json.Unmarshal(b, &o)
	for _, k := range []string{"registry", "legacy_settings", "configured", "routing_mode"} {
		if o[k] != nil {
			t.Fatal("old section", k)
		}
	}
}
