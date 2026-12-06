package control

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

// exact4CapabilitiesGolden is the real c42cddd feature-4 response, including
// the required limits declaration and no allocation field.
const exact4CapabilitiesGolden = `{"version":4,"max_attempts":4,"default_attempts":2,"retryable_statuses":[400,401,402,403,404,408,422,429,500,501,502,503,504,505,506,507,508,509,510,511,512,513,514,515,516,517,518,519,520,521,522,523,524,525,526,527,528,529,530,531,532,533,534,535,536,537,538,539,540,541,542,543,544,545,546,547,548,549,550,551,552,553,554,555,556,557,558,559,560,561,562,563,564,565,566,567,568,569,570,571,572,573,574,575,576,577,578,579,580,581,582,583,584,585,586,587,588,589,590,591,592,593,594,595,596,597,598,599],"limits":{"units":["requests","tokens"],"windows":["second","minute"],"max_rates":4,"max_concurrency":1024,"max_global_concurrency":128}}`

const exact4CapabilitiesSHA256 = "228787b4aabee5bb40e76d2c954237c915b4c5bbd10d1841c469105d8d5af18b"

// exact5CapabilitiesGolden is the historical feature-5 response. Current Core
// accepts it but emits feature 6.
const exact5CapabilitiesGolden = `{"version":5,"max_attempts":4,"default_attempts":2,"retryable_statuses":[400,401,402,403,404,408,422,429,500,501,502,503,504,505,506,507,508,509,510,511,512,513,514,515,516,517,518,519,520,521,522,523,524,525,526,527,528,529,530,531,532,533,534,535,536,537,538,539,540,541,542,543,544,545,546,547,548,549,550,551,552,553,554,555,556,557,558,559,560,561,562,563,564,565,566,567,568,569,570,571,572,573,574,575,576,577,578,579,580,581,582,583,584,585,586,587,588,589,590,591,592,593,594,595,596,597,598,599],"limits":{"units":["requests","tokens"],"windows":["second","minute"],"max_rates":4,"max_concurrency":1024,"max_global_concurrency":128},"allocation":{"modes":["sequential","balanced"],"scope":"actual_path","retry_429":"shared_attempts"}}`

// exact6CapabilitiesGolden is the current feature-6 response: the exact
// feature-5 bytes plus the required negative-one unlimited sentinel.
const exact6CapabilitiesGolden = `{"version":6,"max_attempts":4,"default_attempts":2,"unlimited_attempts":-1,"retryable_statuses":[400,401,402,403,404,408,422,429,500,501,502,503,504,505,506,507,508,509,510,511,512,513,514,515,516,517,518,519,520,521,522,523,524,525,526,527,528,529,530,531,532,533,534,535,536,537,538,539,540,541,542,543,544,545,546,547,548,549,550,551,552,553,554,555,556,557,558,559,560,561,562,563,564,565,566,567,568,569,570,571,572,573,574,575,576,577,578,579,580,581,582,583,584,585,586,587,588,589,590,591,592,593,594,595,596,597,598,599],"limits":{"units":["requests","tokens"],"windows":["second","minute"],"max_rates":4,"max_concurrency":1024,"max_global_concurrency":128},"allocation":{"modes":["sequential","balanced"],"scope":"actual_path","retry_429":"shared_attempts"}}`

// historicalV3CapabilitiesGolden is the feature-v3 four-field shape retained
// only as a source-table historical golden. Its source is
// 5d068a24a21a573ad27c53fb714c9dc533079660:internal/control/failover.go.
// Current Core never emits it.
const historicalV3CapabilitiesGolden = `{"version":3,"max_attempts":4,"default_attempts":2,"retryable_statuses":[400,401,402,403,404,408,422,429,500,501,502,503,504,505,506,507,508,509,510,511,512,513,514,515,516,517,518,519,520,521,522,523,524,525,526,527,528,529,530,531,532,533,534,535,536,537,538,539,540,541,542,543,544,545,546,547,548,549,550,551,552,553,554,555,556,557,558,559,560,561,562,563,564,565,566,567,568,569,570,571,572,573,574,575,576,577,578,579,580,581,582,583,584,585,586,587,588,589,590,591,592,593,594,595,596,597,598,599]}`

const historicalV3CapabilitiesSHA256 = "10d6432f13389384d49afaaa9a5629e45ee66b61d0ab064384149401a3e2a295"

func TestAllocationCapabilitiesClosed(t *testing.T) {
	if got := sha256Hex(exact4CapabilitiesGolden); got != exact4CapabilitiesSHA256 {
		t.Fatalf("exact4 golden sha256 = %s", got)
	}
	if got := sha256Hex(historicalV3CapabilitiesGolden); got != historicalV3CapabilitiesSHA256 {
		t.Fatalf("historical v3 golden sha256 = %s", got)
	}

	exact4, err := strictCapabilities([]byte(exact4CapabilitiesGolden))
	if err != nil {
		t.Fatalf("exact4 golden: %v", err)
	}
	if exact4.Version != 4 || exact4.Allocation != nil || exact4.Limits == nil {
		t.Fatalf("exact4 shape = %+v", exact4)
	}
	allocationless, _ := json.Marshal(exact4)
	if string(allocationless) != exact4CapabilitiesGolden {
		t.Fatalf("exact4 marshaled bytes changed: %s", allocationless)
	}

	exact5, err := strictCapabilities([]byte(exact5CapabilitiesGolden))
	if err != nil {
		t.Fatalf("exact5 golden: %v", err)
	}
	if exact5.Version != 5 || exact5.Limits == nil || exact5.Allocation == nil || exact5.UnlimitedAttempts != 0 {
		t.Fatalf("exact5 shape = %+v", exact5)
	}
	// The historical v3 bytes stay a golden only. The current consumer accepts
	// exactly feature 4, 5 and 6, never a fabricated v3 runtime mode.
	if _, err := strictCapabilities([]byte(historicalV3CapabilitiesGolden)); err == nil {
		t.Fatal("historical v3 must not be a runtime capabilities version")
	}

	h := WithFailover(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func(context.Context, string) (ProviderHealth, error) {
		return ProviderHealth{}, nil
	})
	r := httptest.NewRequest(http.MethodGet, testBaseURL+FailoverCapabilitiesPath, nil)
	r.RequestURI = r.URL.RequestURI()
	r.Header.Set("Authorization", "Bearer "+testToken)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	if w.Body.String() != exact6CapabilitiesGolden {
		t.Fatalf("exact6 bytes = %s", w.Body.String())
	}
	exact6, err := strictCapabilities(w.Body.Bytes())
	if err != nil {
		t.Fatalf("exact6 response: %v", err)
	}
	if exact6.Version != 6 || exact6.Limits == nil || exact6.Allocation == nil || exact6.UnlimitedAttempts != routepolicy.UnlimitedAttempts {
		t.Fatalf("exact6 shape = %+v", exact6)
	}
	if !slices.Equal(exact6.Allocation.Modes, []string{"sequential", "balanced"}) ||
		exact6.Allocation.Scope != "actual_path" || exact6.Allocation.Retry429 != "shared_attempts" {
		t.Fatalf("allocation declaration = %+v", exact6.Allocation)
	}

	base := capabilitiesMap(t, exact6CapabilitiesGolden)
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"missing limits", func(v map[string]any) { delete(v, "limits") }},
		{"null limits", func(v map[string]any) { v["limits"] = nil }},
		{"missing allocation", func(v map[string]any) { delete(v, "allocation") }},
		{"null allocation", func(v map[string]any) { v["allocation"] = nil }},
		{"missing unlimited attempts", func(v map[string]any) { delete(v, "unlimited_attempts") }},
		{"null unlimited attempts", func(v map[string]any) { v["unlimited_attempts"] = nil }},
		{"zero unlimited attempts", func(v map[string]any) { v["unlimited_attempts"] = 0 }},
		{"positive unlimited attempts", func(v map[string]any) { v["unlimited_attempts"] = 4 }},
		{"unknown field", func(v map[string]any) { v["future"] = true }},
		{"unknown version", func(v map[string]any) { v["version"] = 7 }},
		{"v3 runtime", func(v map[string]any) {
			v["version"] = 3
			delete(v, "limits")
			delete(v, "allocation")
			delete(v, "unlimited_attempts")
		}},
		{"fake max_rates", func(v map[string]any) {
			v["limits"].(map[string]any)["max_rates"] = 3
		}},
		{"fake units", func(v map[string]any) {
			v["limits"].(map[string]any)["units"] = []any{"requests"}
		}},
		{"fake allocation mode", func(v map[string]any) {
			v["allocation"].(map[string]any)["modes"] = []any{"sequential"}
		}},
		{"fake allocation scope", func(v map[string]any) {
			v["allocation"].(map[string]any)["scope"] = "global"
		}},
		{"fake retry budget", func(v map[string]any) {
			v["allocation"].(map[string]any)["retry_429"] = "per_provider"
		}},
	}
	for _, tc := range cases {
		raw := marshalMap(t, base, tc.mutate)
		if _, err := strictCapabilities(raw); err == nil {
			t.Fatalf("%s was accepted", tc.name)
		}
	}
	exact4Base := capabilitiesMap(t, exact4CapabilitiesGolden)
	exact5Base := capabilitiesMap(t, exact5CapabilitiesGolden)
	strictCases := []struct {
		name string
		raw  []byte
	}{
		{"uppercase alias", marshalMap(t, base, func(v map[string]any) { v["VERSION"] = v["version"] })},
		{"unicode casefold alias", marshalMap(t, base, func(v map[string]any) {
			v["verſion"] = v["version"]
			delete(v, "version")
		})},
		{"normalized duplicate", marshalMap(t, base, func(v map[string]any) { v["Version"] = v["version"] })},
		{"exact4 allocation null", marshalMap(t, exact4Base, func(v map[string]any) { v["allocation"] = nil })},
		{"exact4 allocation object", marshalMap(t, exact4Base, func(v map[string]any) {
			v["allocation"] = map[string]any{
				"modes": []any{"sequential", "balanced"}, "scope": "actual_path", "retry_429": "shared_attempts",
			}
		})},
		{"exact4 unlimited attempts", marshalMap(t, exact4Base, func(v map[string]any) { v["unlimited_attempts"] = -1 })},
		{"exact5 unlimited attempts", marshalMap(t, exact5Base, func(v map[string]any) { v["unlimited_attempts"] = -1 })},
		{"uppercase limits alias", marshalMap(t, base, func(v map[string]any) {
			v["limits"].(map[string]any)["MAX_RATES"] = v["limits"].(map[string]any)["max_rates"]
		})},
		{"uppercase allocation alias", marshalMap(t, base, func(v map[string]any) {
			v["allocation"].(map[string]any)["SCOPE"] = v["allocation"].(map[string]any)["scope"]
		})},
		{"unknown limits field", marshalMap(t, base, func(v map[string]any) { v["limits"].(map[string]any)["future"] = true })},
		{"unknown allocation field", marshalMap(t, base, func(v map[string]any) { v["allocation"].(map[string]any)["future"] = true })},
	}
	for _, tc := range strictCases {
		if _, err := strictCapabilities(tc.raw); err == nil {
			t.Fatalf("%s was accepted", tc.name)
		}
	}
	if _, err := strictCapabilities([]byte(`{"version":5,"version":5}`)); err == nil {
		t.Fatal("duplicate keys were accepted")
	}
	if _, err := strictCapabilities([]byte(`{"version":5,"ver\u0073ion":5}`)); err == nil {
		t.Fatal("normalized duplicate keys were accepted")
	}
}

func TestAllocationConditionTraceClosedFixtures(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	trace, ok := schemas["ScheduleConditionTrace"]
	if !ok {
		t.Fatal("OpenAPI is missing ScheduleConditionTrace")
	}
	children, _ := trace["properties"].(map[string]any)["children"].(map[string]any)
	items, _ := children["items"].(map[string]any)
	if items["$ref"] != "#/components/schemas/ScheduleConditionTrace" {
		t.Fatal("trace children must recurse through the same closed schema")
	}
	legal := map[string]any{
		"path": "route", "kind": "all", "matched": true,
		"children": []any{
			map[string]any{"path": "route/0", "kind": "weekday", "matched": false},
		},
	}
	if !closedFixtureAccepts(schemas, trace, legal) {
		t.Fatal("legal nested trace was rejected")
	}
	for name, fixture := range map[string]map[string]any{
		"root unknown field": {
			"path": "route", "kind": "all", "matched": true, "future": true,
			"children": []any{
				map[string]any{"path": "route/0", "kind": "weekday", "matched": false},
			},
		},
		"child unknown field": {
			"path": "route", "kind": "all", "matched": true,
			"children": []any{
				map[string]any{"path": "route/0", "kind": "weekday", "matched": false, "future": true},
			},
		},
	} {
		if closedFixtureAccepts(schemas, trace, fixture) {
			t.Fatalf("%s was accepted", name)
		}
	}
	if trace["additionalProperties"] != false {
		t.Fatal("ScheduleConditionTrace must be closed at every depth")
	}
}

func closedFixtureAccepts(schemas map[string]map[string]any, schema map[string]any, value any) bool {
	if ref, ok := schema["$ref"].(string); ok {
		name := ref[strings.LastIndex(ref, "/")+1:]
		resolved, ok := schemas[name]
		if !ok {
			return false
		}
		return closedFixtureAccepts(schemas, resolved, value)
	}
	switch typed := value.(type) {
	case map[string]any:
		properties, _ := schema["properties"].(map[string]any)
		required, _ := schema["required"].([]any)
		for _, name := range required {
			if _, ok := typed[name.(string)]; !ok {
				return false
			}
		}
		for name, item := range typed {
			property, ok := properties[name].(map[string]any)
			if !ok {
				if schema["additionalProperties"] == false {
					return false
				}
				continue
			}
			if !closedFixtureAccepts(schemas, property, item) {
				return false
			}
		}
		return true
	case []any:
		items, _ := schema["items"].(map[string]any)
		for _, item := range typed {
			if !closedFixtureAccepts(schemas, items, item) {
				return false
			}
		}
		return true
	case string:
		return schema["type"] == "string"
	case bool:
		return schema["type"] == "boolean"
	default:
		return false
	}
}

// TestAllocationWaitingContractClosed pins the additive pre-admission wait
// collection: present means non-null and closed, item fields are exactly the
// six frozen identity/time fields plus the observation, and the observation is
// restricted to a capacity wait before any durable assignment. It also proves
// the strict decoder rejects malformed collections and that a present empty
// list stays distinguishable from an omitted member.
func TestAllocationWaitingContractClosed(t *testing.T) {
	raw := allocationWaitingSnapshotInput(t)
	if _, err := DecodeSnapshot(raw, staticSnapshot().CoreBuild); err != nil {
		t.Fatalf("legal waiting snapshot rejected: %v", err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	replace := func(value any) []byte {
		copied := make(map[string]any, len(root))
		for key, item := range root {
			copied[key] = item
		}
		copied["allocation_waiting"] = value
		blob, err := json.Marshal(copied)
		if err != nil {
			t.Fatal(err)
		}
		return blob
	}
	base := map[string]any{
		"request_id": strings.Repeat("e", 32), "session_hash": strings.Repeat("f", 64),
		"endpoint": "deepseek", "model": "deepseek",
		"received_at": "2026-11-12T10:00:00.123456789Z",
		"allocation":  allocationWaitingAllocationMap(),
	}
	for name, value := range map[string]any{
		"null collection":    nil,
		"unknown item field": map[string]any{"items": []any{allocationWaitingItemMap(base, "provider", "a")}, "truncated": false},
		"missing required": map[string]any{"items": []any{func() map[string]any {
			item := allocationWaitingItemMap(base, "", "")
			delete(item, "received_at")
			return item
		}()}, "truncated": false},
		"non-waiting state": map[string]any{"items": []any{func() map[string]any {
			item := allocationWaitingItemMap(base, "", "")
			item["allocation"].(map[string]any)["state"] = "bound"
			return item
		}()}, "truncated": false},
		"non-null path": map[string]any{"items": []any{func() map[string]any {
			item := allocationWaitingItemMap(base, "", "")
			item["allocation"].(map[string]any)["path"] = allocationBoundaryPathMap()
			return item
		}()}, "truncated": false},
		"fake attempt": map[string]any{"items": []any{func() map[string]any {
			item := allocationWaitingItemMap(base, "", "")
			item["allocation"].(map[string]any)["attempts"] = []any{map[string]any{
				"number": 1, "scope": "allocation", "path": allocationBoundaryPathMap(),
			}}
			return item
		}()}, "truncated": false},
		"over 50": map[string]any{"items": allocationWaitingFillerItems(51), "truncated": false},
		"unsorted": map[string]any{"items": []any{
			allocationWaitingItemMap(map[string]any{
				"request_id": strings.Repeat("f", 32), "session_hash": strings.Repeat("f", 64),
				"endpoint": "deepseek", "model": "deepseek", "received_at": "2026-11-12T10:00:00Z",
				"allocation": allocationWaitingAllocationMap(),
			}, "", ""),
			allocationWaitingItemMap(map[string]any{
				"request_id": strings.Repeat("e", 32), "session_hash": strings.Repeat("f", 64),
				"endpoint": "deepseek", "model": "deepseek", "received_at": "2026-11-12T11:00:00Z",
				"allocation": allocationWaitingAllocationMap(),
			}, "", ""),
		}, "truncated": false},
		"missing truncated": map[string]any{"items": []any{}},
	} {
		if _, err := DecodeSnapshot(replace(value), staticSnapshot().CoreBuild); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	if _, err := DecodeSnapshot(replace(map[string]any{"items": []any{}, "truncated": false}), staticSnapshot().CoreBuild); err != nil {
		t.Fatalf("known-empty collection rejected: %v", err)
	}
	omitted := make(map[string]any, len(root))
	for key, item := range root {
		if key != "allocation_waiting" {
			omitted[key] = item
		}
	}
	blob, err := json.Marshal(omitted)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeSnapshot(blob, staticSnapshot().CoreBuild); err != nil {
		t.Fatalf("omitted collection rejected: %v", err)
	}
	// A duplicate or case-aliased semantic member is a collision, not an
	// ignorable additive key; encoding/json's map decode would silently keep
	// the last one.
	canonical := string(raw)
	alias := strings.Replace(canonical, `"allocation_waiting":`, `"Allocation_Waiting":`, 1)
	if _, err := DecodeSnapshot([]byte(alias), staticSnapshot().CoreBuild); err == nil {
		t.Fatal("case-aliased allocation_waiting was accepted")
	}
	duplicate := strings.Replace(canonical, `"allocation_waiting":`, `"allocation_waiting":{"items":[],"truncated":false},"allocation_waiting":`, 1)
	if _, err := DecodeSnapshot([]byte(duplicate), staticSnapshot().CoreBuild); err == nil {
		t.Fatal("duplicate allocation_waiting was accepted")
	}

	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	collection := schemas["AllocationWaiting"]
	if collection["additionalProperties"] != false {
		t.Fatal("AllocationWaiting must be closed")
	}
	if !requiredValue(collection, "items") || !requiredValue(collection, "truncated") {
		t.Fatal("AllocationWaiting must require items and truncated")
	}
	if collection["properties"].(map[string]any)["items"].(map[string]any)["maxItems"] != float64(50) {
		t.Fatal("AllocationWaiting items must be capped at 50")
	}
	item := schemas["WaitingAllocation"]
	if item["additionalProperties"] != false {
		t.Fatal("WaitingAllocation must be closed")
	}
	for _, field := range []string{"request_id", "session_hash", "endpoint", "model", "received_at", "allocation"} {
		if !requiredValue(item, field) {
			t.Fatalf("WaitingAllocation must require %s", field)
		}
	}
	for _, field := range []string{"provider", "upstream_model", "activity", "cache_ttl_seconds", "usage", "session", "request"} {
		if _, ok := item["properties"].(map[string]any)[field]; ok {
			t.Fatalf("WaitingAllocation must not declare %s", field)
		}
	}
	snapshot := schemas["Snapshot"]
	if _, ok := snapshot["properties"].(map[string]any)["allocation_waiting"]; !ok {
		t.Fatal("Snapshot must declare allocation_waiting")
	}
	if requiredValue(snapshot, "allocation_waiting") {
		t.Fatal("allocation_waiting must stay additive/optional")
	}
}

// allocationWaitingSnapshotInput starts from the static snapshot's legal bones
// and installs one present waiting collection. It keeps the existing array
// shapes untouched so the additive member cannot grow those fields.
func allocationWaitingSnapshotInput(t *testing.T) []byte {
	t.Helper()
	s := staticSnapshot()
	s.Sessions, s.RecentRequests = []RoutingSession{}, []RoutingRequest{}
	s.Counts = Counts{}
	blob, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(blob, &root); err != nil {
		t.Fatal(err)
	}
	root["allocation_waiting"] = map[string]any{
		"items": []any{allocationWaitingItemMap(map[string]any{
			"request_id": strings.Repeat("e", 32), "session_hash": strings.Repeat("f", 64),
			"endpoint": "deepseek", "model": "deepseek", "received_at": "2026-11-12T10:00:00.123456789Z",
			"allocation": allocationWaitingAllocationMap(),
		}, "", "")},
		"truncated": false,
	}
	raw, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func allocationWaitingAllocationMap() map[string]any {
	return map[string]any{
		"state": "waiting_capacity", "scope": "allocation", "reason": "initial",
		"path": nil, "attempts": []any{},
		"waits":    []any{map[string]any{"attempt": 1, "kind": "capacity", "elapsed_ms": "0"}},
		"revision": "2", "generation": "1",
	}
}

func allocationWaitingItemMap(base map[string]any, extraKey, extraValue string) map[string]any {
	item := make(map[string]any, len(base)+1)
	for key, value := range base {
		item[key] = value
	}
	if extraKey != "" {
		item[extraKey] = extraValue
	}
	return item
}

func allocationWaitingFillerItems(count int) []any {
	items := make([]any, count)
	for i := range items {
		items[i] = allocationWaitingItemMap(map[string]any{
			"request_id": fmt.Sprintf("%032x", i), "session_hash": strings.Repeat("f", 64),
			"endpoint": "deepseek", "model": "deepseek", "received_at": "2026-11-12T10:00:00Z",
			"allocation": allocationWaitingAllocationMap(),
		}, "", "")
	}
	return items
}

func TestAllocationOpenAPIMatchesDTO(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	capabilities := schemas["AllocationCapabilities"]
	if got := schemaStringList(t, capabilities["properties"].(map[string]any)["modes"].(map[string]any)["const"]); !slices.Equal(got, []string{"sequential", "balanced"}) {
		t.Fatalf("capability modes = %v", got)
	}
	if capabilities["properties"].(map[string]any)["scope"].(map[string]any)["const"] != "actual_path" ||
		capabilities["properties"].(map[string]any)["retry_429"].(map[string]any)["const"] != "shared_attempts" {
		t.Fatal("capability scope or retry budget changed")
	}
	for _, name := range []string{
		"AllocationCapabilities", "AllocationTreeWire", "AllocationNodeWire",
		"AllocationConditionWire", "AllocationDecisionWire", "AllocationPreview",
		"AllocationLoad", "AllocationScopeLoad", "AllocationMemberWire",
		"AllocationStepWire", "AllocationPathWire", "AllocationAttemptWire",
		"AllocationWaitWire", "AllocationObservation",
	} {
		schema, ok := schemas[name]
		if !ok {
			t.Fatalf("OpenAPI is missing %s", name)
		}
		if schema["additionalProperties"] != false {
			t.Fatalf("%s must be closed", name)
		}
	}

	group := schemas["RoutePolicyGroup"]
	branches, ok := group["oneOf"].([]any)
	if !ok || len(branches) != 3 {
		t.Fatal("RoutePolicyGroup must be a three-way closed union")
	}
	byKind := map[string]map[string]any{}
	for _, raw := range branches {
		branch := raw.(map[string]any)
		if branch["additionalProperties"] != false {
			t.Fatal("RoutePolicyGroup branches must be closed")
		}
		properties := branch["properties"].(map[string]any)
		kind := properties["kind"].(map[string]any)["const"].(string)
		byKind[kind] = branch
		if _, ok := properties["mode"]; ok && kind != "allocation" {
			t.Fatalf("%s must not declare mode", kind)
		}
	}
	if len(byKind) != 3 || byKind["allocation"] == nil {
		t.Fatalf("group kinds = %v", byKind)
	}
	allocation := byKind["allocation"]
	allocationProperties := allocation["properties"].(map[string]any)
	mode := allocationProperties["mode"].(map[string]any)
	if !slices.Equal(schemaStringList(t, mode["enum"]), []string{"sequential", "balanced", "quota_first", "pace", "fastest", "weighted"}) {
		t.Fatal("allocation mode is not the accepted vocabulary")
	}
	if !requiredValue(allocation, "mode") || !requiredValue(allocation, "members") {
		t.Fatal("allocation must require mode and members")
	}
	for _, field := range []string{"rules", "else"} {
		if _, ok := allocationProperties[field]; ok {
			t.Fatalf("allocation must not declare %s", field)
		}
	}
	failover := byKind["failover"]
	if _, ok := failover["properties"].(map[string]any)["mode"]; ok {
		t.Fatal("failover must not declare mode")
	}
	if !requiredValue(failover, "members") {
		t.Fatal("failover must require members")
	}
	rules := byKind["rules"]
	rulesProperties := rules["properties"].(map[string]any)
	if rulesProperties["else"].(map[string]any)["$ref"] != "#/components/schemas/RouteCard" ||
		!requiredValue(rules, "else") {
		t.Fatal("rules must require else")
	}

	node := schemas["AllocationNodeWire"]
	for _, field := range []string{"key", "kind", "card", "source", "conditions", "children"} {
		if !requiredValue(node, field) {
			t.Fatalf("AllocationNodeWire must require %s", field)
		}
	}
	nodeProperties := node["properties"].(map[string]any)
	if got := schemaStringList(t, nodeProperties["kind"].(map[string]any)["enum"]); !slices.Equal(got, []string{"provider", "failover", "rules", "allocation"}) {
		t.Fatalf("node kinds = %v", got)
	}
	for _, field := range []string{"card", "source", "conditions", "children"} {
		if _, ok := nodeProperties[field]; !ok {
			t.Fatalf("node must declare %s", field)
		}
	}
	if requiredValue(node, "group_id") || requiredValue(node, "mode") {
		t.Fatal("group_id/mode are conditional, not unconditionally required")
	}
	nodeBranches := node["allOf"].([]any)
	nodeByKind := map[string]map[string]any{}
	for _, raw := range nodeBranches {
		branch := raw.(map[string]any)
		condition := branch["if"].(map[string]any)
		kind := condition["properties"].(map[string]any)["kind"].(map[string]any)["const"].(string)
		nodeByKind[kind] = branch
	}
	if nodeByKind["provider"] == nil || nodeByKind["allocation"] == nil || nodeByKind["failover"] == nil || nodeByKind["rules"] == nil {
		t.Fatalf("node kind conditions = %v", nodeByKind)
	}
	if !forbiddenRequired(nodeByKind["provider"], "group_id") || !forbiddenRequired(nodeByKind["provider"], "mode") {
		t.Fatal("provider node must forbid group_id and mode")
	}
	for _, kind := range []string{"failover", "rules"} {
		if !requiredValue(nodeByKind[kind]["then"].(map[string]any), "group_id") || !forbiddenRequired(nodeByKind[kind], "mode") {
			t.Fatalf("%s node must require group_id and forbid mode", kind)
		}
	}
	if !requiredValue(nodeByKind["allocation"]["then"].(map[string]any), "group_id") ||
		!requiredValue(nodeByKind["allocation"]["then"].(map[string]any), "mode") {
		t.Fatal("allocation node must require group_id and mode")
	}

	condition := schemas["AllocationConditionWire"]
	if got := schemaStringList(t, condition["properties"].(map[string]any)["state"].(map[string]any)["enum"]); !slices.Equal(got, []string{"matched", "not_matched", "unavailable"}) {
		t.Fatalf("condition states = %v", got)
	}
	if _, _, nullable := describeProperty(condition["properties"].(map[string]any)["trace"].(map[string]any)); !nullable {
		t.Fatal("condition trace must be explicitly nullable when unavailable")
	}
	if !conditionTraceRequiresReference(condition) {
		t.Fatal("matched/not_matched condition must carry the closed trace")
	}

	decision := schemas["AllocationDecisionWire"]
	if got := schemaStringList(t, decision["properties"].(map[string]any)["comparison"].(map[string]any)["enum"]); !slices.Equal(got, []string{"ratio", "count", "ordered", "bound"}) {
		t.Fatalf("decision comparisons = %v", got)
	}

	preview := schemas["AllocationPreview"]
	if got := schemaStringList(t, preview["properties"].(map[string]any)["state"].(map[string]any)["enum"]); !slices.Equal(got, []string{"complete", "truncated", "unavailable"}) {
		t.Fatalf("preview states = %v", got)
	}
	for _, field := range []string{"state", "as_of", "tree", "loads", "decisions", "pin"} {
		if !requiredValue(preview, field) {
			t.Fatalf("AllocationPreview must require %s", field)
		}
	}
	if _, _, nullable := describeProperty(preview["properties"].(map[string]any)["tree"].(map[string]any)); !nullable {
		t.Fatal("preview tree must be explicitly nullable")
	}
	if _, _, nullable := describeProperty(preview["properties"].(map[string]any)["pin"].(map[string]any)); !nullable {
		t.Fatal("preview pin must be explicitly nullable")
	}
	if !hasUnavailableNullTree(preview) {
		t.Fatal("unavailable preview must declare a null tree")
	}

	load := schemas["AllocationLoad"]
	for _, field := range []string{"node_key", "known", "provider", "model"} {
		if !requiredValue(load, field) {
			t.Fatalf("AllocationLoad must require %s", field)
		}
	}
	loadProperties := load["properties"].(map[string]any)
	if loadProperties["known"].(map[string]any)["type"] != "boolean" {
		t.Fatal("AllocationLoad.known must be boolean")
	}
	for _, field := range []string{"provider", "model"} {
		if loadProperties[field].(map[string]any)["$ref"] != "#/components/schemas/AllocationScopeLoad" {
			t.Fatalf("AllocationLoad.%s ref = %v", field, loadProperties[field])
		}
	}
	scopeLoad := schemas["AllocationScopeLoad"]
	scopeProperties := scopeLoad["properties"].(map[string]any)
	for _, field := range []string{"concurrency", "effective"} {
		property := scopeProperties[field].(map[string]any)
		primitive, _, nullable := describeProperty(property)
		if primitive != "string" || !nullable {
			t.Fatalf("AllocationScopeLoad.%s must be a nullable decimal string", field)
		}
		if nullableDecimalPattern(property) != "^(0|[1-9][0-9]{0,18})$" {
			t.Fatalf("AllocationScopeLoad.%s pattern = %v", field, nullableDecimalPattern(property))
		}
	}

	step := schemas["AllocationStepWire"]
	stepProperties := step["properties"].(map[string]any)
	if stepProperties["node_key"].(map[string]any)["maxLength"] != float64(512) {
		t.Fatal("node_key must keep the 512-byte bound")
	}
	if stepProperties["member"].(map[string]any)["$ref"] != "#/components/schemas/AllocationMemberWire" {
		t.Fatal("step member ref missing")
	}
	for _, field := range []string{"rule_epoch", "binding_revision"} {
		if stepProperties[field].(map[string]any)["pattern"] != "^[1-9][0-9]{0,18}$" {
			t.Fatalf("step %s must be a positive decimal string", field)
		}
	}
	member := schemas["AllocationMemberWire"]
	if got := schemaStringList(t, member["properties"].(map[string]any)["kind"].(map[string]any)["enum"]); !slices.Equal(got, []string{"provider", "group"}) {
		t.Fatalf("member kinds = %v", got)
	}

	attempt := schemas["AllocationAttemptWire"]
	if got := schemaStringList(t, attempt["properties"].(map[string]any)["scope"].(map[string]any)["enum"]); !slices.Equal(got, []string{"legacy", "allocation"}) {
		t.Fatalf("attempt scopes = %v", got)
	}
	if _, _, nullable := describeProperty(attempt["properties"].(map[string]any)["path"].(map[string]any)); !nullable {
		t.Fatal("attempt path must be nullable for legacy attempts")
	}
	if !attemptScopeKeepsLegacyPathNull(attempt) {
		t.Fatal("legacy attempt must declare a null path")
	}
	if !attemptScopeRequiresPath(attempt) {
		t.Fatal("allocation attempt must declare its path reference")
	}

	wait := schemas["AllocationWaitWire"]
	if got := schemaStringList(t, wait["properties"].(map[string]any)["kind"].(map[string]any)["enum"]); !slices.Equal(got, []string{"capacity", "upstream_429"}) {
		t.Fatalf("wait kinds = %v", got)
	}
	waitElapsed := wait["properties"].(map[string]any)["elapsed_ms"].(map[string]any)
	if _, _, nullable := describeProperty(waitElapsed); !nullable || nullableDecimalPattern(waitElapsed) != "^(0|[1-9][0-9]{0,18})$" {
		t.Fatal("wait elapsed_ms must be a nullable non-negative decimal string")
	}

	observation := schemas["AllocationObservation"]
	observationProperties := observation["properties"].(map[string]any)
	if got := schemaStringList(t, observationProperties["state"].(map[string]any)["enum"]); !slices.Equal(got, []string{"unassigned", "bound", "waiting_capacity", "waiting_429", "finalize_pending", "invalidated"}) {
		t.Fatalf("observation states = %v", got)
	}
	if got := schemaStringList(t, observationProperties["scope"].(map[string]any)["enum"]); !slices.Equal(got, []string{"legacy", "allocation"}) {
		t.Fatalf("observation scopes = %v", got)
	}
	if got := schemaStringList(t, observationProperties["reason"].(map[string]any)["enum"]); !slices.Equal(got, []string{"initial", "http_failover", "target_removed", "model_incompatible", "member_removed", "rules_changed", "record_reclaimed"}) {
		t.Fatalf("observation reasons = %v", got)
	}
	if observationProperties["attempts"].(map[string]any)["maxItems"] != float64(routepolicy.MaxRecordedAttempts) ||
		observationProperties["waits"].(map[string]any)["maxItems"] != float64(2*routepolicy.MaxRecordedAttempts) {
		t.Fatal("observation attempt/wait bounds changed")
	}
	if attempt["properties"].(map[string]any)["number"].(map[string]any)["maximum"] != float64(routepolicy.MaxRecordedAttempts) ||
		wait["properties"].(map[string]any)["attempt"].(map[string]any)["maximum"] != float64(routepolicy.MaxRecordedAttempts) {
		t.Fatal("attempt and wait numbers must cover the frozen execution plan")
	}
	for _, field := range []string{"revision", "generation"} {
		if observationProperties[field].(map[string]any)["pattern"] != "^[1-9][0-9]{0,18}$" {
			t.Fatalf("observation %s must be a positive decimal string", field)
		}
	}

	tree := schemas["AllocationTreeWire"]
	if tree["properties"].(map[string]any)["items"].(map[string]any)["items"].(map[string]any)["$ref"] != "#/components/schemas/AllocationNodeWire" {
		t.Fatal("tree items ref missing")
	}
	if tree["properties"].(map[string]any)["errors"].(map[string]any)["items"].(map[string]any)["$ref"] != "#/components/schemas/ScheduleError" {
		t.Fatal("tree errors must reuse the closed schedule error")
	}
}

func TestAllocationDTONullableAndScope(t *testing.T) {
	load := AllocationLoad{NodeKey: "route[0]", Known: false, Provider: AllocationScopeLoad{}, Model: AllocationScopeLoad{}}
	raw, err := json.Marshal(load)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"node_key":"route[0]","known":false,"provider":{"concurrency":null,"effective":null},"model":{"concurrency":null,"effective":null}}` {
		t.Fatalf("unknown load = %s", raw)
	}

	path := AllocationPathWire{
		Source: []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: 0}},
		Nodes: []AllocationStepWire{{
			NodeKey:   "route[0]/group[alloc]/member[0]",
			GroupID:   "alloc",
			Member:    AllocationMemberWire{Kind: "provider", ID: "a"},
			RuleEpoch: "3", BindingRevision: "7",
		}},
	}
	observation := AllocationObservation{
		State: "bound", Scope: "allocation", Reason: "initial",
		Path: &path,
		Attempts: []AllocationAttemptWire{
			{Number: 1, Scope: "legacy", Path: nil},
			{Number: 2, Scope: "allocation", Path: &path},
		},
		Waits: []AllocationWaitWire{
			{Attempt: 2, Kind: "capacity", ElapsedMS: nil},
			{Attempt: 2, Kind: "upstream_429", ElapsedMS: stringPointer("0")},
		},
		Revision: "5", Generation: "9",
	}
	raw, err = json.Marshal(observation)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	attempts := decoded["attempts"].([]any)
	if len(attempts) != 2 {
		t.Fatalf("attempts = %s", raw)
	}
	legacy := attempts[0].(map[string]any)
	if legacy["scope"] != "legacy" || legacy["path"] != nil {
		t.Fatalf("legacy attempt was widened: %s", raw)
	}
	allocation := attempts[1].(map[string]any)
	if allocation["scope"] != "allocation" || allocation["path"] == nil {
		t.Fatalf("allocation attempt lost its path: %s", raw)
	}
	waits := decoded["waits"].([]any)
	if waits[0].(map[string]any)["elapsed_ms"] != nil || waits[1].(map[string]any)["elapsed_ms"] != "0" {
		t.Fatalf("wait unknown/zero collapsed: %s", raw)
	}
	if decoded["path"] == nil || decoded["scope"] != "allocation" {
		t.Fatalf("top-level observation = %s", raw)
	}

	node := AllocationNodeWire{Key: "route[0]", Kind: "provider", Card: routepolicy.Card{Provider: "a"}}
	raw, err = json.Marshal(node)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"source":[]`)) || !bytes.Contains(raw, []byte(`"conditions":[]`)) || !bytes.Contains(raw, []byte(`"children":[]`)) {
		t.Fatalf("empty tree arrays encoded as null: %s", raw)
	}
	if bytes.Contains(raw, []byte(`"group_id"`)) || bytes.Contains(raw, []byte(`"mode"`)) {
		t.Fatalf("provider node declared group fields: %s", raw)
	}
	tree := AllocationTreeWire{EvaluatedAt: "2026-11-14T00:00:00Z"}
	raw, err = json.Marshal(tree)
	if err != nil || !bytes.Contains(raw, []byte(`"items":[]`)) || !bytes.Contains(raw, []byte(`"errors":[]`)) {
		t.Fatalf("empty tree arrays encoded as null: %s", raw)
	}
}

func TestAllocationVersionNamespaces(t *testing.T) {
	if APIVersion != 3 {
		t.Fatalf("control API version = %d", APIVersion)
	}
	if credentials.FormatIdentity() != "router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1" || credentials.RouterVersionCurrent != 6 || credentials.RouterVersionInstances != 7 {
		t.Fatalf("router namespace changed: %q/%d", credentials.FormatIdentity(), credentials.RouterVersionCurrent)
	}
	if store.FormatIdentity() != "sqlite-schema-v17" {
		t.Fatalf("store namespace changed: %q", store.FormatIdentity())
	}
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	document := schemas["ConfigDocument"]["properties"].(map[string]any)
	if !slices.Equal(document["router_version"].(map[string]any)["enum"].([]any), []any{float64(6), float64(7)}) {
		t.Fatal("OpenAPI router document versions differ")
	}
	globalSchema := document["max_concurrent_requests"].(map[string]any)
	if globalSchema["minimum"] != float64(1) || globalSchema["maximum"] != float64(128) {
		t.Fatal("OpenAPI global concurrency bounds changed")
	}
	provider := schemas["ConfigProvider"]["properties"].(map[string]any)
	if got := schemaStringList(t, provider["protocol"].(map[string]any)["enum"]); !slices.Equal(got, []string{"openai-chat", "openai-responses", "anthropic-messages", "gemini", "ollama", "system-one", "openai-decisions", "gemini-decisions", "openrouter-decisions"}) {
		t.Fatalf("OpenAPI provider protocols = %v", got)
	}
	if provider["limits"].(map[string]any)["$ref"] != "#/components/schemas/RouterLimits" {
		t.Fatal("OpenAPI provider limits ref changed")
	}
	model := schemas["RouterProviderModel"]["properties"].(map[string]any)
	if model["limits"].(map[string]any)["$ref"] != "#/components/schemas/RouterLimits" {
		t.Fatal("OpenAPI model limits ref changed")
	}

	limits := &credentials.RouterLimits{
		Concurrency: intPointer(2),
		Rates:       []credentials.RouterRate{{Unit: "requests", Per: "minute", Limit: 60}},
	}
	modelLimits := &credentials.RouterLimits{Concurrency: intPointer(3)}
	global := 7
	v5 := credentials.RouterDocument{
		Version:               5,
		MaxConcurrentRequests: &global,
		Providers: []credentials.RouterProvider{{
			ID: "a", Limits: limits,
			Models: []credentials.RouterProviderModel{{Model: "m", Limits: modelLimits}},
		}},
	}
	converted, err := credentials.ConvertRouterToV6(v5)
	if err != nil {
		t.Fatal(err)
	}
	if converted.Version != 6 || converted.Providers[0].Protocol != protocol.OpenAIChat ||
		!reflect.DeepEqual(converted.Providers[0].Limits, limits) ||
		!reflect.DeepEqual(converted.Providers[0].Models[0].Limits, modelLimits) ||
		converted.MaxConcurrentRequests == nil || *converted.MaxConcurrentRequests != global {
		t.Fatalf("v5 conversion lost protocol or limits: %+v", converted)
	}

	protocols := []protocol.ID{protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini, protocol.Ollama}
	v6 := credentials.RouterDocument{Version: 6, MaxConcurrentRequests: &global, Providers: make([]credentials.RouterProvider, 0, len(protocols))}
	for i, id := range protocols {
		v6.Providers = append(v6.Providers, credentials.RouterProvider{
			ID: "p" + string(rune('a'+i)), Protocol: id, Limits: limits,
			Models: []credentials.RouterProviderModel{{Model: "m", Limits: modelLimits}},
		})
	}
	kept, err := credentials.ConvertRouterToV6(v6)
	if err != nil {
		t.Fatal(err)
	}
	if kept.Version != 6 {
		t.Fatalf("v6 version = %d", kept.Version)
	}
	for i, id := range protocols {
		if kept.Providers[i].Protocol != id ||
			!reflect.DeepEqual(kept.Providers[i].Limits, limits) ||
			!reflect.DeepEqual(kept.Providers[i].Models[0].Limits, modelLimits) {
			t.Fatalf("v6 provider %d lost protocol or limits: %+v", i, kept.Providers[i])
		}
	}

	groups, err := routepolicy.DecodeGroups([]byte(`[{"id":"alloc","name":"Allocation","kind":"allocation","mode":"balanced","members":[{"provider":"p"}]}]`), "groups")
	if err != nil || len(groups) != 1 || groups[0].Kind != routepolicy.KindAllocation || groups[0].Mode != "balanced" {
		t.Fatalf("v6 allocation group = %+v, %v", groups, err)
	}
}

func strictCapabilities(raw []byte) (FailoverCapabilities, error) {
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		return FailoverCapabilities{}, err
	}
	if err := checkCapabilitiesWire(raw); err != nil {
		return FailoverCapabilities{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var value FailoverCapabilities
	if err := dec.Decode(&value); err != nil {
		return FailoverCapabilities{}, err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return FailoverCapabilities{}, errors.New("trailing capabilities content")
	}
	if value.Version != 4 && value.Version != 5 && value.Version != 6 {
		return FailoverCapabilities{}, errors.New("unsupported capabilities version")
	}
	if value.MaxAttempts != 4 || value.DefaultAttempts != 2 ||
		!slices.Equal(value.RetryableStatuses, failoverV2Statuses()) {
		return FailoverCapabilities{}, errors.New("capability fallback shape invalid")
	}
	if value.Limits == nil || !slices.Equal(value.Limits.Units, []string{"requests", "tokens"}) ||
		!slices.Equal(value.Limits.Windows, []string{"second", "minute"}) ||
		value.Limits.MaxRates != 4 || value.Limits.MaxConcurrency != 1024 || value.Limits.MaxGlobalConcurrency != 128 {
		return FailoverCapabilities{}, errors.New("capability limits invalid")
	}
	if value.Version >= 5 {
		if value.Allocation == nil || !slices.Equal(value.Allocation.Modes, []string{"sequential", "balanced"}) ||
			value.Allocation.Scope != "actual_path" || value.Allocation.Retry429 != "shared_attempts" {
			return FailoverCapabilities{}, errors.New("capability allocation invalid")
		}
	} else if value.Allocation != nil {
		return FailoverCapabilities{}, errors.New("feature version 4 must not declare allocation")
	}
	if value.Version == 6 {
		if value.UnlimitedAttempts != routepolicy.UnlimitedAttempts {
			return FailoverCapabilities{}, errors.New("capability unlimited attempts invalid")
		}
	} else if value.UnlimitedAttempts != 0 {
		return FailoverCapabilities{}, errors.New("feature versions 4 and 5 must not declare unlimited_attempts")
	}
	return value, nil
}

func checkCapabilitiesWire(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if err := checkCapabilityFields(fields,
		[]string{"version", "max_attempts", "default_attempts", "retryable_statuses", "limits"},
		[]string{"allocation", "unlimited_attempts"}); err != nil {
		return err
	}
	var version int
	if err := json.Unmarshal(fields["version"], &version); err != nil {
		return err
	}
	_, hasAllocation := fields["allocation"]
	_, hasUnlimited := fields["unlimited_attempts"]
	switch version {
	case 4:
		if hasAllocation {
			return errors.New("feature version 4 must not declare allocation")
		}
		if hasUnlimited {
			return errors.New("feature version 4 must not declare unlimited_attempts")
		}
	case 5:
		if !hasAllocation {
			return errors.New("feature version 5 must declare allocation")
		}
		if hasUnlimited {
			return errors.New("feature version 5 must not declare unlimited_attempts")
		}
	case 6:
		if !hasAllocation || !hasUnlimited {
			return errors.New("feature version 6 must declare allocation and unlimited_attempts")
		}
	default:
		return errors.New("unsupported capabilities version")
	}
	if err := checkCapabilityObject(fields["limits"],
		[]string{"units", "windows", "max_rates", "max_concurrency", "max_global_concurrency"}); err != nil {
		return err
	}
	if allocation, present := fields["allocation"]; present {
		if err := checkCapabilityObject(allocation, []string{"modes", "scope", "retry_429"}); err != nil {
			return err
		}
	}
	return nil
}

func checkCapabilityObject(raw json.RawMessage, required []string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if fields == nil {
		return errors.New("capability object must be a non-null object")
	}
	return checkCapabilityFields(fields, required, nil)
}

func checkCapabilityFields(fields map[string]json.RawMessage, required, optional []string) error {
	if fields == nil {
		return errors.New("capability object must be a non-null object")
	}
	allowed := make(map[string]struct{}, len(required)+len(optional))
	for _, name := range required {
		allowed[name] = struct{}{}
	}
	for _, name := range optional {
		allowed[name] = struct{}{}
	}
	for name := range fields {
		if _, ok := allowed[name]; !ok {
			return errors.New("capability wire has an unknown field")
		}
	}
	for _, name := range required {
		if _, ok := fields[name]; !ok {
			return errors.New("capability wire is missing a required field")
		}
	}
	return nil
}

func stringPointer(value string) *string { return &value }

func intPointer(value int) *int { return &value }

func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func capabilitiesMap(t *testing.T, raw string) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func marshalMap(t *testing.T, base map[string]any, mutate func(map[string]any)) []byte {
	t.Helper()
	clone := map[string]any{}
	original, _ := json.Marshal(base)
	if err := json.Unmarshal(original, &clone); err != nil {
		t.Fatal(err)
	}
	mutate(clone)
	raw, err := json.Marshal(clone)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func conditionTraceRequiresReference(condition map[string]any) bool {
	branches, _ := condition["allOf"].([]any)
	for _, raw := range branches {
		branch, _ := raw.(map[string]any)
		conditionSchema, _ := branch["if"].(map[string]any)
		properties, _ := conditionSchema["properties"].(map[string]any)
		state, _ := properties["state"].(map[string]any)
		values, _ := state["enum"].([]any)
		if len(values) != 2 {
			continue
		}
		then, _ := branch["then"].(map[string]any)
		thenProperties, _ := then["properties"].(map[string]any)
		trace, _ := thenProperties["trace"].(map[string]any)
		return trace["$ref"] == "#/components/schemas/ScheduleConditionTrace"
	}
	return false
}

func requiredValue(schema map[string]any, name string) bool {
	required, _ := schema["required"].([]any)
	return slices.ContainsFunc(required, func(value any) bool { return value == name })
}

func nullableDecimalPattern(property map[string]any) string {
	if pattern, ok := property["pattern"].(string); ok {
		return pattern
	}
	anyOf, _ := property["anyOf"].([]any)
	for _, raw := range anyOf {
		candidate, _ := raw.(map[string]any)
		if candidate["type"] == "string" {
			pattern, _ := candidate["pattern"].(string)
			return pattern
		}
	}
	return ""
}

func forbiddenRequired(branch map[string]any, name string) bool {
	then, _ := branch["then"].(map[string]any)
	forbidden, _ := then["not"].(map[string]any)
	required, _ := forbidden["required"].([]any)
	if slices.ContainsFunc(required, func(value any) bool { return value == name }) {
		return true
	}
	anyOf, _ := forbidden["anyOf"].([]any)
	for _, raw := range anyOf {
		required, _ := raw.(map[string]any)["required"].([]any)
		if slices.ContainsFunc(required, func(value any) bool { return value == name }) {
			return true
		}
	}
	return false
}

func hasUnavailableNullTree(preview map[string]any) bool {
	branches, _ := preview["allOf"].([]any)
	for _, raw := range branches {
		branch, _ := raw.(map[string]any)
		condition, _ := branch["if"].(map[string]any)
		properties, _ := condition["properties"].(map[string]any)
		state, _ := properties["state"].(map[string]any)
		if state["const"] != "unavailable" {
			continue
		}
		then, _ := branch["then"].(map[string]any)
		thenProperties, _ := then["properties"].(map[string]any)
		tree, _ := thenProperties["tree"].(map[string]any)
		return tree["type"] == "null"
	}
	return false
}

func attemptScopeRequiresPath(attempt map[string]any) bool {
	branches, _ := attempt["allOf"].([]any)
	for _, raw := range branches {
		branch, _ := raw.(map[string]any)
		condition, _ := branch["if"].(map[string]any)
		properties, _ := condition["properties"].(map[string]any)
		scope, _ := properties["scope"].(map[string]any)
		if scope["const"] != "allocation" {
			continue
		}
		then, _ := branch["then"].(map[string]any)
		thenProperties, _ := then["properties"].(map[string]any)
		path, _ := thenProperties["path"].(map[string]any)
		return path["$ref"] == "#/components/schemas/AllocationPathWire"
	}
	return false
}

func attemptScopeKeepsLegacyPathNull(attempt map[string]any) bool {
	branches, _ := attempt["allOf"].([]any)
	for _, raw := range branches {
		branch, _ := raw.(map[string]any)
		condition, _ := branch["if"].(map[string]any)
		properties, _ := condition["properties"].(map[string]any)
		scope, _ := properties["scope"].(map[string]any)
		if scope["const"] != "legacy" {
			continue
		}
		then, _ := branch["then"].(map[string]any)
		thenProperties, _ := then["properties"].(map[string]any)
		path, _ := thenProperties["path"].(map[string]any)
		return path["type"] == "null"
	}
	return false
}
