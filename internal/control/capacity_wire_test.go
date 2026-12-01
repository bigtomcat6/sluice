package control

import (
	"slices"
	"testing"
)

// The shared snapshot capacity wire contract is the coordination point for the
// snapshot producer and both decoders. It must keep the exact scope/hold shape
// and the 256-hold display cap.
func TestCapacityWireSchema(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	capacity, ok := schemas["Capacity"]
	if !ok || capacity["additionalProperties"] != false {
		t.Fatal("Capacity must be a closed object")
	}
	required, _ := capacity["required"].([]any)
	if !slices.Equal(requiredStrings(required), []string{"scopes", "holds", "holds_total"}) {
		t.Fatalf("Capacity required = %v", required)
	}
	properties := capacity["properties"].(map[string]any)
	holds := properties["holds"].(map[string]any)
	if holds["maxItems"] != float64(256) || holds["items"].(map[string]any)["$ref"] != "#/components/schemas/CapacityHold" {
		t.Fatal("Capacity.holds must cap exactly 256 shared hold rows")
	}
	scope := schemas["CapacityScope"]
	scopeProperties := scope["properties"].(map[string]any)
	if model := scopeProperties["model"].(map[string]any); !slices.Equal(nullableTypes(model), []string{"string", "null"}) {
		t.Fatal("CapacityScope.model must be string|null")
	}
	if concurrency := scopeProperties["concurrency"].(map[string]any); concurrency["anyOf"] == nil {
		t.Fatal("CapacityScope.concurrency must be nullable")
	}
	if retryAt := scopeProperties["retry_at"].(map[string]any); !slices.Contains(nullableTypes(retryAt), "null") {
		t.Fatal("CapacityScope.retry_at must be nullable")
	}
	rate := schemas["CapacityRate"]
	rateProperties := rate["properties"].(map[string]any)
	if used := rateProperties["used"].(map[string]any); !slices.Contains(nullableTypes(used), "null") {
		t.Fatal("CapacityRate.used must be nullable")
	}
	estimated, ok := rateProperties["estimated_used"].(map[string]any)
	if !ok {
		t.Fatal("CapacityRate.estimated_used must be an additive optional property")
	}
	if types := nullableTypes(estimated); !slices.Equal(types, []string{"integer"}) {
		t.Fatalf("CapacityRate.estimated_used types = %v, want integer only", types)
	}
	if estimated["minimum"] != float64(0) || estimated["maximum"] != float64(9007199254740991) {
		t.Fatal("CapacityRate.estimated_used must be a JS-safe non-negative integer")
	}
	if required := schemaStrings(rate["required"]); required["estimated_used"] {
		t.Fatal("CapacityRate.estimated_used must stay optional")
	}
	if units := rateProperties["unit"].(map[string]any)["enum"].([]any); !slices.Equal(anyStrings(units), []string{"requests", "tokens"}) {
		t.Fatal("CapacityRate.unit enum changed")
	}
	if windows := rateProperties["per"].(map[string]any)["enum"].([]any); !slices.Equal(anyStrings(windows), []string{"second", "minute"}) {
		t.Fatal("CapacityRate.per enum changed")
	}
	hold := schemas["CapacityHold"]
	holdProperties := hold["properties"].(map[string]any)
	if strength := holdProperties["strength"].(map[string]any)["enum"].([]any); !slices.Equal(anyStrings(strength), []string{"strong", "weak"}) {
		t.Fatal("CapacityHold.strength enum changed")
	}
	if holdProperties["session_hash"] == nil || holdProperties["expires_at"] == nil {
		t.Fatal("CapacityHold identity/expiry missing")
	}
	snapshot := schemas["Snapshot"]
	snapshotProperties := snapshot["properties"].(map[string]any)
	property, ok := snapshotProperties["capacity"].(map[string]any)
	if !ok || property["$ref"] != "#/components/schemas/Capacity" {
		t.Fatal("Snapshot.capacity must reference the shared Capacity object")
	}
	for _, required := range snapshot["required"].([]any) {
		if required == "capacity" {
			t.Fatal("Snapshot.capacity must stay additive for older v3 producers")
		}
	}
}

func requiredStrings(values []any) []string {
	out := make([]string, len(values))
	for i, value := range values {
		out[i], _ = value.(string)
	}
	return out
}

func nullableTypes(property map[string]any) []string {
	if values, ok := property["type"].([]any); ok {
		return anyStrings(values)
	}
	if anyOf, ok := property["anyOf"].([]any); ok {
		var out []string
		for _, raw := range anyOf {
			if branch, ok := raw.(map[string]any); ok {
				if text, ok := branch["type"].(string); ok {
					out = append(out, text)
				}
			}
		}
		return out
	}
	if text, ok := property["type"].(string); ok {
		return []string{text}
	}
	return nil
}

func anyStrings(values []any) []string {
	out := make([]string, len(values))
	for i, value := range values {
		out[i], _ = value.(string)
	}
	return out
}
