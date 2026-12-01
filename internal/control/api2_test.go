package control

import (
	"encoding/json"
	"testing"
)

func TestAPI2EnvelopeRequiresModeAndSources(t *testing.T) {
	if APIVersion != 3 || snapshotPath != "/api/v3/snapshot" || eventsPath != "/api/v3/events" {
		t.Fatal("API identity")
	}
	raw, _ := json.Marshal(staticSnapshot())
	var o map[string]json.RawMessage
	json.Unmarshal(raw, &o)
	for _, k := range []string{"providers", "endpoints", "selections", "sessions", "recent_requests"} {
		if o[k] == nil {
			t.Fatal("missing", k)
		}
	}
	for _, k := range []string{"registry", "configured", "routing_mode", "legacy_settings"} {
		if o[k] != nil {
			t.Fatal("old wire", k)
		}
	}
}
func TestAPI2GenerationPrecision(t *testing.T) {
	s := review9ConfiguredSnapshot()
	s.Selections[0].Generation = "9223372036854775807"
	s.RecentRequests[0].SelectionGeneration = "9223372036854775807"
	raw, _ := json.Marshal(s)
	got, err := DecodeSnapshot(raw, s.CoreBuild)
	if err != nil || got.Selections[0].Generation != s.Selections[0].Generation || got.RecentRequests[0].SelectionGeneration != s.RecentRequests[0].SelectionGeneration {
		t.Fatal("precision", err)
	}
}
func TestAPI2GoDecoderRequiresNewEnvelope(t *testing.T) {
	s := staticSnapshot()
	raw, _ := json.Marshal(s)
	var o map[string]json.RawMessage
	json.Unmarshal(raw, &o)
	for _, k := range []string{"providers", "endpoints", "selections"} {
		keep := o[k]
		delete(o, k)
		b, _ := json.Marshal(o)
		if _, err := DecodeSnapshot(b, s.CoreBuild); err == nil {
			t.Fatal("missing accepted", k)
		}
		o[k] = keep
	}
	s.APIVersion = 1
	raw, _ = json.Marshal(s)
	if _, err := DecodeSnapshot(raw, s.CoreBuild); err == nil || err.Error() != "control_api_incompatible" {
		t.Fatal("old API accepted")
	}
}
func TestAPI2ConfiguredKnownFields(t *testing.T) {
	checkKnownSnapshotFields(t, review9ConfiguredSnapshot())
}
