package control

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"sluice/internal/privacy"
)

func TestPrivacyControlStrictDecode(t *testing.T) {
	for i, raw := range []string{`{}`, `null`, `{"base_revision":"r","text":null}`, `{"base_revision":"r","text":5}`, `{"base_revision":"r","text":"x","Text":"y"}`, `{"base_revision":"r","text":"x","text":"y"}`, `{"base_revision":"r","te\u0078t":"x","text":"y"}`, `{"base_revision":"r","text":"x","settings":null}`, `{"base_revision":"r","text":"x"} {}`, "{\"base_revision\":\"r\",\"text\":\"\xff\"}", `{"base_revision":"r","text":"x","extra":` + strings.Repeat("[", 65) + `0` + strings.Repeat("]", 65) + `}`} {
		if _, err := DecodePrivacyPreview([]byte(raw)); err == nil {
			t.Errorf("case=%d accepted", i)
		}
	}
	raw, _ := json.Marshal(privacy.PreviewRequest{BaseRevision: "r", Text: strings.Repeat("x", 16<<10)})
	if _, err := DecodePrivacyPreview(raw); err != nil {
		t.Fatal("boundary text rejected")
	}
	raw, _ = json.Marshal(privacy.PreviewRequest{BaseRevision: "r", Text: strings.Repeat("x", (16<<10)+1)})
	if _, err := DecodePrivacyPreview(raw); err == nil {
		t.Fatal("oversized text accepted")
	}
	for i, raw := range []string{`{}`, `{"hit_id":null}`, `{"hit_id":"a/b"}`, `{"hit_id":"a","hit_id":"b"}`, `{"hit_id":"a","placeholder":"b"}`, `{"Hit_ID":"a"}`, `{"hit_id":"` + strings.Repeat("a", 129) + `"}`} {
		if _, err := DecodePrivacyReveal([]byte(raw)); err == nil {
			t.Errorf("reveal case=%d accepted", i)
		}
	}
	for i, raw := range []string{`null`, `[]`, `{"x":1}`, `{} {}`} {
		if DecodePrivacyEmpty([]byte(raw)) == nil {
			t.Errorf("empty case=%d accepted", i)
		}
	}
}

func controlMediaSettingsJSON(t *testing.T, allow *bool) []byte {
	t.Helper()
	settings := privacy.Settings{
		Secrets:            true,
		Categories:         map[string]bool{},
		Words:              []string{},
		Rules:              []privacy.Rule{},
		Actions:            map[string]string{},
		Allow:              []string{},
		ModelEngine:        privacy.ModelEngineGo,
		ModelEngineThreads: privacy.DefaultModelEngineThreads,
		UnmaskedProviders:  []string{},
	}
	if allow != nil {
		settings.AllowOpaqueMedia = *allow
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal("marshal control media settings")
	}
	if allow != nil {
		return raw
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal("decode control media settings")
	}
	delete(fields, "allow_opaque_media")
	raw, err = json.Marshal(fields)
	if err != nil {
		t.Fatal("marshal legacy control media settings")
	}
	return raw
}

func controlUpdateJSON(t *testing.T, revision string, settings []byte) []byte {
	t.Helper()
	base, err := json.Marshal(revision)
	if err != nil {
		t.Fatal("marshal control revision")
	}
	out := make([]byte, 0, len(base)+len(settings)+32)
	out = append(out, `{"base_revision":`...)
	out = append(out, base...)
	out = append(out, `,"settings":`...)
	out = append(out, settings...)
	out = append(out, '}')
	return out
}

// schemaRequiresPresent checks the schema's required-name contract against one
// decoded settings object. It intentionally does not replace the strict Go
// decoder; it proves the published request/response presence boundary.
func schemaRequiresPresent(schema map[string]any, value map[string]any) bool {
	required := schemaStrings(schema["required"])
	for name := range required {
		if _, present := value[name]; !present {
			return false
		}
	}
	return true
}

func TestMediaPrivacyControlContract(t *testing.T) {
	t.Run("OpenAPI declares the additive boolean", func(t *testing.T) {
		schemas, err := parseOpenAPISchemas(readOpenAPI(t))
		if err != nil {
			t.Fatal("schemas parse")
		}
		schema := schemas["PrivacySettings"]
		properties, ok := schema["properties"].(map[string]any)
		if !ok {
			t.Fatal("PrivacySettings has no properties")
		}
		property, ok := properties["allow_opaque_media"].(map[string]any)
		if !ok || property["type"] != "boolean" {
			t.Fatalf("allow_opaque_media property = %v", property)
		}
		if property["default"] != false {
			t.Fatalf("allow_opaque_media default = %v, want false", property["default"])
		}
		required := schemaStrings(schema["required"])
		if !required["allow_opaque_media"] {
			t.Fatal("allow_opaque_media is not required in the response document")
		}

		input := schemas["PrivacySettingsInput"]
		inputProperties, ok := input["properties"].(map[string]any)
		if !ok {
			t.Fatal("PrivacySettingsInput has no properties")
		}
		if _, ok := inputProperties["allow_opaque_media"].(map[string]any); !ok {
			t.Fatal("PrivacySettingsInput does not declare allow_opaque_media")
		}
		if schemaStrings(input["required"])["allow_opaque_media"] {
			t.Fatal("allow_opaque_media is required in request input")
		}
		if input["additionalProperties"] != false {
			t.Fatal("PrivacySettingsInput is not a closed object")
		}
		for _, name := range []string{"PrivacyUpdateRequest", "PrivacyPreviewRequest"} {
			request, ok := schemas[name]
			if !ok {
				t.Fatalf("%s missing", name)
			}
			requestProperties, _ := request["properties"].(map[string]any)
			settings, _ := requestProperties["settings"].(map[string]any)
			if settings["$ref"] != "#/components/schemas/PrivacySettingsInput" {
				t.Fatalf("%s.settings ref = %v", name, settings["$ref"])
			}
		}
	})

	t.Run("legacy request omits the bool while a response may not", func(t *testing.T) {
		schemas, err := parseOpenAPISchemas(readOpenAPI(t))
		if err != nil {
			t.Fatal("schemas parse")
		}
		var legacy map[string]any
		if err := json.Unmarshal(controlMediaSettingsJSON(t, nil), &legacy); err != nil {
			t.Fatal("legacy settings fixture")
		}
		if !schemaRequiresPresent(schemas["PrivacySettingsInput"], legacy) {
			t.Fatal("legacy settings do not satisfy the request projection")
		}
		if schemaRequiresPresent(schemas["PrivacySettings"], legacy) {
			t.Fatal("a response settings object without allow_opaque_media satisfied the response schema")
		}
	})

	t.Run("update accepts omission as false and preserves explicit values", func(t *testing.T) {
		legacy, err := privacy.DecodeUpdateRequest(controlUpdateJSON(t, "rev", controlMediaSettingsJSON(t, nil)))
		if err != nil {
			t.Fatalf("legacy update rejected: %v", err)
		}
		if legacy.Settings.AllowOpaqueMedia {
			t.Fatal("omitted update field granted media permission")
		}
		for _, allow := range []bool{true, false} {
			allow := allow
			req, err := privacy.DecodeUpdateRequest(controlUpdateJSON(t, "rev", controlMediaSettingsJSON(t, &allow)))
			if err != nil {
				t.Fatalf("allow=%t update rejected: %v", allow, err)
			}
			if req.Settings.AllowOpaqueMedia != allow {
				t.Fatalf("allow=%t decoded as %t", allow, req.Settings.AllowOpaqueMedia)
			}
		}
	})

	t.Run("update rejects malformed values and same-named envelope keys", func(t *testing.T) {
		valid := controlMediaSettingsJSON(t, func() *bool { denied := false; return &denied }())
		cases := []struct {
			name string
			raw  []byte
		}{
			{"null", controlUpdateJSON(t, "rev", bytes.Replace(valid, []byte(`"allow_opaque_media":false`), []byte(`"allow_opaque_media":null`), 1))},
			{"number", controlUpdateJSON(t, "rev", bytes.Replace(valid, []byte(`"allow_opaque_media":false`), []byte(`"allow_opaque_media":1`), 1))},
			{"string", controlUpdateJSON(t, "rev", bytes.Replace(valid, []byte(`"allow_opaque_media":false`), []byte(`"allow_opaque_media":"true"`), 1))},
			{"duplicate", controlUpdateJSON(t, "rev", []byte(strings.TrimSuffix(string(valid), "}")+`,"allow_opaque_media":false}`))},
			{"case variant", controlUpdateJSON(t, "rev", bytes.Replace(valid, []byte(`"allow_opaque_media"`), []byte(`"Allow_Opaque_Media"`), 1))},
			{"unknown extra", controlUpdateJSON(t, "rev", []byte(strings.TrimSuffix(string(controlMediaSettingsJSON(t, nil)), "}")+`,"extra":true}`))},
			{"top-level permission", []byte(`{"base_revision":"rev","allow_opaque_media":true,"settings":` + string(controlMediaSettingsJSON(t, nil)) + `}`)},
		}
		for _, tc := range cases {
			if _, err := privacy.DecodeUpdateRequest(tc.raw); err == nil || privacy.StatusCode(err) != http.StatusBadRequest {
				t.Fatalf("%s: err = %v, want 400", tc.name, err)
			}
		}
	})

	t.Run("preview follows the same settings boundary", func(t *testing.T) {
		allowed := controlMediaSettingsJSON(t, func() *bool { value := true; return &value }())
		preview, err := DecodePrivacyPreview([]byte(`{"base_revision":"rev","text":"synthetic","settings":` + string(allowed) + `}`))
		if err != nil || preview.Settings == nil || !preview.Settings.AllowOpaqueMedia {
			t.Fatalf("preview explicit true: err=%v settings=%+v", err, preview.Settings)
		}
		legacy, err := DecodePrivacyPreview([]byte(`{"base_revision":"rev","text":"synthetic","settings":` + string(controlMediaSettingsJSON(t, nil)) + `}`))
		if err != nil || legacy.Settings == nil || legacy.Settings.AllowOpaqueMedia {
			t.Fatalf("preview legacy omission: err=%v settings=%+v", err, legacy.Settings)
		}
		for i, raw := range []string{
			`{"base_revision":"rev","text":"synthetic","settings":null}`,
			`{"base_revision":"rev","text":"synthetic","allow_opaque_media":true}`,
			`{"base_revision":"rev","text":"synthetic","settings":` + strings.Replace(string(allowed), `"allow_opaque_media":true`, `"allow_opaque_media":null`, 1) + `}`,
		} {
			if _, err := DecodePrivacyPreview([]byte(raw)); err == nil {
				t.Fatalf("preview case=%d accepted malformed media permission", i)
			}
		}
	})

	t.Run("route spelling and query remain strict", func(t *testing.T) {
		if path, methods := PrivacyRoute("/api/v3/privacy"); path != "/api/v3/privacy" || methods != "GET, PUT" {
			t.Fatalf("privacy route = %q/%q", path, methods)
		}
		for _, uri := range []string{
			"/api/v3/privacy/",
			"/api/v3/privacy?allow_opaque_media=true",
			"/api/v3/privacy?ALLOW_OPAQUE_MEDIA=true",
			"/api/v3/privacy?allow_opaque_media=true&allow_opaque_media=false",
		} {
			if path, methods := PrivacyRoute(uri); path != "" || methods != "" {
				t.Fatalf("route %q accepted as %q/%q", uri, path, methods)
			}
		}
	})
}

func TestModelEnginePrivacyControlContract(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal("schemas parse")
	}
	t.Run("OpenAPI declares the additive engine fields", func(t *testing.T) {
		settings := schemas["PrivacySettings"]
		required := schemaStrings(settings["required"])
		// model_engine and model_engine_threads are optional on the wire: they
		// carry omitempty in the Go DTO and are emitted only when the request
		// opts in with X-ModelRouter-Privacy-Wire: 1. The response schema must
		// reflect that negotiated optionality so TestOpenAPIMatchesDTO stays
		// consistent with the actual serialized shape.
		for _, name := range []string{"model_engine", "model_engine_threads"} {
			if required[name] {
				t.Fatalf("PrivacySettings.%s must be optional in the response document", name)
			}
			property, ok := settings["properties"].(map[string]any)[name].(map[string]any)
			if !ok {
				t.Fatalf("PrivacySettings.%s is missing", name)
			}
			if name == "model_engine" {
				if property["type"] != "string" || property["default"] != "ort" {
					t.Fatalf("PrivacySettings.%s = %v", name, property)
				}
				values, _ := property["enum"].([]any)
				if len(values) != 2 || values[0] != "go" || values[1] != "ort" {
					t.Fatalf("PrivacySettings.%s enum = %v", name, property["enum"])
				}
			} else if property["type"] != "integer" || property["minimum"] != float64(1) ||
				property["maximum"] != float64(4) || property["default"] != float64(2) {
				t.Fatalf("PrivacySettings.%s = %v", name, property)
			}
		}
		input := schemas["PrivacySettingsInput"]
		inputRequired := schemaStrings(input["required"])
		for _, name := range []string{"model_engine", "model_engine_threads"} {
			if inputRequired[name] {
				t.Fatalf("PrivacySettingsInput.%s must be optional", name)
			}
			if _, ok := input["properties"].(map[string]any)[name].(map[string]any); !ok {
				t.Fatalf("PrivacySettingsInput.%s is missing", name)
			}
		}
		threads := input["properties"].(map[string]any)["model_engine_threads"].(map[string]any)
		if threads["minimum"] != float64(0) {
			t.Fatalf("PrivacySettingsInput.model_engine_threads minimum = %v", threads["minimum"])
		}

		// The document flags and actual identity are negotiated by the same
		// versioned request header, so they stay optional in the schema and name
		// their opt-in in the description.
		document := schemas["PrivacyDocument"]
		documentRequired := schemaStrings(document["required"])
		documentProperties, _ := document["properties"].(map[string]any)
		for _, name := range []string{"model_engine_ort_supported", "privacy_wire_version"} {
			if documentRequired[name] {
				t.Fatalf("PrivacyDocument.%s must be optional", name)
			}
			property, ok := documentProperties[name].(map[string]any)
			description, _ := property["description"].(string)
			if !ok || !strings.Contains(description, PrivacyWireHeader+": 1") {
				t.Fatalf("PrivacyDocument.%s must document the %s: 1 opt-in", name, PrivacyWireHeader)
			}
		}
		if wire := documentProperties["privacy_wire_version"].(map[string]any); wire["type"] != "integer" || wire["const"] != float64(privacy.PrivacyWireVersion) {
			t.Fatalf("PrivacyDocument.privacy_wire_version = %v", wire)
		}
		recordProperties, _ := schemas["PrivacyRecord"]["properties"].(map[string]any)
		actual, ok := recordProperties["actual_model_artifact"].(map[string]any)
		actualDescription, _ := actual["description"].(string)
		if !ok || !strings.Contains(actualDescription, PrivacyWireHeader+": 1") {
			t.Fatalf("PrivacyRecord.actual_model_artifact must document the %s: 1 opt-in", PrivacyWireHeader)
		}
		identityProperties, _ := schemas["PrivacyModelIdentity"]["properties"].(map[string]any)
		if _, ok := identityProperties["engine"].(map[string]any); !ok {
			t.Fatal("PrivacyModelIdentity.engine is missing")
		}
	})

	t.Run("legacy omission reads as go and two threads", func(t *testing.T) {
		raw := controlMediaSettingsJSON(t, nil)
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal("decode legacy engine settings")
		}
		delete(fields, "model_engine")
		delete(fields, "model_engine_threads")
		legacy, err := json.Marshal(fields)
		if err != nil {
			t.Fatal("marshal legacy engine settings")
		}
		update, err := privacy.DecodeUpdateRequest(controlUpdateJSON(t, "revision", legacy))
		if err != nil {
			t.Fatalf("legacy engine update rejected: %v", err)
		}
		if update.Settings.ModelEngine != privacy.DefaultModelEngine ||
			update.Settings.ModelEngineThreads != privacy.DefaultModelEngineThreads {
			t.Fatalf("legacy engine update = %q/%d", update.Settings.ModelEngine, update.Settings.ModelEngineThreads)
		}
	})
}
