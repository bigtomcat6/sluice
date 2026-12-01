package control

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestRegistryDecodeEveryKnownField(t *testing.T) {
	s := staticSnapshot()
	s.Counts = Counts{ptr(int64(1)), ptr(int64(1))}
	s = review9ConfiguredSnapshot()
	s.Selections[0].FinishingSessions = map[string]int64{}
	s.RecentRequests[0].Usage = Usage{PromptTokens: ptr(int64(1)), CachedTokens: ptr(int64(1)), OutputTokens: ptr(int64(1)), State: ptr("complete")}
	s.UsageTodayUTC.Providers = []ProviderStats{{Provider: "gone", Requests: 1, CompleteUsageRequests: 1, PromptTokens: ptr(int64(1)), CachedTokens: ptr(int64(1)), OutputTokens: ptr(int64(1)), CacheHitRate: ptr(1.0)}}
	checkKnownSnapshotFields(t, s)
}

func checkKnownSnapshotFields(t *testing.T, s Snapshot) {
	t.Helper()
	normalizeControlFixture(&s)
	blob, _ := json.Marshal(s)
	var raw map[string]any
	if err := json.Unmarshal(blob, &raw); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeSnapshot(blob, s.CoreBuild); err != nil {
		t.Fatal(err)
	}
	var visit func(any, string)
	fields := 0
	visit = func(node any, path string) {
		switch node := node.(type) {
		case map[string]any:
			if strings.HasSuffix(path, "finishing_sessions") {
				return
			} // dynamic keys are values, not required DTO fields
			keys := []string{}
			for key := range node {
				keys = append(keys, key)
			}
			node["additive_unknown"] = "UNKNOWN_NESTED_SENTINEL"
			accepted, _ := json.Marshal(raw)
			decoded, err := DecodeSnapshot(accepted, s.CoreBuild)
			if err != nil {
				t.Fatalf("unknown %s: %v", path, err)
			}
			clean, _ := json.Marshal(decoded)
			if strings.Contains(string(clean), "UNKNOWN_NESTED_SENTINEL") {
				t.Fatal("unknown retained")
			}
			delete(node, "additive_unknown")
			for _, key := range keys {
				original := node[key]
				fields++
				delete(node, key)
				bad, _ := json.Marshal(raw)
				_, err := DecodeSnapshot(bad, s.CoreBuild)
				want := "control_snapshot_invalid"
				if path == "root" && oneOf(key, "api_version", "core_build", "providers", "endpoints", "selections") {
					want = "control_legacy_core_incompatible"
				}
				if path == "root.core_build" {
					want = "control_release_incompatible"
				}
				optional := key == "credential_state" && strings.HasPrefix(path, "root.providers[")
				if optional && err != nil || !optional && (err == nil || err.Error() != want) {
					t.Fatalf("missing %s.%s: %v", path, key, err)
				}
				node[key] = original
				if key != "api_version" {
					node[key] = struct{}{}
					if key == "finishing_sessions" {
						node[key] = []any{}
					}
					bad, _ := json.Marshal(raw)
					_, err = DecodeSnapshot(bad, s.CoreBuild)
					if err == nil {
						t.Fatalf("wrong type %s.%s accepted", path, key)
					}
					node[key] = original
				}
				if original != nil {
					node[key] = nil
					bad, _ := json.Marshal(raw)
					_, err = DecodeSnapshot(bad, s.CoreBuild)
					// Fields whose non-null fixture value is nevertheless nullable.
					nullable := oneOf(key, "reset_from", "dispatch_at", "finished_at", "first_byte_at", "duration_ms", "ttft_ms", "upstream_status", "error_code", "prompt_tokens", "cached_tokens", "output_tokens", "cache_hit_rate", "sessions_total", "requests_retained_total", "usage_today_utc") || (key == "state" && strings.HasSuffix(path, "usage"))
					if !nullable && err == nil {
						t.Fatalf("null %s.%s accepted", path, key)
					}
					node[key] = original
				}
				visit(original, path+"."+key)
			}
		case []any:
			for i, row := range node {
				visit(row, fmt.Sprintf("%s[%d]", path, i))
			}
		}
	}
	visit(raw, "root")
	t.Logf("checked %d known fields", fields)
}
func TestRegistryDecodeEmptyRequiredDisplay(t *testing.T) {
	for _, section := range []string{"name", "model"} {
		raw := decodeFixture(t, CoreBuild{"dev", "none"})
		p := raw["providers"].([]any)[0].(map[string]any)
		if section == "name" {
			p["name"] = ""
		} else {
			p["models"].([]any)[0].(map[string]any)["id"] = ""
		}
		blob, _ := json.Marshal(raw)
		if _, err := DecodeSnapshot(blob, CoreBuild{"dev", "none"}); err == nil {
			t.Fatalf("empty %s display accepted", section)
		}
	}
}

func TestRegistryDecodeRejectsUnpairedSurrogate(t *testing.T) {
	blob, _ := json.Marshal(staticSnapshot())
	bad := []byte(strings.Replace(string(blob), `"name":"A"`, `"name":"\ud800"`, 1))
	if _, err := DecodeSnapshot(bad, CoreBuild{"dev", "none"}); err == nil {
		t.Fatal("invalid Unicode silently replaced")
	}
	good := []byte(strings.Replace(string(blob), `"name":"A"`, `"name":"\ud83d\ude00"`, 1))
	if _, err := DecodeSnapshot(good, CoreBuild{"dev", "none"}); err != nil {
		t.Fatal("valid surrogate pair rejected")
	}
}

func TestRegistryDecodeJSONIntegerSpellings(t *testing.T) {
	raw := decodeFixture(t, CoreBuild{"dev", "none"})
	raw["counts"].(map[string]any)["sessions_total"] = json.RawMessage("1.0")
	raw["status"].(map[string]any)["inflight_requests"] = json.RawMessage("1e0")
	blob, _ := json.Marshal(raw)
	decoded, err := DecodeSnapshot(blob, CoreBuild{"dev", "none"})
	if err != nil || decoded.Counts.SessionsTotal == nil || *decoded.Counts.SessionsTotal != 1 || decoded.Status.InflightRequests != 1 {
		t.Fatalf("JSON safe integers: %v", err)
	}
}

func TestRegistryDecodeIgnoresCaseVariantsOfKnownKeys(t *testing.T) {
	raw := decodeFixture(t, CoreBuild{"dev", "none"})
	blob, _ := json.Marshal(raw)
	blob = []byte(strings.Replace(string(blob), `"version":"dev"`, `"version":"dev","Version":"CASE_UNKNOWN_SENTINEL"`, 1))
	decoded, err := DecodeSnapshot(blob, CoreBuild{"dev", "none"})
	if err != nil {
		t.Fatal(err)
	}
	clean, _ := json.Marshal(decoded)
	if strings.Contains(string(clean), "CASE_UNKNOWN_SENTINEL") {
		t.Fatal("unknown case alias entered typed state")
	}
}

func TestRegistryDecodeCompatibility(t *testing.T) {
	expected := CoreBuild{"0.1.0-registry-readonly", strings.Repeat("a", 40)}
	for _, actual := range []any{CoreBuild{"", expected.Commit}, map[string]any{"version": expected.Version}} {
		raw := decodeFixture(t, expected)
		raw["core_build"] = actual
		blob, _ := json.Marshal(raw)
		if _, err := DecodeSnapshot(blob, expected); err == nil || err.Error() != "control_release_incompatible" {
			t.Fatalf("missing release identity: %v", err)
		}
	}
	for _, field := range []string{"providers", "core_build"} {
		raw := decodeFixture(t, expected)
		delete(raw, field)
		blob, _ := json.Marshal(raw)
		_, err := DecodeSnapshot(blob, expected)
		if err == nil || err.Error() != "control_legacy_core_incompatible" {
			t.Fatalf("missing %s: %v", field, err)
		}
	}
	for _, actual := range []CoreBuild{{"other", expected.Commit}, {expected.Version, strings.Repeat("b", 40)}, {"dev", "none"}} {
		blob, _ := json.Marshal(decodeFixture(t, actual))
		_, err := DecodeSnapshot(blob, expected)
		if err == nil || err.Error() != "control_release_incompatible" {
			t.Fatalf("mixed release: %v", err)
		}
	}
	blob, _ := json.Marshal(decodeFixture(t, expected))
	if _, err := DecodeSnapshot(blob, expected); err != nil {
		t.Fatal(err)
	}
	if status, err := CheckCoreBuild(expected, CoreBuild{"dev", "none"}); err != nil || status != "unverified" {
		t.Fatal("dev promised match")
	}
}
func decodeFixture(t *testing.T, build CoreBuild) map[string]any {
	t.Helper()
	s := staticSnapshot()
	s.CoreBuild = build
	blob, _ := json.Marshal(s)
	var raw map[string]any
	if err := json.Unmarshal(blob, &raw); err != nil {
		t.Fatal(err)
	}
	return raw
}
func TestRegistryDecodeKnownFieldsAndAdditive(t *testing.T) {
	expected := CoreBuild{"dev", "none"}
	raw := decodeFixture(t, expected)
	raw["unknown"] = "WIRE_UNKNOWN_SENTINEL"
	raw["providers"].([]any)[0].(map[string]any)["unknown"] = "WIRE_UNKNOWN_SENTINEL"
	blob, _ := json.Marshal(raw)
	decoded, err := DecodeSnapshot(blob, expected)
	if err != nil {
		t.Fatal(err)
	}
	clean, _ := json.Marshal(decoded)
	if strings.Contains(string(clean), "WIRE_UNKNOWN_SENTINEL") {
		t.Fatal("unknown retained")
	}
	cases := []func(map[string]any){
		func(r map[string]any) { delete(r, "generated_at") },
		func(r map[string]any) { r["status"].(map[string]any)["ready"] = nil },
		func(r map[string]any) { r["status"].(map[string]any)["inflight_requests"] = 9007199254740992 },
		func(r map[string]any) { r["providers"] = nil },
		func(r map[string]any) { r["data_state"] = "available" },
		func(r map[string]any) {
			r["selections"].([]any)[0].(map[string]any)["generation"] = "9223372036854775808"
		},
		func(r map[string]any) {
			r["providers"].([]any)[0].(map[string]any)["credential_source"] = "PRIVATE_REF"
		},
	}
	for i, mutate := range cases {
		r := decodeFixture(t, expected)
		mutate(r)
		blob, _ := json.Marshal(r)
		_, err := DecodeSnapshot(blob, expected)
		if err == nil || err.Error() != "control_snapshot_invalid" {
			t.Fatalf("case %d: %v", i, err)
		}
	}
}
