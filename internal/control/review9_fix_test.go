package control

import (
	"encoding/json"
	"strings"
	"testing"
)

func review9ConfiguredSnapshot() Snapshot {
	s := staticSnapshot()
	s.Sessions = []RoutingSession{{SessionHash: strings.Repeat("b", 64), Endpoint: "historical", Provider: "gone", CreatedAt: s.GeneratedAt, LastActivityAt: s.GeneratedAt}}
	s.RecentRequests = []RoutingRequest{{RequestID: strings.Repeat("c", 32), SessionHash: strings.Repeat("b", 64), Endpoint: "historical", Provider: "gone", UpstreamModel: "example/model:v1", Turn: "continuation", Decision: "turn_continuation", SelectionGeneration: "1", StartedAt: s.GeneratedAt, DispatchAt: ptr(s.GeneratedAt), Status: "completed", CommitState: "yes", Usage: Usage{State: ptr("missing")}}}
	s.Counts = Counts{ptr(int64(1)), ptr(int64(1))}
	s.UsageTodayUTC.Providers = []ProviderStats{{Provider: "gone", Requests: 1, UnknownUsageRequests: 1}}
	for i := range s.Sessions {
		s.Sessions[i].Model = "historical-model"
	}
	for i := range s.RecentRequests {
		s.RecentRequests[i].Model = "historical-model"
	}
	return s
}
func review9Reject(t *testing.T, s Snapshot) {
	t.Helper()
	b, _ := json.Marshal(s)
	if _, err := DecodeSnapshot(b, s.CoreBuild); err == nil || err.Error() != "control_snapshot_invalid" {
		t.Fatal("unsafe correct-type snapshot accepted", err)
	}
}
func review9Unavailable(s *Snapshot) {
	s.DataState = "unavailable"
	s.Sessions = []RoutingSession{}
	s.RecentRequests = []RoutingRequest{}
	s.Counts = Counts{}
	s.UsageTodayUTC = nil
	s.Truncated = Truncated{}
}
func TestAPI2NegativeKnownCorrectTypeMalicious(t *testing.T) {
	ids := []func(*Snapshot, string){func(s *Snapshot, v string) { s.Providers[0].ID = v }, func(s *Snapshot, v string) { s.Endpoints[0].ID = v }, func(s *Snapshot, v string) { s.Endpoints[0].Upstreams[0].Provider = v }, func(s *Snapshot, v string) { s.Selections[0].Current = v }, func(s *Snapshot, v string) { s.Sessions[0].Endpoint = v }, func(s *Snapshot, v string) { s.Sessions[0].Provider = v }, func(s *Snapshot, v string) { s.RecentRequests[0].Endpoint = v }, func(s *Snapshot, v string) { s.RecentRequests[0].Provider = v }}
	for _, change := range ids {
		for _, v := range []string{"", "synthetic\nspy", "synthetic\u0085spy", strings.Repeat("a", 65), "https://synthetic.invalid"} {
			s := review9ConfiguredSnapshot()
			change(&s, v)
			review9Reject(t, s)
		}
	}
	for _, change := range []func(*Snapshot, string){func(s *Snapshot, v string) { s.Providers[0].Name = v }, func(s *Snapshot, v string) { s.Providers[0].Models[0].ID = v }, func(s *Snapshot, v string) { s.RecentRequests[0].UpstreamModel = v }} {
		for _, v := range []string{"", "synthetic\nspy", "synthetic\x7fspy", "synthetic\u0085spy", strings.Repeat("a", 257)} {
			s := review9ConfiguredSnapshot()
			change(&s, v)
			review9Reject(t, s)
		}
	}
	for _, v := range []string{"/v1", "/api", "/control", "/healthz", "/a/b", "/A", "/" + strings.Repeat("a", 33), "/ep\n"} {
		s := review9ConfiguredSnapshot()
		s.Endpoints[0].ID = v
		review9Reject(t, s)
	}
	for _, v := range []string{"127.0.0.1:08787", "127.0.0.1:1023", "127.0.0.1:65536", "localhost:8787", "synthetic:spy@127.0.0.1:8787", "127.0.0.1:8787\n"} {
		s := review9ConfiguredSnapshot()
		s.Settings.DataAddr = v
		review9Reject(t, s)
	}
	s := review9ConfiguredSnapshot()
	s.Endpoints = append(s.Endpoints, s.Endpoints[0])
	s.Selections = append(s.Selections, s.Selections[0])
	review9Reject(t, s)
	s = review9ConfiguredSnapshot()
	s.Providers[0].CredentialSource = "PRIVATE_ENV_SENTINEL"
	review9Reject(t, s)
	s = review9ConfiguredSnapshot()
	s.Providers[0].Name = strings.Repeat("<", 256)
	s.RecentRequests[0].UpstreamModel = strings.Repeat("a", 240) + "/model:v1"
	b, _ := json.Marshal(s)
	if _, err := DecodeSnapshot(b, s.CoreBuild); err != nil {
		t.Fatal("legal text", err)
	}
}
func TestAPI2RootSourceFacts(t *testing.T) {
	for _, change := range []func(*Snapshot){func(s *Snapshot) { s.Sessions = review9ConfiguredSnapshot().Sessions }, func(s *Snapshot) { s.RecentRequests = review9ConfiguredSnapshot().RecentRequests }, func(s *Snapshot) { s.Counts.SessionsTotal = ptr(int64(0)) }, func(s *Snapshot) { s.Counts.RequestsRetainedTotal = ptr(int64(0)) }, func(s *Snapshot) { s.UsageTodayUTC = staticSnapshot().UsageTodayUTC }, func(s *Snapshot) { s.Truncated.Sessions = true }, func(s *Snapshot) { s.Truncated.Requests = true }} {
		s := review9ConfiguredSnapshot()
		review9Unavailable(&s)
		change(&s)
		review9Reject(t, s)
	}
	for _, ready := range []bool{false, true} {
		for _, degraded := range []bool{false, true} {
			s := review9ConfiguredSnapshot()
			review9Unavailable(&s)
			s.Status.Ready = ready
			s.Status.TelemetryDegraded = degraded
			b, _ := json.Marshal(s)
			if _, err := DecodeSnapshot(b, s.CoreBuild); err != nil {
				t.Fatal("readiness coupled to data/degradation", err)
			}
		}
	}
}
