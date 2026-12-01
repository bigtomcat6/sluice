package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func usageValueRequest(method, uri, token, body string) *http.Request {
	r := httptest.NewRequest(method, uri, strings.NewReader(body))
	r.Host = testHost
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

func usageValueReader(response UsageValueResponse, calls *int) func(context.Context) (UsageValueResponse, error) {
	return func(context.Context) (UsageValueResponse, error) {
		*calls++
		return response, nil
	}
}

func TestUsageValueHandlerBoundary(t *testing.T) {
	usd := 12.5
	var calls int
	response := UsageValueResponse{Accounts: []UsageValueAccount{{
		ProviderID: "fake",
		Cumulative: UsageValueAmount{USD: &usd, Status: "complete"},
		Last30Days: UsageValueAmount{USD: nil, Status: "partial"},
	}}}
	h := WithUsageValue(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), usageValueReader(response, &calls))

	for _, tc := range []struct {
		name, method, uri, token, body string
		status                         int
		calls                          int
	}{
		{"success", http.MethodGet, UsageValuePath, testToken, "", 200, 1},
		{"unauthorized", http.MethodGet, UsageValuePath, "", "", 401, 0},
		{"post", http.MethodPost, UsageValuePath, testToken, "", 405, 0},
		{"query", http.MethodGet, UsageValuePath + "?x=1", testToken, "", 404, 0},
		{"suffix", http.MethodGet, UsageValuePath + "/x", testToken, "", 404, 0},
		{"trailing slash", http.MethodGet, UsageValuePath + "/", testToken, "", 404, 0},
		{"body", http.MethodGet, UsageValuePath, testToken, `{}`, 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls = 0
			w := httptest.NewRecorder()
			h.ServeHTTP(w, usageValueRequest(tc.method, tc.uri, tc.token, tc.body))
			if w.Code != tc.status || calls != tc.calls {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
			}
			if tc.status == 405 && w.Header().Get("Allow") != "GET" {
				t.Fatalf("Allow = %q", w.Header().Get("Allow"))
			}
			if tc.status == 200 {
				if w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("headers = %v", w.Header())
				}
				var wire struct {
					Accounts []struct {
						ProviderID string `json:"provider_id"`
						Cumulative struct {
							USD    *float64 `json:"usd"`
							Status string   `json:"status"`
						} `json:"cumulative"`
						Last30Days struct {
							USD    *float64 `json:"usd"`
							Status string   `json:"status"`
						} `json:"last_30_days"`
					} `json:"accounts"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &wire); err != nil || len(wire.Accounts) != 1 ||
					wire.Accounts[0].ProviderID != "fake" || wire.Accounts[0].Cumulative.USD == nil ||
					*wire.Accounts[0].Cumulative.USD != usd || wire.Accounts[0].Cumulative.Status != "complete" ||
					wire.Accounts[0].Last30Days.USD != nil || wire.Accounts[0].Last30Days.Status != "partial" {
					t.Fatalf("wire=%+v err=%v body=%s", wire, err, w.Body.String())
				}
				// The nullable amount must carry an explicit null member, not an
				// omitted field: an older schema checker and the new decoder both
				// require presence.
				var raw struct {
					Accounts []struct {
						Last30Days map[string]json.RawMessage `json:"last_30_days"`
					} `json:"accounts"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
					t.Fatal(err)
				}
				amount := raw.Accounts[0].Last30Days
				if amount == nil {
					t.Fatal("last_30_days missing")
				}
				if value, present := amount["usd"]; !present || string(value) != "null" {
					t.Fatalf("last_30_days.usd = %s present=%v", value, present)
				}
			}
		})
	}

	missing := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
	w := httptest.NewRecorder()
	missing.ServeHTTP(w, usageValueRequest(http.MethodGet, UsageValuePath, testToken, ""))
	if w.Code != 404 || !strings.Contains(w.Body.String(), "usage_unsupported") {
		t.Fatalf("missing capability status=%d body=%s", w.Code, w.Body.String())
	}

	failing := WithUsageValue(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func(context.Context) (UsageValueResponse, error) {
		return UsageValueResponse{}, errors.New("private failure detail")
	})
	w = httptest.NewRecorder()
	failing.ServeHTTP(w, usageValueRequest(http.MethodGet, UsageValuePath, testToken, ""))
	if w.Code != 503 || strings.Contains(w.Body.String(), "private failure detail") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("failure status=%d headers=%v body=%s", w.Code, w.Header(), w.Body.String())
	}
}

func TestUsageValueEmptyAccounts(t *testing.T) {
	for _, response := range []UsageValueResponse{{}, {Accounts: []UsageValueAccount{}}} {
		var calls int
		h := WithUsageValue(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), usageValueReader(response, &calls))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, usageValueRequest(http.MethodGet, UsageValuePath, testToken, ""))
		if w.Code != 200 || w.Body.String() != `{"accounts":[]}` {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("cache-control = %q", w.Header().Get("Cache-Control"))
		}
	}
}

func TestUsageValueBoundsFailClosed(t *testing.T) {
	amount := UsageValueAmount{USD: nil, Status: "partial"}
	t.Run("accounts", func(t *testing.T) {
		accounts := make([]UsageValueAccount, MaxUsageValueAccounts+1)
		for i := range accounts {
			accounts[i] = UsageValueAccount{ProviderID: "p", Cumulative: amount, Last30Days: amount}
		}
		var calls int
		h := WithUsageValue(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), usageValueReader(UsageValueResponse{Accounts: accounts}, &calls))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, usageValueRequest(http.MethodGet, UsageValuePath, testToken, ""))
		if w.Code != 503 || calls != 1 || strings.Contains(w.Body.String(), "provider_id") {
			t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
		}
	})
	t.Run("bytes", func(t *testing.T) {
		// 3000 long provider IDs stay below the account bound but exceed the
		// response byte bound, so the read must fail instead of returning a
		// truncated account list.
		accounts := make([]UsageValueAccount, 3000)
		for i := range accounts {
			accounts[i] = UsageValueAccount{
				ProviderID: "p" + strings.Repeat("x", 63),
				Cumulative: amount,
				Last30Days: amount,
			}
		}
		var calls int
		h := WithUsageValue(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), usageValueReader(UsageValueResponse{Accounts: accounts}, &calls))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, usageValueRequest(http.MethodGet, UsageValuePath, testToken, ""))
		if w.Code != 503 || calls != 1 || !strings.Contains(w.Body.String(), "usage_unavailable") {
			t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
		}
	})
}

// TestUsageValueWireMatchesOpenAPI checks the actual response against the
// OpenAPI component, not only the Go DTO shape: closed objects, required
// members, nullable usd, the status enum and the account bound.
func TestUsageValueWireMatchesOpenAPI(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	usd := 12.5
	for _, response := range []UsageValueResponse{
		{Accounts: []UsageValueAccount{{
			ProviderID: "fake",
			Cumulative: UsageValueAmount{USD: &usd, Status: "complete"},
			Last30Days: UsageValueAmount{USD: nil, Status: "partial"},
		}}},
		{Accounts: []UsageValueAccount{}},
	} {
		var calls int
		h := WithUsageValue(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), usageValueReader(response, &calls))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, usageValueRequest(http.MethodGet, UsageValuePath, testToken, ""))
		if w.Code != 200 {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var value map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil {
			t.Fatal(err)
		}
		assertUsageValueSchema(t, schemas, "UsageValueResponse", value)
	}
}

// assertUsageValueSchema validates only the closed shape declared for this
// endpoint family; it deliberately does not add a general JSON Schema engine.
func assertUsageValueSchema(t *testing.T, schemas map[string]map[string]any, name string, value map[string]any) {
	t.Helper()
	if err := validateUsageValueSchema(schemas, name, value); err != nil {
		t.Fatal(err)
	}
}

func validateUsageValueSchema(schemas map[string]map[string]any, name string, value any) error {
	schema := schemas[name]
	properties, _ := schema["properties"].(map[string]any)
	required := schemaStrings(schema["required"])
	object, ok := value.(map[string]any)
	if !ok {
		return errors.New(name + " must be an object")
	}
	if len(object) != len(properties) {
		return errors.New(name + " properties differ from schema")
	}
	for key := range required {
		if _, ok := object[key]; !ok {
			return errors.New(name + " missing required " + key)
		}
	}
	for key, raw := range object {
		property, ok := properties[key].(map[string]any)
		if !ok {
			return errors.New(name + " has unknown property " + key)
		}
		if err := validateUsageValueProperty(schemas, property, raw); err != nil {
			return err
		}
	}
	return nil
}

func validateUsageValueProperty(schemas map[string]map[string]any, property map[string]any, value any) error {
	if ref, ok := property["$ref"].(string); ok {
		name := ref[strings.LastIndex(ref, "/")+1:]
		return validateUsageValueSchema(schemas, name, value)
	}
	if anyOf, ok := property["anyOf"].([]any); ok {
		for _, branch := range anyOf {
			entry, _ := branch.(map[string]any)
			if entry["type"] == "null" && value == nil {
				return nil
			}
			if entry["type"] == "number" {
				if _, ok := value.(float64); ok {
					return nil
				}
			}
		}
		return errors.New("value does not match nullable number")
	}
	switch property["type"] {
	case "array":
		items, _ := property["items"].(map[string]any)
		array, ok := value.([]any)
		if !ok {
			return errors.New("value is not an array")
		}
		if maxItems, ok := property["maxItems"].(float64); ok && len(array) > int(maxItems) {
			return errors.New("value exceeds the schema maxItems bound")
		}
		for _, item := range array {
			if err := validateUsageValueProperty(schemas, items, item); err != nil {
				return err
			}
		}
		return nil
	case "string":
		if _, ok := value.(string); !ok {
			return errors.New("value is not a string")
		}
		if enum, ok := property["enum"].([]any); ok {
			found := false
			for _, entry := range enum {
				if entry == value {
					found = true
					break
				}
			}
			if !found {
				return errors.New("value is outside the enum")
			}
		}
		return nil
	}
	return nil
}

func TestUsageValueOpenAPI(t *testing.T) {
	doc := readOpenAPI(t)
	var parsed struct {
		Paths map[string]map[string]struct {
			Security  []map[string][]string      `json:"security"`
			Params    []any                      `json:"parameters"`
			Responses map[string]json.RawMessage `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(doc, &parsed); err != nil {
		t.Fatal(err)
	}
	path := parsed.Paths[UsageValuePath]
	get, ok := path["get"]
	if !ok || len(get.Security) != 1 || get.Security[0]["controlToken"] == nil || len(get.Params) != 0 {
		t.Fatalf("usage value OpenAPI path=%+v", path)
	}
	for _, status := range []string{"200", "400", "401", "403", "404", "405", "503"} {
		if _, ok := get.Responses[status]; !ok {
			t.Fatalf("missing usage value response %s", status)
		}
	}
	if len(parsed.Paths[UsageValuePath]) != 1 {
		t.Fatalf("usage value must declare exactly one method: %+v", path)
	}
}
