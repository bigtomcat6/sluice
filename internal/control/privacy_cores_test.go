package control

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/privacy"
)

func TestPrivacyCoresHeaderIsExact(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []string
		want   bool
	}{
		{"missing", nil, false},
		{"exact", []string{PrivacyCoresValue}, true},
		{"wrong value", []string{"0"}, false},
		{"empty", []string{""}, false},
		{"duplicate", []string{"1", "1"}, false},
		{"comma joined", []string{"1, 1"}, false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/api/v3/privacy", nil)
		for _, value := range tc.values {
			r.Header.Add(PrivacyCoresHeader, value)
		}
		if got := PrivacyCoresRequested(r); got != tc.want {
			t.Fatalf("%s: PrivacyCoresRequested = %t, want %t", tc.name, got, tc.want)
		}
	}
	if PrivacyCoresRequested(nil) {
		t.Fatal("nil request opted in")
	}
	// The fixed header name is part of the contract; an alias is not an opt-in.
	r := httptest.NewRequest(http.MethodGet, "/api/v3/privacy", nil)
	r.Header.Set("X-ModelRouter-Privacy-Core", PrivacyCoresValue)
	if PrivacyCoresRequested(r) {
		t.Fatal("alias header opted in")
	}
}

func TestPrivacyCoresOpenAPIContract(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal("schemas parse")
	}
	settings := schemas["PrivacySettings"]
	settingsProperties, _ := settings["properties"].(map[string]any)
	cores, ok := settingsProperties["model_cores"].(map[string]any)
	if !ok {
		t.Fatal("PrivacySettings.model_cores is missing")
	}
	if cores["type"] != "string" || cores["default"] != "all" {
		t.Fatalf("PrivacySettings.model_cores = %v", cores)
	}
	values, _ := cores["enum"].([]any)
	if len(values) != 2 || values[0] != "all" || values[1] != "efficiency" {
		t.Fatalf("PrivacySettings.model_cores enum = %v", cores["enum"])
	}
	if schemaStrings(settings["required"])["model_cores"] {
		t.Fatal("model_cores must stay optional so all is omitted")
	}
	description, _ := cores["description"].(string)
	for _, want := range []string{PrivacyCoresHeader + ": 1", "only efficiency", "older Core"} {
		if !strings.Contains(description, want) {
			t.Fatalf("model_cores description missing %q: %s", want, description)
		}
	}

	input := schemas["PrivacySettingsInput"]
	inputProperties, _ := input["properties"].(map[string]any)
	inputCores, ok := inputProperties["model_cores"].(map[string]any)
	if !ok {
		t.Fatal("PrivacySettingsInput.model_cores is missing")
	}
	if schemaStrings(input["required"])["model_cores"] {
		t.Fatal("model_cores must be optional in the request projection")
	}
	inputDescription, _ := inputCores["description"].(string)
	if !strings.Contains(inputDescription, "Omission retains") || !strings.Contains(inputDescription, "explicit all clears") {
		t.Fatalf("model_cores input description missing inheritance: %s", inputDescription)
	}

	status := schemas["PrivacyModelStatus"]
	statusProperties, _ := status["properties"].(map[string]any)
	for _, name := range []string{"cores", "efficiency_cores"} {
		property, ok := statusProperties[name].(map[string]any)
		if !ok {
			t.Fatalf("PrivacyModelStatus.%s is missing", name)
		}
		if property["type"] != "integer" || property["minimum"] != float64(0) {
			t.Fatalf("PrivacyModelStatus.%s = %v", name, property)
		}
		if schemaStrings(status["required"])[name] {
			t.Fatalf("PrivacyModelStatus.%s must be optional for legacy clients", name)
		}
		description, _ := property["description"].(string)
		if !strings.Contains(description, PrivacyCoresHeader+": 1") {
			t.Fatalf("PrivacyModelStatus.%s must name the %s: 1 opt-in", name, PrivacyCoresHeader)
		}
	}
	if !strings.Contains(fmtAny(statusProperties["efficiency_cores"]), "privacy-filter-q8 always reports 0") ||
		!strings.Contains(fmtAny(statusProperties["cores"]), "privacy-filter-q8 always reports paired 0") {
		t.Fatal("status core facts must describe the Privacy Filter 0/0 role")
	}
	// No third capability flag is introduced: the header alone negotiates.
	for name := range statusProperties {
		if name == "cores_supported" || name == "efficiency_cores_supported" || name == "cores_wire_version" {
			t.Fatalf("unexpected capability field %q", name)
		}
	}
}

func fmtAny(value any) string {
	if property, ok := value.(map[string]any); ok {
		description, _ := property["description"].(string)
		return description
	}
	return ""
}

// legacyStrictSettingsFields is the pre-task model-status/settings allowlist an
// older strict privacy v2 client understands. A non-opted response must not
// exceed it, including the nested models map and a bare model-operation status.
func legacyStrictSettingsFields(t *testing.T, raw []byte) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("legacy strict decoder rejected document: %v", err)
	}
	for _, name := range []string{"model_cores", "cores", "efficiency_cores"} {
		if _, present := fields[name]; present {
			t.Fatalf("legacy document leaked %s: %s", name, raw)
		}
	}
}

func TestPrivacyCoresLegacyShapeIsStrict(t *testing.T) {
	// The base settings object from the pre-task wire already has the closed
	// field set; adding model_cores must not change the legacy response when
	// all is selected or when the request did not opt in.
	all, err := privacy.DecodeSettings([]byte(`{"enabled":false,"secrets":true,"personal":false,"categories":{},"words":[],"words_any_case":false,"rules":[],"actions":{},"allow":[],"preserve_format":false,"model_enabled":false,"model_id":"astrlink-guard","unmasked_providers":[]}`))
	if err != nil {
		t.Fatal("legacy settings decode")
	}
	if all.ModelCores != "" || all.EffectiveModelCores() != privacy.ModelCoresAll {
		t.Fatalf("legacy settings mode = %q/%q", all.ModelCores, all.EffectiveModelCores())
	}
	raw, err := json.Marshal(all)
	if err != nil {
		t.Fatal("legacy settings marshal")
	}
	if bytes.Contains(raw, []byte(`"model_cores"`)) {
		t.Fatalf("all leaked model_cores: %s", raw)
	}
	legacyStrictSettingsFields(t, raw)

	status := privacy.ModelStatus{ModelID: privacy.ModelPrivacyFilter, Supported: true}
	raw, err = json.Marshal(status)
	if err != nil {
		t.Fatal("legacy status marshal")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal("legacy status decode")
	}
	for _, name := range []string{"cores", "efficiency_cores"} {
		if _, present := fields[name]; present {
			t.Fatalf("legacy status leaked %s: %s", name, raw)
		}
	}

	negotiated := status.WithCoreCounts(8, 6)
	raw, err = json.Marshal(negotiated)
	if err != nil {
		t.Fatal("negotiated status marshal")
	}
	if !bytes.Contains(raw, []byte(`"cores":0`)) || !bytes.Contains(raw, []byte(`"efficiency_cores":0`)) {
		t.Fatalf("privacy filter did not report paired 0/0: %s", raw)
	}
}
