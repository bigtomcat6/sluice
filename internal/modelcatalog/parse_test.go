package modelcatalog

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestProviderModelsStrictAndDuplicate(t *testing.T) {
	raw, _ := os.ReadFile("testdata/provider-models.json")
	items, err := ParseProvider(strings.NewReader(string(raw)))
	if err != nil || len(items) != 2 || items[0].UpstreamID != "m" || !items[0].Conflict || items[1].ContextLimit != nil {
		t.Fatalf("items=%+v err=%v", items, err)
	}
	for _, raw := range []string{`{"error":"SECRET"}`, `{"data":null}`, `{"data":[{"id":1}]}`, `{"data":[],"data":[]}`, `{"data":[{"id":"a\nb"}]}`} {
		if _, err := ParseProvider(strings.NewReader(raw)); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("accepted or leaked %s: %v", raw, err)
		}
	}
}
func TestProviderModelsLongIDUnimportable(t *testing.T) {
	id := strings.Repeat("x", 257)
	raw, _ := json.Marshal(map[string]any{"data": []any{map[string]any{"id": id}}})
	items, err := ParseProvider(strings.NewReader(string(raw)))
	if err != nil || items[0].Importable || items[0].UpstreamID != id || len(items[0].SuggestedID) > 64 {
		t.Fatalf("%+v %v", items, err)
	}
	if _, err := ParseProvider(strings.NewReader(strings.Repeat(" ", 2<<20) + `{}`)); err == nil {
		t.Fatal("oversize accepted")
	}
}
func TestMetadataExactIdentityMatch(t *testing.T) {
	f, err := os.Open("testdata/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	m, err := ParseMetadata(f)
	if err != nil {
		t.Fatal(err)
	}
	match := MatchMetadata("https://provider.invalid/v1", "m", m)
	if match.Ambiguous || match.Item == nil || match.Item.ContextLimit == nil || *match.Item.ContextLimit != 8192 || match.Item.Capabilities.Tools == nil || *match.Item.Capabilities.Tools || match.Item.ListPrice == nil || match.Item.ListPrice.Input == nil || *match.Item.ListPrice.Input != "0.1" {
		t.Fatalf("match=%+v", match)
	}
	if other := MatchMetadata("https://evil.invalid/v1", "m", m); other.Item != nil {
		t.Fatal("cross-provider inference")
	}
}
func TestMetadataUnknownAndAmbiguous(t *testing.T) {
	m, err := ParseMetadata(strings.NewReader(`{"p":{"api":"https://p.invalid/v1","models":{"x":{"id":"x"}}},"q":{"api":"https://p.invalid/v1","models":{"x":{"id":"x","name":"Other"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	match := MatchMetadata("https://p.invalid/v1", "x", m)
	if !match.Ambiguous || match.Item != nil {
		t.Fatal("ambiguity hidden")
	}
	if MatchMetadata("https://p.invalid/v1", "nope", m).Item != nil {
		t.Fatal("guessed model")
	}
}
func TestMetadataDoesNotInventLimits(t *testing.T) {
	m, err := ParseMetadata(strings.NewReader(`{"p":{"api":"https://p.invalid","models":{"x":{"id":"x","limit":{"context":0},"cost":{"input":null}}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	item := MatchMetadata("https://p.invalid", "x", m).Item
	if item == nil || item.ContextLimit != nil || item.OutputLimit != nil || item.Capabilities.Tools != nil || item.ListPrice != nil {
		t.Fatalf("invented metadata %+v", item)
	}
}
