package control

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// Final contract has one canonical listener grammar, not a legacy-mode branch.
func TestAPI2LegacyListenerMatchesOldConfigValidator(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:08787", "127.0.0.1:+8787", "127.0.0.1:+08787", "127.0.0.1:" + strings.Repeat("0", 40) + "8787", "127.0.0.1:", "127.0.0.1: 8787", "127.0.0.1:0x2253", "127.0.0.1:8787x", "127.0.0.1:1023", "127.0.0.1:65536", "127.0.0.1:-8787", "[127.0.0.1]:+08787", "localhost:8787", "127.0.0.2:8787", "[::1]:8787", "127.0.0.1:8787\n"} {
		s := staticSnapshot()
		s.Settings.DataAddr = addr
		review9Reject(t, s)
	}
	for _, addr := range []string{"127.0.0.1:1024", "127.0.0.1:65535"} {
		s := staticSnapshot()
		s.Settings.DataAddr = addr
		b, _ := json.Marshal(s)
		if _, err := DecodeSnapshot(b, s.CoreBuild); err != nil {
			t.Fatal(err)
		}
	}
}
func normalizeControlFixture(s *Snapshot) { // Controlled fixture only; never used to repair input.
	for i := range s.Sessions {
		r := &s.Sessions[i]
		if r.SessionHash == "" {
			r.SessionHash = strings.Repeat("b", 64)
		}
		if r.Endpoint == "" {
			r.Endpoint = "historical"
		}
		if r.Provider == "" {
			r.Provider = "gone"
		}
	}
	for i := range s.RecentRequests {
		r := &s.RecentRequests[i]
		if r.RequestID == "" {
			r.RequestID = strings.Repeat("c", 32)
		}
		if r.SessionHash == "" {
			r.SessionHash = strings.Repeat("b", 64)
		}
		if r.Endpoint == "" {
			r.Endpoint = "historical"
		}
		if r.Provider == "" {
			r.Provider = "gone"
		}
		if r.UpstreamModel == "" {
			r.UpstreamModel = "example/model:v1"
		}
		if r.Turn == "" {
			r.Turn = "new_turn"
		}
		if r.Decision == "" {
			r.Decision = "new_session"
		}
		if r.SelectionGeneration == "" {
			r.SelectionGeneration = "1"
		}
		if r.Status == "" {
			r.Status = "completed"
		}
	}
}
func TestAPI2ConfiguredGraphIntegrity(t *testing.T) {
	// C-D9 declarations are independent of effective upstream limits.
	for _, change := range []func(*Snapshot){func(s *Snapshot) { s.Endpoints[0].Upstreams[0].Provider = "missing" }, func(s *Snapshot) { s.Endpoints[0].Upstreams[0].Model = "missing" }, func(s *Snapshot) { s.Selections[0].Current = "missing" }, func(s *Snapshot) { s.Endpoints[0].OutputLimit = s.Endpoints[0].ContextLimit + 1 }, func(s *Snapshot) { s.Providers[0].Models[0].OutputLimit = 9000 }, func(s *Snapshot) { s.Providers = append(s.Providers, s.Providers[0]) }, func(s *Snapshot) { s.Selections = append(s.Selections, s.Selections[0]) }} {
		s := review9ConfiguredSnapshot()
		change(&s)
		review9Reject(t, s)
	}
}
func TestAPI2SequenceInt64Boundary(t *testing.T) {
	for _, v := range []string{"9223372036854775808", "01", "-1", "1e0"} {
		s := staticSnapshot()
		s.Sequence = v
		review9Reject(t, s)
	}
}
func TestAPI2WholeLargestRoundtrip(t *testing.T) {
	s := maxConfiguredSnapshot(t)
	b, _ := json.Marshal(s)
	got, err := DecodeSnapshot(b, s.CoreBuild)
	if err != nil || !reflect.DeepEqual(got, s) {
		t.Fatal("roundtrip", err)
	}
}
func TestAPI2KnownMetadataBounds(t *testing.T) {
	for _, change := range []func(*Snapshot){func(s *Snapshot) { s.ConfigRevision = "not-a-hash" }, func(s *Snapshot) { s.Sessions[0].SessionHash = "not-a-hash" }, func(s *Snapshot) { s.Sessions[0].Provider = "PRIVATE" }, func(s *Snapshot) { s.RecentRequests[0].Status = "PRIVATE_SENTINEL" }, func(s *Snapshot) { s.RecentRequests[0].Decision = "PRIVATE_SENTINEL" }, func(s *Snapshot) { s.Sessions[0].InflightRequests = -1 }, func(s *Snapshot) { s.RecentRequests = append(s.RecentRequests, s.RecentRequests[0]) }, func(s *Snapshot) { s.UsageTodayUTC.Providers[0].CacheHitRate = ptr(1.01) }} {
		s := maxConfiguredSnapshot(t)
		change(&s)
		review9Reject(t, s)
	}
}
func TestAPI2FrozenHistoricalProvenance(t *testing.T) {
	s := review9ConfiguredSnapshot()
	s.Sessions[0].Endpoint = "deleted-endpoint"
	s.Sessions[0].Provider = "deleted-provider"
	s.RecentRequests[0].Endpoint = "deleted-endpoint"
	s.RecentRequests[0].Provider = "deleted-provider"
	b, _ := json.Marshal(s)
	got, err := DecodeSnapshot(b, s.CoreBuild)
	if err != nil || !reflect.DeepEqual(got, s) {
		t.Fatal("history inferred from current graph", err)
	}
}
func TestAPI2NormalizeControlledFixture(t *testing.T) {
	for _, g := range []string{"0", "01", "-1", "1e0", "9223372036854775808"} {
		s := review9ConfiguredSnapshot()
		s.RecentRequests[0].SelectionGeneration = g
		review9Reject(t, s)
	}
}
func TestAPI2LegacyMetadataDomain(t *testing.T) {
	s := staticSnapshot()
	for _, value := range []any{s, Status{}, Settings{}, RoutingSession{}, RoutingRequest{}, UsageToday{}} {
		typ := reflect.TypeOf(value)
		for i := 0; i < typ.NumField(); i++ {
			if typ.Field(i).Tag.Get("json") == "-" {
				t.Fatal("dormant DTO field remains", typ.Name(), typ.Field(i).Name)
			}
		}
	}
	b, _ := json.Marshal(s)
	if strings.Contains(string(b), "registry") || strings.Contains(string(b), "legacy_settings") {
		t.Fatal("compile-only fields on wire")
	}
	if _, err := DecodeSnapshot(b, s.CoreBuild); err != nil {
		t.Fatal(err)
	}
}
