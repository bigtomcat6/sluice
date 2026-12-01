package control

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func TestC1V3Routes(t *testing.T) {
	h := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, authorized("GET", "/api/v3/snapshot", testToken))
	if w.Code != 200 {
		t.Fatalf("v3 route=%d", w.Code)
	}
	if selectionEndpoint("/api/v3/endpoints/build/selection") != "build" {
		t.Fatal("v3 selection route missing")
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, authorized("GET", "/api/v2/snapshot", testToken))
	if w.Code != 404 {
		t.Fatal("retired v2 route served")
	}
}

func TestC1V3EmptyAndUnassignedSnapshot(t *testing.T) {
	s := staticSnapshot()
	s.APIVersion = 3
	s.Providers = []ProviderConfig{}
	s.Endpoints = []EndpointConfig{}
	s.Selections = []SelectionSummary{}
	raw, _ := json.Marshal(s)
	if _, err := DecodeSnapshot(raw, s.CoreBuild); err != nil {
		t.Fatalf("empty v3: %v", err)
	}
	var o map[string]any
	_ = json.Unmarshal(raw, &o)
	o["endpoints"] = []any{map[string]any{"id": "build", "default": "", "models": []string{"small"}, "model": "small", "upstreams": []any{}, "context_limit": 500, "output_limit": 100}}
	o["selections"] = []any{map[string]any{"endpoint": "build", "current": nil, "default": nil, "generation": "", "selected_at": "", "reset_from": nil, "finishing_sessions": map[string]int{}}}
	raw, _ = json.Marshal(o)
	got, err := DecodeSnapshot(raw, s.CoreBuild)
	if err != nil {
		t.Fatalf("unassigned v3: %v", err)
	}
	roundtrip, _ := json.Marshal(got)
	_ = json.Unmarshal(roundtrip, &o)
	selection := o["selections"].([]any)[0].(map[string]any)
	if selection["current"] != nil || selection["default"] != nil {
		t.Fatal("absence must serialize as null")
	}
}
