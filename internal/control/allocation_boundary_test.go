package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

func allocationBoundaryPreviewMap() map[string]any {
	return map[string]any{
		"state":     "complete",
		"as_of":     "2026-11-12T10:00:00Z",
		"loads":     []any{},
		"decisions": []any{},
		"pin":       nil,
		"tree": map[string]any{
			"items": []any{map[string]any{
				"key":      "route[0]",
				"kind":     "allocation",
				"group_id": "alloc",
				"mode":     "sequential",
				"card":     map[string]any{"group": "alloc"},
				"source": []any{
					map[string]any{"kind": "route", "index": 0},
					map[string]any{"kind": "group", "id": "alloc", "index": 0},
				},
				"conditions": []any{},
				"children": []any{map[string]any{
					"key":      "route[0]/member[0]",
					"kind":     "rules",
					"group_id": "branch",
					"card":     map[string]any{"group": "branch"},
					"source": []any{
						map[string]any{"kind": "route", "index": 0},
						map[string]any{"kind": "group", "id": "alloc", "index": 0},
						map[string]any{"kind": "member", "index": 0},
					},
					"conditions": []any{map[string]any{
						"rule_id": "r1", "schedule_id": "peak", "state": "matched",
						"trace": map[string]any{
							"path": "schedule", "kind": "all", "matched": true,
							"children": []any{map[string]any{
								"path": "schedule/0", "kind": "weekday", "matched": true,
							}},
						},
					}},
					"children": []any{map[string]any{
						"key":  "route[0]/member[0]/rule[0]",
						"kind": "provider",
						"card": map[string]any{"provider": "p1"},
						"source": []any{
							map[string]any{"kind": "route", "index": 0},
							map[string]any{"kind": "group", "id": "alloc", "index": 0},
							map[string]any{"kind": "member", "index": 0},
							map[string]any{"kind": "rule", "id": "r1", "index": 0},
						},
						"conditions": []any{},
						"children":   []any{},
					}},
				}},
			}},
			"evaluated_at":   "2026-11-12T10:00:00Z",
			"has_allocation": true,
			"errors":         []any{},
		},
	}
}

func allocationBoundaryPathMap() map[string]any {
	return map[string]any{
		"source": []any{map[string]any{"kind": "route", "index": 0}},
		"nodes": []any{map[string]any{
			"node_key":         "route[0]",
			"group_id":         "alloc",
			"member":           map[string]any{"kind": "provider", "id": "a"},
			"rule_epoch":       "1",
			"binding_revision": "1",
		}},
	}
}

func allocationBoundaryObservationMap() map[string]any {
	path := allocationBoundaryPathMap()
	return map[string]any{
		"state":  "bound",
		"scope":  "allocation",
		"reason": "initial",
		"path":   path,
		"attempts": []any{map[string]any{
			"number": 1,
			"scope":  "allocation",
			"path":   path,
		}},
		"waits":      []any{},
		"revision":   "1",
		"generation": "1",
	}
}

func allocationBoundarySnapshotInput(t *testing.T) []byte {
	t.Helper()
	s := staticSnapshot()
	blob, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(blob, &root); err != nil {
		t.Fatal(err)
	}
	at := root["generated_at"].(string)
	selection := root["selections"].([]any)[0].(map[string]any)
	selection["allocation"] = allocationBoundaryPreviewMap()
	observation := allocationBoundaryObservationMap()
	root["sessions"] = []any{map[string]any{
		"model": "deepseek", "endpoint": "deepseek", "provider": "a",
		"session_hash": strings.Repeat("b", 64), "created_at": at, "last_activity_at": at,
		"inflight_requests": 0, "allocation": observation,
	}}
	root["recent_requests"] = []any{map[string]any{
		"request_id": strings.Repeat("c", 32), "session_hash": strings.Repeat("b", 64),
		"endpoint": "deepseek", "provider": "a", "model": "deepseek",
		"upstream_model": "deepseek", "turn": "continuation", "decision": "turn_continuation",
		"selection_generation": "1", "started_at": at, "dispatch_at": at,
		"finished_at": nil, "first_byte_at": nil, "duration_ms": nil, "ttft_ms": nil,
		"upstream_status": nil, "status": "completed", "commit_state": "yes",
		"error_code": nil, "usage": map[string]any{
			"prompt_tokens": nil, "cached_tokens": nil, "output_tokens": nil, "state": "missing",
		},
		"allocation": observation,
	}}
	raw, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func allocationBoundarySnapshotRaw(t *testing.T) (Snapshot, []byte) {
	t.Helper()
	raw := allocationBoundarySnapshotInput(t)
	decoded, err := DecodeSnapshot(raw, staticSnapshot().CoreBuild)
	if err != nil {
		t.Fatalf("allocation snapshot fixture is invalid: %v", err)
	}
	return decoded, raw
}

func allocationBoundaryConfigMap() map[string]any {
	providerProtocols := []string{"openai-chat", "openai-responses", "anthropic-messages", "gemini", "ollama"}
	providers := make([]any, 0, len(providerProtocols))
	for i, id := range providerProtocols {
		model := map[string]any{"model": "m"}
		provider := map[string]any{
			"id":       "p" + string(rune('1'+i)),
			"protocol": id,
			"preset":   nil,
			"base_url": "http://127.0.0.1:900" + string(rune('0'+i)) + "/v1",
			"auth":     map[string]any{"type": "keep"},
			"models":   []any{model},
		}
		if i == 0 {
			provider["limits"] = map[string]any{
				"concurrency": 2,
				"rates":       []any{map[string]any{"unit": "requests", "per": "minute", "limit": 60}},
			}
			model["limits"] = map[string]any{
				"rates": []any{map[string]any{"unit": "tokens", "per": "second", "limit": 5}},
			}
		}
		providers = append(providers, provider)
	}
	return map[string]any{
		"router_version": 6,
		"base_revision":  "rev-old",
		"models": []any{map[string]any{
			"id": "m", "context_limit": 8192, "output_limit": 4096,
		}},
		"providers": providers,
		"links": []any{map[string]any{
			"id": "build", "models": []any{"m"}, "model": "m",
			"route": []any{map[string]any{"group": "seq"}}, "attempts": 2,
		}},
		"max_concurrent_requests": 16,
		"schedules": []any{map[string]any{
			"id": "peak", "name": "Peak", "timezone": "UTC",
			"when": map[string]any{"time": map[string]any{"start": "09:00", "end": "12:00"}},
		}},
		"groups": []any{
			map[string]any{
				"id": "seq", "name": "Sequential", "kind": "allocation", "mode": "sequential",
				"members": []any{map[string]any{"provider": "p1"}, map[string]any{"provider": "p2"}},
			},
			map[string]any{
				"id": "bal", "name": "Balanced", "kind": "allocation", "mode": "balanced",
				"members": []any{map[string]any{"group": "seq"}, map[string]any{"provider": "p3"}},
			},
		},
	}
}

func allocationBoundaryConfigBody(t *testing.T) []byte {
	t.Helper()
	raw, err := json.Marshal(allocationBoundaryConfigMap())
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func allocationBoundaryPreviewBody(t *testing.T) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"at": "2026-11-12T10:00:00Z",
		"draft": map[string]any{
			"groups": []any{map[string]any{
				"id": "seq", "name": "Sequential", "kind": "allocation", "mode": "sequential",
				"members": []any{map[string]any{"provider": "p1"}},
			}},
		},
		"subject": map[string]any{"route": "build"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func allocationBoundaryRequest(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = testHost
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func allocationBoundaryResult() RoutingPreviewResult {
	return RoutingPreviewResult{Route: &RoutePreview{
		Order: []routepolicy.PlanItem{}, Cut: 1, Incompatible: []string{},
		Reasons: []PreviewReason{}, NextOrder: []routepolicy.PlanItem{}, CoolingNow: []CoolingWire{},
	}}
}

func allocationBoundaryPadded(base []byte, size int) []byte {
	if len(base) > size {
		return nil
	}
	out := append([]byte{}, base...)
	out = append(out, strings.Repeat(" ", size-len(base))...)
	return out
}

func TestAllocationConfigurationPresence(t *testing.T) {
	t.Run("PUT preserves allocation groups protocols and limits", func(t *testing.T) {
		var got ConfigUpdate
		calls := 0
		h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
			Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
				calls++
				got = in
				return ConfigResult{Revision: "rev-next"}, nil
			},
		})
		w := allocationBoundaryRequest(h, "PUT", "/api/v3/config", string(allocationBoundaryConfigBody(t)))
		if w.Code != http.StatusOK || calls != 1 {
			t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
		}
		if got.RouterVersion != 6 || got.BaseRevision != "rev-old" || got.MaxConcurrentRequests == nil || *got.MaxConcurrentRequests != 16 {
			t.Fatalf("configuration envelope lost: %+v", got)
		}
		if got.Schedules == nil || len(*got.Schedules) != 1 || got.Groups == nil || len(*got.Groups) != 2 {
			t.Fatalf("schedules/groups presence lost: %+v", got)
		}
		if (*got.Groups)[0].Mode != "sequential" || (*got.Groups)[0].Kind != routepolicy.KindAllocation || len((*got.Groups)[0].Members) != 2 {
			t.Fatalf("sequential group lost: %+v", (*got.Groups)[0])
		}
		if (*got.Groups)[1].Mode != "balanced" || (*got.Groups)[1].Members[0].Group != "seq" {
			t.Fatalf("balanced group lost: %+v", (*got.Groups)[1])
		}
		if len(got.Providers) != 5 {
			t.Fatalf("provider count = %d", len(got.Providers))
		}
		want := []protocol.ID{protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini, protocol.Ollama}
		for i, provider := range got.Providers {
			if provider.Protocol != want[i] {
				t.Fatalf("provider %d protocol = %q", i, provider.Protocol)
			}
		}
		if got.Providers[0].Limits == nil || got.Providers[0].Models[0].Limits == nil {
			t.Fatal("provider/model limits were dropped")
		}
	})

	t.Run("omitted policy parts stay nil", func(t *testing.T) {
		body := allocationBoundaryConfigMap()
		delete(body, "groups")
		delete(body, "schedules")
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		var got ConfigUpdate
		h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
			Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
				got = in
				return ConfigResult{Revision: "next"}, nil
			},
		})
		if w := allocationBoundaryRequest(h, "PUT", "/api/v3/config", string(raw)); w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if got.Groups != nil || got.Schedules != nil {
			t.Fatalf("omitted policy parts became present: %+v", got)
		}
	})

	t.Run("explicit empty replaces policy parts", func(t *testing.T) {
		body := allocationBoundaryConfigMap()
		body["groups"] = []any{}
		body["schedules"] = []any{}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		var got ConfigUpdate
		h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
			Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
				got = in
				return ConfigResult{Revision: "next"}, nil
			},
		})
		if w := allocationBoundaryRequest(h, "PUT", "/api/v3/config", string(raw)); w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if got.Groups == nil || got.Schedules == nil || len(*got.Groups) != 0 || len(*got.Schedules) != 0 {
			t.Fatalf("explicit empty did not replace: groups=%v schedules=%v", got.Groups, got.Schedules)
		}
	})

	t.Run("GET keeps allocation wire", func(t *testing.T) {
		limits := &credentials.RouterLimits{Concurrency: ptr(2)}
		doc := ConfigDocument{
			RouterVersion: 6, Revision: "rev-current",
			Schedules: []routepolicy.Schedule{{ID: "peak", Name: "Peak", Timezone: "UTC", When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "12:00"}}}},
			Groups: []routepolicy.Group{
				{ID: "seq", Name: "Sequential", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "p1"}, {Provider: "p2"}}},
				{ID: "bal", Name: "Balanced", Kind: routepolicy.KindAllocation, Mode: "balanced", Members: []routepolicy.Card{{Group: "seq"}, {Provider: "p3"}}},
			},
			Providers: []ConfigProvider{{
				ID: "p1", Protocol: protocol.Gemini, Preset: nil, CacheTTLSeconds: 300,
				Auth:   ConfigAuth{Type: "api", HasKey: true, KeyHint: "sha256:public"},
				Models: []ConfigProviderModel{{Model: "m", Limits: limits}}, Limits: limits,
			}},
			MaxConcurrentRequests: 16,
		}
		h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
			Get: func(context.Context) (ConfigDocument, error) { return doc, nil },
		})
		w := allocationBoundaryRequest(h, "GET", "/api/v3/config", "")
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		for _, want := range []string{`"mode":"balanced"`, `"members"`, `"limits"`, `"protocol":"gemini"`, `"max_concurrent_requests":16`} {
			if !strings.Contains(w.Body.String(), want) {
				t.Fatalf("GET lost %s: %s", want, w.Body.String())
			}
		}
	})

	t.Run("base revision conflict keeps old document", func(t *testing.T) {
		old := ConfigDocument{RouterVersion: 6, Revision: "rev-old", Groups: []routepolicy.Group{{ID: "seq", Name: "Sequential", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "p1"}}}}}
		h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
			Get: func(context.Context) (ConfigDocument, error) { return old, nil },
			Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
				if in.BaseRevision != old.Revision {
					return ConfigResult{}, &ConfigError{Status: 409, Code: "config_revision_conflict", Message: "configuration revision has changed", Path: "base_revision", Reason: "stale"}
				}
				old.Revision = "rev-next"
				return ConfigResult{Revision: old.Revision}, nil
			},
		})
		body := allocationBoundaryConfigMap()
		body["base_revision"] = "rev-stale"
		raw, _ := json.Marshal(body)
		w := allocationBoundaryRequest(h, "PUT", "/api/v3/config", string(raw))
		if w.Code != 409 || !strings.Contains(w.Body.String(), "config_revision_conflict") {
			t.Fatalf("conflict status=%d body=%s", w.Code, w.Body.String())
		}
		get := allocationBoundaryRequest(h, "GET", "/api/v3/config", "")
		if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `"revision":"rev-old"`) || old.Revision != "rev-old" {
			t.Fatalf("old document changed: %d %s", get.Code, get.Body.String())
		}
	})

	t.Run("preview route and group emit allocation branches", func(t *testing.T) {
		var preview AllocationPreview
		rawPreview, err := json.Marshal(allocationBoundaryPreviewMap())
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(rawPreview, &preview); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name   string
			group  bool
			result RoutingPreviewResult
		}{
			{"route", false, RoutingPreviewResult{Route: &RoutePreview{
				Order: []routepolicy.PlanItem{}, Cut: 1, Incompatible: []string{},
				Reasons: []PreviewReason{}, NextOrder: []routepolicy.PlanItem{}, CoolingNow: []CoolingWire{},
				Allocation: &preview,
			}}},
			{"group", true, RoutingPreviewResult{Group: &GroupPreview{
				Order: []routepolicy.PlanItem{}, Allocation: &preview,
			}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := []byte(`{"at":"2026-11-12T10:00:00Z","draft":{},"subject":{"route":"build"}}`)
				if tc.group {
					body = []byte(`{"at":"2026-11-12T10:00:00Z","draft":{},"subject":{"group":"seq"}}`)
				}
				h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
					PreviewRouting: func(context.Context, RoutingPreviewRequest) (RoutingPreviewResult, error) {
						return tc.result, nil
					},
				})
				w := allocationBoundaryRequest(h, "POST", "/api/v3/routing/preview", string(body))
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"allocation":{"state":"complete"`) {
					t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
				}
			})
		}
		legacy := allocationBoundaryResult()
		h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
			PreviewRouting: func(context.Context, RoutingPreviewRequest) (RoutingPreviewResult, error) {
				return legacy, nil
			},
		})
		w := allocationBoundaryRequest(h, "POST", "/api/v3/routing/preview", string(allocationBoundaryPreviewBody(t)))
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"allocation"`) {
			t.Fatalf("legacy preview emitted allocation: %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("preview mode is closed and required", func(t *testing.T) {
		base := map[string]any{
			"at": "2026-11-12T10:00:00Z",
			"draft": map[string]any{"groups": []any{map[string]any{
				"id": "seq", "name": "Sequential", "kind": "allocation", "mode": "sequential",
				"members": []any{map[string]any{"provider": "p1"}},
			}}},
			"subject": map[string]any{"route": "build"},
		}
		for _, tc := range []struct {
			name string
			edit func(map[string]any)
			ok   bool
		}{
			{"valid", func(map[string]any) {}, true},
			{"missing mode", func(body map[string]any) {
				delete(body["draft"].(map[string]any)["groups"].([]any)[0].(map[string]any), "mode")
			}, false},
			{"unknown mode", func(body map[string]any) {
				body["draft"].(map[string]any)["groups"].([]any)[0].(map[string]any)["mode"] = "mystery"
			}, false},
			{"failover mode", func(body map[string]any) {
				group := body["draft"].(map[string]any)["groups"].([]any)[0].(map[string]any)
				group["kind"] = "failover"
				group["mode"] = "sequential"
			}, false},
			{"unknown kind", func(body map[string]any) {
				body["draft"].(map[string]any)["groups"].([]any)[0].(map[string]any)["kind"] = "future"
			}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := map[string]any{}
				raw, _ := json.Marshal(base)
				_ = json.Unmarshal(raw, &body)
				tc.edit(body)
				raw, _ = json.Marshal(body)
				calls := 0
				h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
					PreviewRouting: func(context.Context, RoutingPreviewRequest) (RoutingPreviewResult, error) {
						calls++
						return allocationBoundaryResult(), nil
					},
				})
				w := allocationBoundaryRequest(h, "POST", "/api/v3/routing/preview", string(raw))
				if tc.ok && (w.Code != http.StatusOK || calls != 1) || !tc.ok && (w.Code != http.StatusBadRequest || calls != 0) {
					t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
				}
			})
		}
	})
}

func TestAllocationConfigurationRawGroupUnion(t *testing.T) {
	copyBody := func(t *testing.T, body map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	handler := func(calls *int) http.Handler {
		return NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
			Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
				*calls++
				return ConfigResult{Revision: "next"}, nil
			},
		})
	}

	t.Run("valid groups reach save once", func(t *testing.T) {
		calls := 0
		w := allocationBoundaryRequest(handler(&calls), "PUT", "/api/v3/config", string(allocationBoundaryConfigBody(t)))
		if w.Code != http.StatusOK || calls != 1 {
			t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
		}
	})

	for _, tc := range []struct {
		name string
		edit func(map[string]any)
	}{
		{"unknown group kind", func(body map[string]any) {
			body["groups"].([]any)[0].(map[string]any)["kind"] = "future"
		}},
		{"allocation missing mode", func(body map[string]any) {
			delete(body["groups"].([]any)[0].(map[string]any), "mode")
		}},
		{"allocation empty mode", func(body map[string]any) {
			body["groups"].([]any)[0].(map[string]any)["mode"] = ""
		}},
		{"allocation unknown mode", func(body map[string]any) {
			body["groups"].([]any)[0].(map[string]any)["mode"] = "mystery"
		}},
		{"failover with empty mode", func(body map[string]any) {
			group := body["groups"].([]any)[0].(map[string]any)
			group["kind"] = "failover"
			group["mode"] = ""
		}},
		{"failover with rules branch", func(body map[string]any) {
			group := body["groups"].([]any)[0].(map[string]any)
			group["kind"] = "failover"
			delete(group, "mode")
			group["rules"] = []any{}
		}},
		{"allocation with rules branch", func(body map[string]any) {
			body["groups"].([]any)[0].(map[string]any)["rules"] = []any{}
		}},
		{"allocation with else branch", func(body map[string]any) {
			body["groups"].([]any)[0].(map[string]any)["else"] = map[string]any{"provider": "p1"}
		}},
		{"null groups", func(body map[string]any) {
			body["groups"] = nil
		}},
		{"case alias Groups only", func(body map[string]any) {
			groups := body["groups"]
			delete(body, "groups")
			body["Groups"] = groups
		}},
		{"case alias Groups alongside groups", func(body map[string]any) {
			body["Groups"] = body["groups"]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := copyBody(t, allocationBoundaryConfigMap())
			tc.edit(body)
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			w := allocationBoundaryRequest(handler(&calls), "PUT", "/api/v3/config", string(raw))
			if w.Code != http.StatusBadRequest || calls != 0 {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
			}
		})
	}
}

func TestAllocationControlBounds(t *testing.T) {
	t.Run("snapshot accepts allocation tree", func(t *testing.T) {
		decoded, _ := allocationBoundarySnapshotRaw(t)
		out, err := json.Marshal(decoded)
		if err != nil {
			t.Fatal(err)
		}
		var root map[string]any
		if err := json.Unmarshal(out, &root); err != nil {
			t.Fatal(err)
		}
		selection := root["selections"].([]any)[0].(map[string]any)
		if selection["allocation"] == nil {
			t.Fatal("allocation selection branch was dropped")
		}
		session := root["sessions"].([]any)[0].(map[string]any)
		if session["allocation"] == nil {
			t.Fatal("allocation session observation was dropped")
		}
		request := root["recent_requests"].([]any)[0].(map[string]any)
		if request["allocation"] == nil {
			t.Fatal("allocation request observation was dropped")
		}
	})

	t.Run("snapshot validates closed allocation DTOs", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			edit func(map[string]any)
		}{
			{"null selection allocation", func(root map[string]any) {
				root["selections"].([]any)[0].(map[string]any)["allocation"] = nil
			}},
			{"unknown preview state", func(root map[string]any) {
				root["selections"].([]any)[0].(map[string]any)["allocation"].(map[string]any)["state"] = "future"
			}},
			{"complete preview without tree", func(root map[string]any) {
				root["selections"].([]any)[0].(map[string]any)["allocation"].(map[string]any)["tree"] = nil
			}},
			{"unavailable preview with tree", func(root map[string]any) {
				allocation := root["selections"].([]any)[0].(map[string]any)["allocation"].(map[string]any)
				allocation["state"] = "unavailable"
			}},
			{"provider node with mode", func(root map[string]any) {
				node := allocationTreeItem(root)
				node["kind"] = "provider"
				node["card"] = map[string]any{"provider": "p1"}
				node["mode"] = "sequential"
			}},
			{"allocation node without mode", func(root map[string]any) {
				delete(allocationTreeItem(root), "mode")
			}},
			{"allocation node with unknown mode", func(root map[string]any) {
				allocationTreeItem(root)["mode"] = "mystery"
			}},
			{"matched condition without trace", func(root map[string]any) {
				node := allocationTreeItem(root)
				node["kind"] = "rules"
				delete(node, "mode")
				node["conditions"] = []any{map[string]any{
					"rule_id": "r1", "schedule_id": "peak", "state": "matched", "trace": nil,
				}}
			}},
			{"too many children", func(root map[string]any) {
				children := make([]any, 17)
				for i := range children {
					children[i] = map[string]any{
						"key": "route[0]/member[" + string(rune('0'+i%10)) + "]", "kind": "provider",
						"card":       map[string]any{"provider": "p1"},
						"source":     []any{map[string]any{"kind": "route", "index": 0}},
						"conditions": []any{}, "children": []any{},
					}
				}
				allocationTreeItem(root)["children"] = children
			}},
			{"legacy attempt path", func(root map[string]any) {
				attempt := allocationObservation(root)["attempts"].([]any)[0].(map[string]any)
				attempt["scope"] = "legacy"
			}},
			{"allocation attempt without path", func(root map[string]any) {
				attempt := allocationObservation(root)["attempts"].([]any)[0].(map[string]any)
				attempt["path"] = nil
			}},
			{"zero revision", func(root map[string]any) {
				allocationObservation(root)["revision"] = "0"
			}},
			{"leading zero revision", func(root map[string]any) {
				allocationObservation(root)["revision"] = "01"
			}},
			{"empty path nodes", func(root map[string]any) {
				allocationObservation(root)["path"].(map[string]any)["nodes"] = []any{}
			}},
			{"duplicate attempt", func(root map[string]any) {
				observation := allocationObservation(root)
				observation["attempts"] = append(observation["attempts"].([]any), observation["attempts"].([]any)[0])
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, raw := allocationBoundarySnapshotRaw(t)
				var root map[string]any
				if err := json.Unmarshal(raw, &root); err != nil {
					t.Fatal(err)
				}
				tc.edit(root)
				bad, err := json.Marshal(root)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := DecodeSnapshot(bad, CoreBuild{"dev", "none"}); err == nil {
					t.Fatalf("%s was accepted", tc.name)
				}
			})
		}
	})

	t.Run("request and snapshot whole-size boundaries", func(t *testing.T) {
		calls := 0
		h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
			Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
				calls++
				return ConfigResult{Revision: "next"}, nil
			},
		})
		config := allocationBoundaryConfigBody(t)
		exact := allocationBoundaryPadded(config, MaxConfigRequestBytes)
		over := allocationBoundaryPadded(config, MaxConfigRequestBytes+1)
		if w := allocationBoundaryRequest(h, "PUT", "/api/v3/config", string(exact)); w.Code != http.StatusOK || calls != 1 {
			t.Fatalf("config exact boundary status=%d calls=%d", w.Code, calls)
		}
		if w := allocationBoundaryRequest(h, "PUT", "/api/v3/config", string(over)); w.Code != http.StatusRequestEntityTooLarge || calls != 1 {
			t.Fatalf("config +1 status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
		}

		previewCalls := 0
		p := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
			PreviewRouting: func(context.Context, RoutingPreviewRequest) (RoutingPreviewResult, error) {
				previewCalls++
				return allocationBoundaryResult(), nil
			},
		})
		preview := allocationBoundaryPreviewBody(t)
		exact = allocationBoundaryPadded(preview, MaxConfigRequestBytes)
		over = allocationBoundaryPadded(preview, MaxConfigRequestBytes+1)
		if w := allocationBoundaryRequest(p, "POST", "/api/v3/routing/preview", string(exact)); w.Code != http.StatusOK || previewCalls != 1 {
			t.Fatalf("preview exact boundary status=%d calls=%d body=%s", w.Code, previewCalls, w.Body.String())
		}
		if w := allocationBoundaryRequest(p, "POST", "/api/v3/routing/preview", string(over)); w.Code != http.StatusRequestEntityTooLarge || previewCalls != 1 {
			t.Fatalf("preview +1 status=%d calls=%d body=%s", w.Code, previewCalls, w.Body.String())
		}

		_, snapshot := allocationBoundarySnapshotRaw(t)
		exact = allocationBoundaryPadded(snapshot, MaxSnapshotBytes)
		over = allocationBoundaryPadded(snapshot, MaxSnapshotBytes+1)
		if _, err := DecodeSnapshot(exact, CoreBuild{"dev", "none"}); err != nil {
			t.Fatalf("snapshot exact boundary rejected: %v", err)
		}
		if _, err := DecodeSnapshot(over, CoreBuild{"dev", "none"}); err == nil {
			t.Fatal("snapshot +1 accepted")
		}
	})

	t.Run("preview and history detail response boundaries", func(t *testing.T) {
		preview := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
			PreviewRouting: func(context.Context, RoutingPreviewRequest) (RoutingPreviewResult, error) {
				result := allocationBoundaryResult()
				result.Route.Reasons = []PreviewReason{{Code: "x", Path: ""}}
				base, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				fill := MaxRoutingPreviewBytes - 1 - len(base)
				if fill < 0 {
					t.Fatalf("preview fixture base too large: %d", len(base))
				}
				result.Route.Reasons[0].Path = strings.Repeat("a", fill)
				return result, nil
			},
		})
		body := allocationBoundaryPreviewBody(t)
		w := allocationBoundaryRequest(preview, "POST", "/api/v3/routing/preview", string(body))
		if w.Code != http.StatusOK || w.Body.Len() != MaxRoutingPreviewBytes {
			t.Fatalf("preview exact response status=%d bytes=%d", w.Code, w.Body.Len())
		}
		overPreview := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
			PreviewRouting: func(context.Context, RoutingPreviewRequest) (RoutingPreviewResult, error) {
				result := allocationBoundaryResult()
				result.Route.Reasons = []PreviewReason{{Code: "x", Path: ""}}
				base, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				result.Route.Reasons[0].Path = strings.Repeat("a", MaxRoutingPreviewBytes-len(base))
				return result, nil
			},
		})
		if w := allocationBoundaryRequest(overPreview, "POST", "/api/v3/routing/preview", string(body)); w.Code != http.StatusInternalServerError {
			t.Fatalf("preview +1 status=%d body=%s", w.Code, w.Body.String())
		}

		history := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
		WithHistory(history, HistoryAPI{Detail: func(context.Context, string) (HistoryDetail, error) {
			detail := HistoryDetail{}
			base, err := json.Marshal(detail)
			if err != nil {
				t.Fatal(err)
			}
			detail.Request.UpstreamModel = strings.Repeat("a", MaxHistoryDetailBytes-len(base))
			return detail, nil
		}})
		rec := allocationBoundaryRequest(history, "GET", "/api/v3/history/requests/"+strings.Repeat("a", 32), "")
		if rec.Code != http.StatusOK || rec.Body.Len() != MaxHistoryDetailBytes {
			t.Fatalf("history exact response status=%d bytes=%d", rec.Code, rec.Body.Len())
		}
		overHistory := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
		WithHistory(overHistory, HistoryAPI{Detail: func(context.Context, string) (HistoryDetail, error) {
			detail := HistoryDetail{}
			base, err := json.Marshal(detail)
			if err != nil {
				t.Fatal(err)
			}
			detail.Request.UpstreamModel = strings.Repeat("a", MaxHistoryDetailBytes-len(base)+1)
			return detail, nil
		}})
		rec = allocationBoundaryRequest(overHistory, "GET", "/api/v3/history/requests/"+strings.Repeat("a", 32), "")
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("history +1 status=%d", rec.Code)
		}
	})

	t.Run("malformed duplicate and unknown kinds do not mutate", func(t *testing.T) {
		valid := allocationBoundaryConfigBody(t)
		putCalls := 0
		configHandler := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
			Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
				putCalls++
				return ConfigResult{Revision: "next"}, nil
			},
		})
		duplicate := []byte(strings.Replace(string(valid), `"router_version":6`, `"router_version":6,"\u0072outer_version":6`, 1))
		unknown := []byte(strings.Replace(string(valid), `"router_version":6`, `"router_version":6,"PRIVATE_UNKNOWN":true`, 1))
		for name, body := range map[string][]byte{"duplicate": duplicate, "unknown": unknown, "malformed": []byte(`{"router_version":`)} {
			if w := allocationBoundaryRequest(configHandler, "PUT", "/api/v3/config", string(body)); w.Code != http.StatusBadRequest || putCalls != 0 {
				t.Fatalf("%s status=%d calls=%d", name, w.Code, putCalls)
			}
		}

		previewCalls := 0
		previewHandler := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
			PreviewRouting: func(context.Context, RoutingPreviewRequest) (RoutingPreviewResult, error) {
				previewCalls++
				return allocationBoundaryResult(), nil
			},
		})
		unknownKind := []byte(strings.Replace(string(allocationBoundaryPreviewBody(t)), `"kind":"allocation"`, `"kind":"future"`, 1))
		if w := allocationBoundaryRequest(previewHandler, "POST", "/api/v3/routing/preview", string(unknownKind)); w.Code != http.StatusBadRequest || previewCalls != 0 {
			t.Fatalf("unknown kind status=%d calls=%d body=%s", w.Code, previewCalls, w.Body.String())
		}
		duplicatePreview := []byte(strings.Replace(string(allocationBoundaryPreviewBody(t)), `"at":`, `"at":"2026-11-12T10:00:00Z","at":`, 1))
		if w := allocationBoundaryRequest(previewHandler, "POST", "/api/v3/routing/preview", string(duplicatePreview)); w.Code != http.StatusBadRequest || previewCalls != 0 {
			t.Fatalf("duplicate preview status=%d calls=%d", w.Code, previewCalls)
		}
	})
}

func allocationTreeItem(root map[string]any) map[string]any {
	tree := root["selections"].([]any)[0].(map[string]any)["allocation"].(map[string]any)["tree"].(map[string]any)
	return tree["items"].([]any)[0].(map[string]any)
}

func allocationObservation(root map[string]any) map[string]any {
	return root["sessions"].([]any)[0].(map[string]any)["allocation"].(map[string]any)
}

type allocationBoundarySource struct {
	snap  Snapshot
	calls int
}

func (s *allocationBoundarySource) Latest(context.Context) (Snapshot, error) {
	s.calls++
	return s.snap, nil
}

func TestAllocationControlPrivacyBoundary(t *testing.T) {
	const providerKey = "PRIVATE_PROVIDER_KEY_SENTINEL"
	const rawSession = "RAW_SESSION_SENTINEL"
	snap, _ := allocationBoundarySnapshotRaw(t)
	source := &allocationBoundarySource{snap: snap}
	getCalls, putCalls, previewCalls := 0, 0, 0
	h := NewConfigurationHandler(source, testToken, testHost, nil, ConfigurationAPI{
		Get: func(context.Context) (ConfigDocument, error) {
			getCalls++
			return ConfigDocument{
				RouterVersion: 6, Revision: "rev-current",
				Providers: []ConfigProvider{{
					ID: "p1", Protocol: protocol.OpenAIChat, Preset: nil, CacheTTLSeconds: 300,
					Auth:   ConfigAuth{Type: "api", HasKey: true, KeyHint: "sha256:public"},
					Models: []ConfigProviderModel{{Model: "m"}},
				}},
			}, nil
		},
		Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
			putCalls++
			return ConfigResult{Revision: "next"}, nil
		},
		PreviewRouting: func(context.Context, RoutingPreviewRequest) (RoutingPreviewResult, error) {
			previewCalls++
			return allocationBoundaryResult(), nil
		},
	})

	for _, tc := range []struct {
		name, method, path, body, token string
		status                          int
	}{
		{"snapshot missing token", "GET", "/api/v3/snapshot", "", "", http.StatusUnauthorized},
		{"config missing token", "GET", "/api/v3/config", "", "", http.StatusUnauthorized},
		{"config put missing token", "PUT", "/api/v3/config", string(allocationBoundaryConfigBody(t)), "", http.StatusUnauthorized},
		{"preview missing token", "POST", "/api/v3/routing/preview", string(allocationBoundaryPreviewBody(t)), "", http.StatusUnauthorized},
		{"unknown allowlist path", "GET", "/api/v3/routing/allocation", "", testToken, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			r.Host = testHost
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			} else {
				r.Header.Set("Authorization", "Bearer "+providerKey)
			}
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Session-Id", rawSession)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status || strings.Contains(w.Body.String(), providerKey) || strings.Contains(w.Body.String(), rawSession) {
				t.Fatalf("status=%d leaks=%s", w.Code, w.Body.String())
			}
		})
	}
	if source.calls != 0 || getCalls != 0 || putCalls != 0 || previewCalls != 0 {
		t.Fatalf("unauthorized requests changed state: source=%d get=%d put=%d preview=%d", source.calls, getCalls, putCalls, previewCalls)
	}

	for _, tc := range []struct {
		name, host, origin string
		status             int
	}{
		{"host", "evil.invalid", "", http.StatusForbidden},
		{"origin", testHost, "https://evil.invalid", http.StatusForbidden},
	} {
		t.Run("snapshot "+tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/api/v3/snapshot", nil)
			r.Host = tc.host
			r.Header.Set("Authorization", "Bearer "+testToken)
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status || source.calls != 0 {
				t.Fatalf("status=%d calls=%d", w.Code, source.calls)
			}
		})
	}

	r := httptest.NewRequest("GET", "/api/v3/snapshot", nil)
	r.Host = testHost
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("X-Provider-Key", providerKey)
	r.Header.Set("X-Session-Id", rawSession)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || source.calls != 1 {
		t.Fatalf("snapshot status=%d calls=%d", w.Code, source.calls)
	}
	for _, forbidden := range []string{testToken, providerKey, rawSession} {
		if strings.Contains(w.Body.String(), forbidden) {
			t.Fatalf("snapshot leaked %q", forbidden)
		}
	}
	if !strings.Contains(w.Body.String(), `"allocation"`) {
		t.Fatal("snapshot omitted allocation")
	}

	w = allocationBoundaryRequest(h, "GET", "/api/v3/config", "")
	if w.Code != http.StatusOK || getCalls != 1 {
		t.Fatalf("config status=%d calls=%d", w.Code, getCalls)
	}
	if strings.Contains(w.Body.String(), `"key":`) || strings.Contains(w.Body.String(), providerKey) {
		t.Fatalf("config leaked credential: %s", w.Body.String())
	}

	body := allocationBoundaryConfigMap()
	body["providers"].([]any)[0].(map[string]any)["auth"] = map[string]any{"type": "api", "key": providerKey}
	body["PRIVATE_UNKNOWN"] = true
	raw, _ := json.Marshal(body)
	w = allocationBoundaryRequest(h, "PUT", "/api/v3/config", string(raw))
	if w.Code != http.StatusBadRequest || putCalls != 0 || strings.Contains(w.Body.String(), providerKey) || strings.Contains(w.Body.String(), "PRIVATE_UNKNOWN") {
		t.Fatalf("config invalid leaked: %d calls=%d body=%s", w.Code, putCalls, w.Body.String())
	}
}

// TestAllocationObservationWideAttempts pins the durable recorded-attempt bound
// separately from the numeric policy send budget and the allocation path limit.
// An unlimited route may record every distinct candidate in one request, but a
// single actual path still binds at most one node per allocation group.
func TestAllocationObservationWideAttempts(t *testing.T) {
	path := &AllocationPathWire{
		Source: []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: 0}},
		Nodes: []AllocationStepWire{{
			NodeKey: "route[0]", GroupID: "alloc",
			Member:    AllocationMemberWire{Kind: "provider", ID: "a"},
			RuleEpoch: "1", BindingRevision: "1",
		}},
	}
	observation := func(attempts int) *AllocationObservation {
		out := &AllocationObservation{
			State: "bound", Scope: "allocation", Reason: "initial", Path: path,
			Revision: "1", Generation: "1",
		}
		for number := int64(1); number <= int64(attempts); number++ {
			out.Attempts = append(out.Attempts, AllocationAttemptWire{Number: number, Scope: "allocation", Path: path})
		}
		return out
	}

	if !validAllocationObservation(observation(8)) {
		t.Fatal("recorded attempts beyond the numeric send budget were rejected")
	}
	if !validAllocationObservation(observation(routepolicy.MaxRecordedAttempts)) {
		t.Fatal("the exact recorded-attempt bound was rejected")
	}
	if validAllocationObservation(observation(routepolicy.MaxRecordedAttempts + 1)) {
		t.Fatal("the recorded-attempt bound accepted one extra attempt")
	}

	waits := observation(0)
	for number := int64(1); number <= int64(routepolicy.MaxRecordedAttempts); number++ {
		waits.Waits = append(waits.Waits, AllocationWaitWire{Attempt: number, Kind: "capacity"})
	}
	for number := int64(1); number <= int64(routepolicy.MaxRecordedAttempts); number++ {
		waits.Waits = append(waits.Waits, AllocationWaitWire{Attempt: number, Kind: "upstream_429"})
	}
	if !validAllocationObservation(waits) {
		t.Fatal("the exact wait bound was rejected")
	}
	waits.Waits = append(waits.Waits, AllocationWaitWire{Attempt: routepolicy.MaxRecordedAttempts + 1, Kind: "capacity"})
	if validAllocationObservation(waits) {
		t.Fatal("the wait bound accepted one extra wait")
	}

	// Path nodes keep their established allocation depth bound; only the
	// recorded attempt list widens.
	tooManyNodes := observation(0)
	nodes := append([]AllocationStepWire(nil), path.Nodes...)
	for i := 0; i <= routepolicy.MaxDepth; i++ {
		nodes = append(nodes, AllocationStepWire{
			NodeKey: "route[0]/node[" + string(rune('0'+i)) + "]", GroupID: "alloc" + string(rune('0'+i)),
			Member:    AllocationMemberWire{Kind: "provider", ID: "a"},
			RuleEpoch: "1", BindingRevision: "1",
		})
	}
	tooManyNodes.Path = &AllocationPathWire{Source: path.Source, Nodes: nodes}
	if validAllocationObservation(tooManyNodes) {
		t.Fatal("the allocation path node bound widened with the attempt list")
	}
}
