package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
)

// The exported fragment must state the resolved capability flags for the
// current model, including false, and only text modalities. The capability
// switch is the global model override, so an explicit false must reach the
// client declaration rather than stay a router-internal filter.
func TestIntegrateOpenCodeCapabilityShapes(t *testing.T) {
	document := strings.Replace(c1Document,
		`{"id":"large","context_limit":1000,"output_limit":200}`,
		`{"id":"large","context_limit":1000,"output_limit":200,"capabilities":{"tools":false,"reasoning":true}}`, 1)
	path, state := c1Files(t, document)

	type v1Model struct {
		Name       string `json:"name"`
		ToolCall   *bool  `json:"tool_call"`
		Reasoning  *bool  `json:"reasoning"`
		Modalities struct {
			Input  []string `json:"input"`
			Output []string `json:"output"`
		} `json:"modalities"`
	}
	type v2Model struct {
		Capabilities struct {
			Tools     *bool    `json:"tools"`
			Input     []string `json:"input"`
			Output    []string `json:"output"`
			Reasoning struct {
				Supported *bool `json:"supported"`
			} `json:"reasoning"`
		} `json:"capabilities"`
	}

	decodeModel := func(t *testing.T, out, container, model string) map[string]json.RawMessage {
		t.Helper()
		var fragment map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &fragment); err != nil {
			t.Fatal(err)
		}
		var providers map[string]map[string]json.RawMessage
		if err := json.Unmarshal(fragment[container], &providers); err != nil {
			t.Fatal(err)
		}
		var models map[string]json.RawMessage
		if err := json.Unmarshal(providers["sluice"]["models"], &models); err != nil {
			t.Fatal(err)
		}
		raw, ok := models[model]
		if !ok {
			t.Fatalf("model %s missing: %s", model, out)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}
	modelRaw := func(t *testing.T, out, container, model string) []byte {
		t.Helper()
		blob, err := json.Marshal(decodeModel(t, out, container, model))
		if err != nil {
			t.Fatal(err)
		}
		return blob
	}

	code, out, stderr := c1CLI(path, state, "integrate", "opencode", "--print")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	var v1 v1Model
	if err := json.Unmarshal(modelRaw(t, out, "provider", "build"), &v1); err != nil {
		t.Fatal(err)
	}
	if v1.ToolCall == nil || *v1.ToolCall || v1.Reasoning == nil || !*v1.Reasoning {
		t.Fatalf("v1 capabilities: %+v", v1)
	}
	if len(v1.Modalities.Input) != 1 || v1.Modalities.Input[0] != "text" || len(v1.Modalities.Output) != 1 || v1.Modalities.Output[0] != "text" {
		t.Fatalf("v1 modalities: %+v", v1.Modalities)
	}
	v1Fields := decodeModel(t, out, "provider", "build")
	for _, key := range []string{"tool_call", "reasoning"} {
		if string(v1Fields[key]) != "true" && string(v1Fields[key]) != "false" {
			t.Fatalf("v1 %s must be explicit: %s", key, out)
		}
	}

	code, out, stderr = c1CLI(path, state, "integrate", "opencode", "--print", "--opencode-version", "2")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	var v2 v2Model
	if err := json.Unmarshal(modelRaw(t, out, "providers", "build"), &v2); err != nil {
		t.Fatal(err)
	}
	if v2.Capabilities.Tools == nil || *v2.Capabilities.Tools || v2.Capabilities.Reasoning.Supported == nil || !*v2.Capabilities.Reasoning.Supported {
		t.Fatalf("v2 capabilities: %+v", v2)
	}
	if v2Fields := decodeModel(t, out, "providers", "build"); string(v2Fields["reasoning"]) != "" {
		t.Fatalf("v2 reasoning must live under capabilities, not at model level: %s", out)
	}
	if len(v2.Capabilities.Input) != 1 || v2.Capabilities.Input[0] != "text" || len(v2.Capabilities.Output) != 1 || v2.Capabilities.Output[0] != "text" {
		t.Fatalf("v2 modalities: %+v", v2.Capabilities)
	}
	v2Fields := decodeModel(t, out, "providers", "build")
	if string(v2Fields["capabilities"]) == "" || strings.Contains(string(v2Fields["capabilities"]), "variants") {
		t.Fatalf("v2 capabilities shape: %s", out)
	}

	before, err := os.ReadFile(filepath.Join(state, "router.json"))
	if err != nil || string(before) != document {
		t.Fatalf("printing changed router config: %v %s", err, before)
	}
}

// TestIntegrateOpenCodeV2ModelMatchesRustConsumerFixture crosses the Go
// producer and the Rust consumer with one shared artifact. The Go side proves
// the real CLI output is exactly this model object; editor.rs feeds the same
// file to its production capability parser.
func TestIntegrateOpenCodeV2ModelMatchesRustConsumerFixture(t *testing.T) {
	path, state := c1Files(t, c1Document)
	code, out, stderr := c1CLI(path, state, "integrate", "opencode", "--print", "--opencode-version", "2")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	var fragment struct {
		Providers map[string]struct {
			Models map[string]json.RawMessage `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal([]byte(out), &fragment); err != nil {
		t.Fatal(err)
	}
	generated := fragment.Providers["sluice"].Models["build"]
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "model-capabilities", "opencode-v2-model.json"))
	if err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(generated, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("generated model drifted from the Rust consumer fixture:\ngot  %s\nwant %s", generated, raw)
	}
}

// Strict instance links now publish images from the resolved per-leaf
// declarations: max unions one capable member, min intersects both.
func TestIntegrateOpenCodeInstanceImages(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mode         routepolicy.SpecMode
		large, small bool
		wantImage    bool
	}{
		{"max_union", routepolicy.SpecModeMax, true, false, true},
		{"min_both", routepolicy.SpecModeMin, true, true, true},
		{"min_mixed", routepolicy.SpecModeMin, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := credentials.ParseRouter([]byte(c1Document))
			if err != nil {
				t.Fatal(err)
			}
			doc.Version = credentials.RouterVersionInstances
			doc.Providers[0].Models = []credentials.RouterProviderModel{
				{Model: "large", Upstream: "vendor/large", Spec: &credentials.RouterInstanceSpec{ContextLimit: 1000, OutputLimit: 200, Images: ptrBool(tc.large)}},
				{Model: "small", Upstream: "vendor/small", Spec: &credentials.RouterInstanceSpec{ContextLimit: 500, OutputLimit: 100, Tools: true, Images: ptrBool(tc.small)}},
			}
			doc.Links[0].Models = []string{"large", "small"}
			doc.Links[0].Model = "large"
			doc.Links[0].SpecMode = tc.mode
			doc.Links[0].Route = []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "fake", Model: "small"}}
			doc.Links[0].Attempts = 2
			path, state := c1Files(t, c1Document)
			if _, err := credentials.WriteRouter(filepath.Join(state, "router.json"), doc); err != nil {
				t.Fatal(err)
			}
			code, out, stderr := c1CLI(path, state, "integrate", "opencode", "--print", "--opencode-version", "2")
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			var fragment struct {
				Providers map[string]struct {
					Models map[string]json.RawMessage `json:"models"`
				} `json:"providers"`
			}
			if err := json.Unmarshal([]byte(out), &fragment); err != nil {
				t.Fatal(err)
			}
			var model struct {
				Capabilities struct {
					Input []string `json:"input"`
				} `json:"capabilities"`
			}
			if err := json.Unmarshal(fragment.Providers["sluice"].Models["build"], &model); err != nil {
				t.Fatal(err)
			}
			want := []string{"text"}
			if tc.wantImage {
				want = []string{"text", "image"}
			}
			if !reflect.DeepEqual(model.Capabilities.Input, want) {
				t.Fatalf("instance image advertisement: %s", out)
			}
		})
	}
}

// Legacy Chat endpoints may advertise declared images independently of strict instance modes.
func TestIntegrateOpenCodeLegacyImages(t *testing.T) {
	document := strings.Replace(c1Document,
		`{"id":"large","context_limit":1000,"output_limit":200}`,
		`{"id":"large","context_limit":1000,"output_limit":200,"capabilities":{"images":true}}`, 1)
	path, state := c1Files(t, document)
	code, out, stderr := c1CLI(path, state, "integrate", "opencode", "--print", "--opencode-version", "2")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	var fragment struct {
		Providers map[string]struct {
			Models map[string]json.RawMessage `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal([]byte(out), &fragment); err != nil {
		t.Fatal(err)
	}
	var model struct {
		Capabilities struct {
			Input  []string `json:"input"`
			Output []string `json:"output"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(fragment.Providers["sluice"].Models["build"], &model); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(model.Capabilities.Input, []string{"text", "image"}) || !reflect.DeepEqual(model.Capabilities.Output, []string{"text"}) {
		t.Fatalf("declared images missing from modalities: %s", out)
	}
}
