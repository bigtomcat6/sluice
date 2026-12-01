package credentials

import (
	"bytes"
	"encoding/json"
	"testing"
)

const routerV5EmptyFixture = `{"version":5,"models":[],"providers":[],"links":[],"retired":{"providers":[]}}`

// A legal v5 document with no providers still owns an explicit empty provider
// array. Conversion must preserve that representation: the strict v6 document
// shape rejects both null arrays and a missing providers field.
func TestRouterV6ConversionPreservesEmptyProviderArray(t *testing.T) {
	v5, err := ParseRouter([]byte(routerV5EmptyFixture))
	if err != nil {
		t.Fatalf("parse empty v5 fixture: %v", err)
	}
	before, err := json.Marshal(v5)
	if err != nil {
		t.Fatalf("marshal v5 fixture: %v", err)
	}
	if v5.Providers == nil {
		t.Fatal("v5 fixture providers unexpectedly nil")
	}

	v6, err := ConvertRouterToV6(v5)
	if err != nil {
		t.Fatalf("convert empty v5: %v", err)
	}
	if v6.Providers == nil {
		t.Fatal("conversion turned an explicit empty provider array into nil")
	}
	raw, err := json.Marshal(v6)
	if err != nil {
		t.Fatalf("marshal converted v6: %v", err)
	}
	if !bytes.Contains(raw, []byte(`"providers":[]`)) {
		t.Fatalf("converted v6 providers are not an explicit array: %s", raw)
	}
	if _, err := ParseRouter(raw); err != nil {
		t.Fatalf("converted empty v6 document rejected: %v", err)
	}

	after, err := json.Marshal(v5)
	if err != nil {
		t.Fatalf("remarshal input: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("conversion mutated its input")
	}
}
