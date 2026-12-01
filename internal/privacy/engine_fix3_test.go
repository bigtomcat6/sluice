package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestPrivacyRequestKnownDedupNormalizedModelSpan(t *testing.T) {
	artifact := testModelArtifact()
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = false
		s.Personal = true
		s.ModelEnabled = true
		s.Actions = map[string]string{"PERSON": blockAction}
	})
	p = policyWithModelIdentity(p, artifact)
	const padded = "  Alice Example  "
	const bare = "Alice Example"
	body := []byte(`{"model":"m","messages":[
      {"role":"user","content":"` + padded + `"},
      {"role":"user","content":"` + bare + `"}
    ]}`)
	finder := &fakeModelFinder{
		artifact: artifact, wait: 2 * time.Millisecond, useMatches: true,
		matchesOverride: [][]Found{{{Start: 0, End: len(padded), Label: "private_person"}}, nil},
	}
	prep, err := NewEngine(mustEngineStore(t), finder).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-normalized-model-span"}, body, RequestPriority)
	if err == nil || privacyErrorCode(t, err) != CodeBlocked {
		t.Fatalf("case 1: padded model span block error = %v", err)
	}
	if prep == nil || prep.Body() != nil {
		t.Fatal("case 2: padded model span block exposed a body")
	}
	hits := prep.Hits()
	total := 0
	sources := map[string]int{}
	for _, hit := range hits {
		total += hit.Count
		sources[hit.By] += hit.Count
	}
	if total != 2 {
		t.Fatalf("case 3: normalized model/known block occurrences total=%d, want 2", total)
	}
	if sources[ByModel] != 1 || sources[ByKnown] != 1 {
		t.Fatalf("case 4: normalized model/known source counts changed")
	}
	prep.Close()
}

func TestPrivacySchemaItemsObjectAndTuple(t *testing.T) {
	const secret = "SCHEMA_ITEMS_SECRET"
	p := privacyTestPolicy(t, func(s *Settings) { s.Words = []string{secret} })
	body := []byte(`{"model":"m","messages":[],"tools":[
      {"type":"function","function":{"name":"items_tool","parameters":{
        "type":"object",
        "properties":{
          "tuple":{
            "type":"array",
            "items":[
              {"type":"object","description":"annotation ` + secret + `","const":{"description":"` + secret + `"},"enum":[{"description":"` + secret + `"}],"default":{"description":"` + secret + `"}},
              {"type":"object","properties":{"items":{"type":"object","description":"annotation ` + secret + `","const":{"description":"` + secret + `"}}}}
            ]
          },
          "objectItems":{
            "type":"array",
            "items":{
              "type":"object",
              "description":"annotation ` + secret + `",
              "properties":{
                "const":{"type":"string","description":"annotation ` + secret + `","const":{"description":"` + secret + `"}},
                "items":{"type":"object","description":"annotation ` + secret + `","const":{"description":"` + secret + `"}}
              }
            }
          }
        }
      }}}]}`)
	prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-items-schema"}, body, RequestPriority)
	if err != nil {
		t.Fatalf("case 1: items schema fixture: %v", err)
	}
	defer prep.Close()
	out := prep.Body()
	var root map[string]any
	if err := json.Unmarshal(out, &root); err != nil {
		t.Fatal("case 2: items schema output cannot be decoded")
	}
	tools, _ := root["tools"].([]any)
	fn, _ := tools[0].(map[string]any)["function"].(map[string]any)
	params, _ := fn["parameters"].(map[string]any)
	props, _ := params["properties"].(map[string]any)
	tuple, _ := props["tuple"].(map[string]any)
	items, _ := tuple["items"].([]any)
	if len(items) != 2 {
		t.Fatal("case 3: tuple schema shape changed")
	}
	first, _ := items[0].(map[string]any)
	if annotation, _ := first["description"].(string); bytes.Contains([]byte(annotation), []byte(secret)) {
		t.Fatal("case 4: tuple annotation description was not scanned")
	}
	for i, key := range []string{"const", "default"} {
		if literal, _ := first[key].(map[string]any)["description"].(string); literal != secret {
			t.Fatalf("case 5.%d: tuple literal changed", i)
		}
	}
	enum, _ := first["enum"].([]any)
	if literal, _ := enum[0].(map[string]any)["description"].(string); literal != secret {
		t.Fatal("case 6: tuple enum literal changed")
	}
	second, _ := items[1].(map[string]any)
	secondProps, _ := second["properties"].(map[string]any)
	secondItems, _ := secondProps["items"].(map[string]any)
	if annotation, _ := secondItems["description"].(string); bytes.Contains([]byte(annotation), []byte(secret)) {
		t.Fatal("case 7: nested property named items annotation was not scanned")
	}
	if literal, _ := secondItems["const"].(map[string]any)["description"].(string); literal != secret {
		t.Fatal("case 8: nested property named items literal changed")
	}
	objectItems, _ := props["objectItems"].(map[string]any)
	objectSchema, _ := objectItems["items"].(map[string]any)
	if annotation, _ := objectSchema["description"].(string); bytes.Contains([]byte(annotation), []byte(secret)) {
		t.Fatal("case 9: object items annotation was not scanned")
	}
	objectProps, _ := objectSchema["properties"].(map[string]any)
	constSchema, _ := objectProps["const"].(map[string]any)
	if annotation, _ := constSchema["description"].(string); bytes.Contains([]byte(annotation), []byte(secret)) {
		t.Fatal("case 10: property named const annotation was not scanned")
	}
	if literal, _ := constSchema["const"].(map[string]any)["description"].(string); literal != secret {
		t.Fatal("case 11: property named const literal changed")
	}
	itemsSchema, _ := objectProps["items"].(map[string]any)
	if annotation, _ := itemsSchema["description"].(string); bytes.Contains([]byte(annotation), []byte(secret)) {
		t.Fatal("case 12: object property named items annotation was not scanned")
	}
	if literal, _ := itemsSchema["const"].(map[string]any)["description"].(string); literal != secret {
		t.Fatal("case 13: object property named items literal changed")
	}
}
