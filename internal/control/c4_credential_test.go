package control

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestC4CredentialStateDecode(t *testing.T) {
	for _, state := range []string{"not_checked", "locally_available", "unavailable", "missing"} {
		t.Run(state, func(t *testing.T) {
			var raw map[string]any
			if err := json.Unmarshal([]byte(hotSnapshotJSON), &raw); err != nil {
				t.Fatal(err)
			}
			provider := raw["providers"].([]any)[0].(map[string]any)
			want := state
			if state == "missing" {
				want = "not_checked"
			} else {
				provider["credential_state"] = state
			}
			provider["credential_key"] = "C4_PRIVATE_KEY"
			provider["credential_ref"] = "C4_PRIVATE_REF"
			wire, _ := json.Marshal(raw)
			s, err := DecodeSnapshot(wire, CoreBuild{Version: "dev", Commit: "none"})
			if err != nil {
				t.Fatal(err)
			}
			wire, _ = json.Marshal(s)
			if !strings.Contains(string(wire), `"credential_state":"`+want+`"`) || strings.Contains(string(wire), "C4_PRIVATE") {
				t.Fatalf("state not projected/defaulted or private additive retained: %s", wire)
			}
		})
	}
}

func TestC4CredentialStateOpenAPIContract(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	provider := schemas["ProviderConfig"]
	field := provider["properties"].(map[string]any)["credential_state"].(map[string]any)
	if field["type"] != "string" || field["default"] != "not_checked" || !reflect.DeepEqual(field["enum"], []any{"not_checked", "locally_available", "unavailable"}) {
		t.Fatal("credential state contract differs", field)
	}
	for _, key := range provider["required"].([]any) {
		if key == "credential_state" {
			t.Fatal("old v3 must remain valid")
		}
	}
}

func TestC4CredentialStateRejectsInvalidKnownField(t *testing.T) {
	for _, invalid := range []any{"", "not_required", "C4_PRIVATE_STATE", nil, true, 1, []any{}, map[string]any{}} {
		var raw map[string]any
		_ = json.Unmarshal([]byte(hotSnapshotJSON), &raw)
		raw["providers"].([]any)[0].(map[string]any)["credential_state"] = invalid
		wire, _ := json.Marshal(raw)
		if _, err := DecodeSnapshot(wire, CoreBuild{Version: "dev", Commit: "none"}); err == nil || strings.Contains(err.Error(), "C4_PRIVATE") {
			t.Fatalf("invalid known credential_state accepted or echoed: %T", invalid)
		}
	}
}
