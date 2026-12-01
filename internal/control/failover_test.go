package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"sluice/internal/routepolicy"
)

func TestCapabilitiesV6(t *testing.T) {
	h := WithFailover(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func(context.Context, string) (ProviderHealth, error) {
		return ProviderHealth{Provider: "p"}, nil
	})
	r := httptest.NewRequest(http.MethodGet, testBaseURL+FailoverCapabilitiesPath, nil)
	r.RequestURI = r.URL.RequestURI()
	r.Header.Set("Authorization", "Bearer "+testToken)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	if w.Body.Len() > 4<<10 {
		t.Fatalf("capability response is %d bytes", w.Body.Len())
	}
	var got FailoverCapabilities
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []int{
		400, 401, 402, 403, 404, 408, 422, 429,
		500, 501, 502, 503, 504, 505, 506, 507, 508, 509, 510, 511, 512, 513, 514, 515, 516, 517, 518, 519, 520,
		521, 522, 523, 524, 525, 526, 527, 528, 529, 530, 531, 532, 533, 534, 535, 536, 537, 538, 539, 540,
		541, 542, 543, 544, 545, 546, 547, 548, 549, 550, 551, 552, 553, 554, 555, 556, 557, 558, 559, 560,
		561, 562, 563, 564, 565, 566, 567, 568, 569, 570, 571, 572, 573, 574, 575, 576, 577, 578, 579, 580,
		581, 582, 583, 584, 585, 586, 587, 588, 589, 590, 591, 592, 593, 594, 595, 596, 597, 598, 599,
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(w.Body.Bytes(), &fields) != nil || len(fields) != 7 {
		t.Fatal("capabilities must have exactly seven fields")
	}
	if got.Version != 6 || got.MaxAttempts != 4 || got.DefaultAttempts != 2 || got.UnlimitedAttempts != routepolicy.UnlimitedAttempts || !slices.Equal(got.RetryableStatuses, want) {
		t.Fatal("capabilities must declare v6/max4/default2/unlimited-1/exact 108 statuses")
	}
	if got.Limits == nil || !slices.Equal(got.Limits.Units, []string{"requests", "tokens"}) ||
		!slices.Equal(got.Limits.Windows, []string{"second", "minute"}) ||
		got.Limits.MaxRates != 4 || got.Limits.MaxConcurrency != 1024 || got.Limits.MaxGlobalConcurrency != 128 {
		t.Fatalf("capability limits = %+v", got.Limits)
	}
	if got.Allocation == nil || !slices.Equal(got.Allocation.Modes, []string{"sequential", "balanced"}) ||
		got.Allocation.Scope != "actual_path" || got.Allocation.Retry429 != "shared_attempts" {
		t.Fatalf("capability allocation = %+v", got.Allocation)
	}
}

func TestFailoverSkipReasonOpenAPIEnum(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	schema, ok := schemas["FailoverSkip"]
	if !ok {
		t.Fatal("OpenAPI is missing FailoverSkip")
	}
	properties, _ := schema["properties"].(map[string]any)
	reason, _ := properties["reason"].(map[string]any)
	values, _ := reason["enum"].([]any)
	want := []string{"cooling_skip", "capacity_skip", "image_unsupported", "image_refused"}
	if len(values) != len(want) {
		t.Fatalf("FailoverSkip.reason enum = %v, want %v", values, want)
	}
	for i, value := range values {
		if value != want[i] {
			t.Fatalf("FailoverSkip.reason enum = %v, want %v", values, want)
		}
	}
}

func TestFailoverControlsBoundary(t *testing.T) {
	calls := 0
	h := WithFailover(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func(context.Context, string) (ProviderHealth, error) {
		calls++
		return ProviderHealth{Provider: "p"}, nil
	})
	for _, tc := range []struct {
		path, method, body, token string
		status                    int
	}{{FailoverCapabilitiesPath, "GET", "", testToken, 200}, {"/api/v3/providers/p/health", "GET", "", testToken, 200}, {"/api/v3/providers/p/health?x=1", "GET", "", testToken, 404}, {"/api/v3/providers/p/health", "GET", "", "bad", 401}, {FailoverCapabilitiesPath, "POST", "", testToken, 405}, {FailoverCapabilitiesPath, "GET", "x", testToken, 400}} {
		r := httptest.NewRequest(tc.method, testBaseURL+tc.path, strings.NewReader(tc.body))
		r.RequestURI = r.URL.RequestURI()
		r.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatal(tc, w.Code, w.Body.String())
		}
		if w.Code == 200 && w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cache")
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}

func TestFailoverCapabilitySchemaVersions(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	schema, ok := schemas["FailoverCapabilities"]
	if !ok {
		t.Fatal("OpenAPI is missing FailoverCapabilities")
	}
	if schema["additionalProperties"] != false {
		t.Fatal("FailoverCapabilities must remain closed")
	}
	properties, ok := schema["properties"].(map[string]any)
	if !ok || len(properties) != 7 {
		t.Fatal("FailoverCapabilities must have exactly seven properties")
	}
	version, _ := properties["version"].(map[string]any)
	if got := schemaInts(t, version["enum"]); !slices.Equal(got, []int{4, 5, 6}) {
		t.Fatalf("version enum = %v, want [4 5 6]", got)
	}
	unlimitedAttempts, _ := properties["unlimited_attempts"].(map[string]any)
	if unlimitedAttempts["const"] != float64(routepolicy.UnlimitedAttempts) {
		t.Fatalf("unlimited_attempts const = %v, want -1", unlimitedAttempts["const"])
	}
	limits, _ := properties["limits"].(map[string]any)
	if limits["$ref"] != "#/components/schemas/FailoverCapabilityLimits" {
		t.Fatalf("limits ref = %v", limits["$ref"])
	}
	allocation, _ := properties["allocation"].(map[string]any)
	if allocation["$ref"] != "#/components/schemas/AllocationCapabilities" {
		t.Fatalf("allocation ref = %v", allocation["$ref"])
	}
	maxAttempts, _ := properties["max_attempts"].(map[string]any)
	if maxAttempts["const"] != float64(4) {
		t.Fatalf("max_attempts const = %v, want 4", maxAttempts["const"])
	}
	limitSchema, ok := schemas["FailoverCapabilityLimits"]
	if !ok || limitSchema["additionalProperties"] != false {
		t.Fatal("FailoverCapabilityLimits must be a closed object")
	}
	limitProperties, _ := limitSchema["properties"].(map[string]any)
	for name, value := range map[string]float64{"max_rates": 4, "max_concurrency": 1024, "max_global_concurrency": 128} {
		if property, _ := limitProperties[name].(map[string]any); property["const"] != value {
			t.Fatalf("FailoverCapabilityLimits.%s const = %v, want %v", name, property["const"], value)
		}
	}
	for _, name := range []string{"units", "windows"} {
		property, _ := limitProperties[name].(map[string]any)
		if items, _ := property["items"].(map[string]any); items["type"] != "string" {
			t.Fatalf("FailoverCapabilityLimits.%s must be a string array", name)
		}
	}
	units, _ := limitProperties["units"].(map[string]any)
	if !slices.Equal(schemaStringList(t, units["const"]), []string{"requests", "tokens"}) {
		t.Fatal("limits units must be the exact pair")
	}
	windowValues, _ := limitProperties["windows"].(map[string]any)
	if !slices.Equal(schemaStringList(t, windowValues["const"]), []string{"second", "minute"}) {
		t.Fatal("limits windows must be the exact pair")
	}
	statuses, _ := properties["retryable_statuses"].(map[string]any)
	if statuses["minItems"] != float64(4) || statuses["maxItems"] != float64(108) {
		t.Fatalf("retryable_statuses bounds = %v/%v, want 4/108", statuses["minItems"], statuses["maxItems"])
	}
	if statuses["uniqueItems"] != true {
		t.Fatal("retryable_statuses must be unique")
	}
	items, _ := statuses["items"].(map[string]any)
	if items["type"] != "integer" {
		t.Fatalf("retryable_statuses items type = %v, want integer", items["type"])
	}

	want := []int{400, 401, 402, 403, 404, 408, 422, 429}
	for status := 500; status <= 599; status++ {
		want = append(want, status)
	}
	branches, ok := schema["allOf"].([]any)
	if !ok || len(branches) != 3 {
		t.Fatal("FailoverCapabilities must bind exactly feature versions 4, 5 and 6")
	}
	requires := func(values []any, name string) bool {
		return slices.ContainsFunc(values, func(v any) bool { return v == name })
	}
	bound := map[int]bool{}
	for _, raw := range branches {
		branch, _ := raw.(map[string]any)
		condition, _ := branch["if"].(map[string]any)
		conditionProperties, _ := condition["properties"].(map[string]any)
		conditionVersion, _ := conditionProperties["version"].(map[string]any)
		versionNumber, ok := conditionVersion["const"].(float64)
		if !ok || (int(versionNumber) != 4 && int(versionNumber) != 5 && int(versionNumber) != 6) {
			t.Fatalf("unexpected feature version branch: %v", conditionVersion)
		}
		then, _ := branch["then"].(map[string]any)
		thenProperties, _ := then["properties"].(map[string]any)
		required, _ := then["required"].([]any)
		maximum, _ := thenProperties["max_attempts"].(map[string]any)
		defaultAttempts, _ := thenProperties["default_attempts"].(map[string]any)
		limitsConstraint, _ := thenProperties["limits"].(map[string]any)
		if maximum["const"] != float64(4) || defaultAttempts["const"] != float64(2) ||
			!requires(required, "default_attempts") || !requires(required, "limits") {
			t.Fatalf("feature version %d must require default2, max4 and limits", int(versionNumber))
		}
		if limitsConstraint["$ref"] != "#/components/schemas/FailoverCapabilityLimits" {
			t.Fatalf("feature version %d limits constraint missing", int(versionNumber))
		}
		switch int(versionNumber) {
		case 4:
			if requires(required, "allocation") || !forbiddenAlone(branch, "allocation") {
				t.Fatal("feature version 4 must independently reject allocation")
			}
			if _, present := thenProperties["allocation"]; present {
				t.Fatal("feature version 4 must not constrain allocation")
			}
			if requires(required, "unlimited_attempts") || !forbiddenAlone(branch, "unlimited_attempts") {
				t.Fatal("feature version 4 must independently reject unlimited_attempts")
			}
			if _, present := thenProperties["unlimited_attempts"]; present {
				t.Fatal("feature version 4 must not constrain unlimited_attempts")
			}
		case 5:
			if !requires(required, "allocation") {
				t.Fatal("feature version 5 must require allocation")
			}
			allocationConstraint, _ := thenProperties["allocation"].(map[string]any)
			if allocationConstraint["$ref"] != "#/components/schemas/AllocationCapabilities" {
				t.Fatal("feature version 5 allocation constraint missing")
			}
			if requires(required, "unlimited_attempts") || !forbiddenAlone(branch, "unlimited_attempts") {
				t.Fatal("feature version 5 must independently reject unlimited_attempts")
			}
			if _, present := thenProperties["unlimited_attempts"]; present {
				t.Fatal("feature version 5 must not constrain unlimited_attempts")
			}
		case 6:
			if !requires(required, "allocation") || !requires(required, "unlimited_attempts") {
				t.Fatal("feature version 6 must require allocation and unlimited_attempts")
			}
			allocationConstraint, _ := thenProperties["allocation"].(map[string]any)
			if allocationConstraint["$ref"] != "#/components/schemas/AllocationCapabilities" {
				t.Fatal("feature version 6 allocation constraint missing")
			}
			unlimitedConstraint, _ := thenProperties["unlimited_attempts"].(map[string]any)
			if unlimitedConstraint["const"] != float64(routepolicy.UnlimitedAttempts) {
				t.Fatalf("feature version 6 unlimited_attempts const = %v, want -1", unlimitedConstraint["const"])
			}
		}
		thenStatuses, _ := thenProperties["retryable_statuses"].(map[string]any)
		if got := schemaInts(t, thenStatuses["const"]); !slices.Equal(got, want) {
			t.Fatalf("feature version %d exact statuses = %v, want %v", int(versionNumber), got, want)
		}
		memberSet := map[string]any{
			"version": float64(versionNumber), "max_attempts": float64(4),
			"default_attempts": float64(2), "retryable_statuses": want,
			"limits": map[string]any{},
		}
		with := func(names ...string) map[string]any {
			out := make(map[string]any, len(memberSet)+len(names))
			for key, value := range memberSet {
				out[key] = value
			}
			for _, name := range names {
				out[name] = map[string]any{}
			}
			return out
		}
		// A forbidden member must be rejected on its own, not merely when both
		// forbidden members happen to appear together.
		switch int(versionNumber) {
		case 4:
			if !capabilityBranchAccepts(branch, with()) {
				t.Fatal("feature version 4 base members were rejected")
			}
			for _, name := range []string{"allocation", "unlimited_attempts"} {
				if capabilityBranchAccepts(branch, with(name)) {
					t.Fatalf("feature version 4 accepted %s alone", name)
				}
			}
		case 5:
			if !capabilityBranchAccepts(branch, with("allocation")) {
				t.Fatal("feature version 5 allocation members were rejected")
			}
			if capabilityBranchAccepts(branch, with("allocation", "unlimited_attempts")) ||
				capabilityBranchAccepts(branch, with("unlimited_attempts")) {
				t.Fatal("feature version 5 accepted unlimited_attempts")
			}
			if capabilityBranchAccepts(branch, with()) {
				t.Fatal("feature version 5 accepted a missing allocation")
			}
		case 6:
			if !capabilityBranchAccepts(branch, with("allocation", "unlimited_attempts")) {
				t.Fatal("feature version 6 required members were rejected")
			}
			if capabilityBranchAccepts(branch, with("allocation")) ||
				capabilityBranchAccepts(branch, with("unlimited_attempts")) {
				t.Fatal("feature version 6 accepted a missing required member")
			}
		}
		bound[int(versionNumber)] = true
	}
	if !bound[4] || !bound[5] || !bound[6] || len(bound) != 3 {
		t.Fatalf("allOf does not bind exactly feature versions 4, 5 and 6: %v", bound)
	}
}

// forbiddenAlone requires a `not` schema that rejects one member by itself.
// A combined required list would only reject the fields when every one of them
// is present, so it is not an independent ban.
func forbiddenAlone(branch map[string]any, name string) bool {
	then, _ := branch["then"].(map[string]any)
	forbidden, _ := then["not"].(map[string]any)
	if names, _ := forbidden["required"].([]any); len(names) == 1 && names[0] == name {
		return true
	}
	anyOf, _ := forbidden["anyOf"].([]any)
	for _, raw := range anyOf {
		names, _ := raw.(map[string]any)["required"].([]any)
		if len(names) == 1 && names[0] == name {
			return true
		}
	}
	return false
}

// capabilityBranchAccepts evaluates one version branch's required and `not`
// constraints for a sample member set. The caller separately checks the
// branch's property constants; this helper exists to prove that a forbidden
// member is rejected alone, not only when every forbidden member is present.
func capabilityBranchAccepts(branch map[string]any, sample map[string]any) bool {
	condition, _ := branch["if"].(map[string]any)
	conditions, _ := condition["properties"].(map[string]any)
	for name, raw := range conditions {
		property, _ := raw.(map[string]any)
		expected, constrained := property["const"]
		value, present := sample[name]
		if !constrained || !present || value != expected {
			return true // the branch does not apply to this sample
		}
	}
	then, _ := branch["then"].(map[string]any)
	required, _ := then["required"].([]any)
	for _, name := range required {
		if _, present := sample[name.(string)]; !present {
			return false
		}
	}
	if forbidden, ok := then["not"].(map[string]any); ok && forbiddenPatternMatches(forbidden, sample) {
		return false
	}
	return true
}

func forbiddenPatternMatches(forbidden map[string]any, sample map[string]any) bool {
	if required, ok := forbidden["required"].([]any); ok {
		return sampleHasAll(sample, required)
	}
	anyOf, _ := forbidden["anyOf"].([]any)
	for _, raw := range anyOf {
		required, _ := raw.(map[string]any)["required"].([]any)
		if sampleHasAll(sample, required) {
			return true
		}
	}
	return false
}

func sampleHasAll(sample map[string]any, names []any) bool {
	for _, name := range names {
		if _, present := sample[name.(string)]; !present {
			return false
		}
	}
	return true
}

func schemaStringList(t *testing.T, value any) []string {
	t.Helper()
	values, ok := value.([]any)
	if !ok {
		t.Fatalf("schema value is not an array: %v", value)
	}
	result := make([]string, len(values))
	for i, raw := range values {
		text, ok := raw.(string)
		if !ok {
			t.Fatalf("schema value is not a string: %v", raw)
		}
		result[i] = text
	}
	return result
}

func schemaInts(t *testing.T, value any) []int {
	t.Helper()
	values, ok := value.([]any)
	if !ok {
		t.Fatalf("schema value is not an array: %v", value)
	}
	result := make([]int, len(values))
	for i, raw := range values {
		number, ok := raw.(float64)
		if !ok {
			t.Fatalf("schema array value is not a number: %v", raw)
		}
		result[i] = int(number)
	}
	return result
}
