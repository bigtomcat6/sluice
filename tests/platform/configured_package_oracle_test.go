package platform_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/jsonstrict"
)

// Synthetic client definitions; RawMessage preserves the opaque schema integer.
const configuredTools = `[{"type":"function","function":{"name":"read_file","description":"Read a synthetic in-memory file.","parameters":{"type":"object","properties":{"path":{"type":"string"},"exact":{"type":"integer","const":9007199254740993}},"required":["path","exact"],"additionalProperties":false},"strict":true}}]`
const configuredModels = `{"object":"list","data":[{"id":"code","object":"model","owned_by":"local","limit":{"context":65536,"output":8192}},{"id":"plan","object":"model","owned_by":"local","limit":{"context":65536,"output":8192}},{"id":"review","object":"model","owned_by":"local","limit":{"context":32768,"output":4096}}]}`

func configuredToolsReason(raw json.RawMessage) string {
	if !configuredJSONEqual(raw, []byte(configuredTools)) {
		return "artifact oracle: tool definitions changed"
	}
	return ""
}

func configuredModelsValid(raw []byte) bool {
	if jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return false
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(raw, &root) != nil || len(root) != 2 || string(root["object"]) != `"list"` {
		return false
	}
	var rows []map[string]json.RawMessage
	if json.Unmarshal(root["data"], &rows) != nil || len(rows) != 3 {
		return false
	}
	for i, id := range []string{"code", "plan", "review"} {
		row := rows[i]
		if len(row) != 4 || string(row["id"]) != `"`+id+`"` || string(row["object"]) != `"model"` || string(row["owned_by"]) != `"local"` {
			return false
		}
		context, output := int64(65536), int64(8192)
		if id == "review" {
			context, output = 32768, 4096
		}
		var limit map[string]int64
		if json.Unmarshal(row["limit"], &limit) != nil || len(limit) != 2 || limit["context"] != context || limit["output"] != output {
			return false
		}
	}
	return true
}

func configuredJSONEqual(raw, expected []byte) bool {
	if jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return false
	}
	decode := func(b []byte) any {
		var v any
		d := json.NewDecoder(bytes.NewReader(b))
		d.UseNumber()
		if d.Decode(&v) != nil {
			return nil
		}
		return v
	}
	// Marshal canonicalizes object key ordering without rounding schema numbers.
	a, _ := json.Marshal(decode(raw))
	b, _ := json.Marshal(decode(expected))
	return bytes.Equal(a, b)
}

type configuredOracleTransport func(*http.Request) (*http.Response, error)

func (f configuredOracleTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestConfiguredToolsOracleRejectsMutations(t *testing.T) {
	mutations := map[string]string{
		"missing": "", "null": "null", "empty": "[]",
		"type":        strings.Replace(configuredTools, `"type":"function"`, `"type":"other"`, 1),
		"name":        strings.Replace(configuredTools, "read_file", "other_tool", 1),
		"description": strings.Replace(configuredTools, "Read a synthetic in-memory file.", "", 1),
		"schema":      strings.Replace(configuredTools, "9007199254740993", "9007199254740992", 1),
		"strict":      strings.Replace(configuredTools, `"strict":true`, `"strict":false`, 1),
	}
	for name, tools := range mutations {
		t.Run(name, func(t *testing.T) {
			// A real HTTP request reaches the same oracle used by the package's
			// fake backend. It still returns a tool fixture at 200: HTTP failure
			// cannot masquerade as expected selected-upstream failure success.
			reasons := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct{ Tools json.RawMessage }
				if json.NewDecoder(r.Body).Decode(&body) != nil {
					t.Error("synthetic request decode")
				}
				reasons <- configuredToolsReason(body.Tools)
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"choices":[{"message":{"tool_calls":[{"id":"read-1","type":"function","function":{"name":"read_file","arguments":"{}"}}]}}]}`)
			}))
			defer srv.Close()
			body := `{}`
			if tools != "" {
				body = `{"tools":` + tools + `}`
			}
			resp, err := srv.Client().Post(srv.URL, "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatal("fixture status changed")
			}
			if <-reasons == "" {
				t.Fatal("tools oracle accepted mutated definitions")
			}
		})
	}
	if reason := configuredToolsReason(json.RawMessage(configuredTools)); reason != "" {
		t.Fatal("valid synthetic definitions rejected", reason)
	}
}

func TestConfiguredModelsOracleRejectsMutations(t *testing.T) {
	for name, body := range map[string]string{
		"additional":      strings.Replace(configuredModels, `}]}`, `},{"id":"extra","object":"model","owned_by":"local"}]}`, 1),
		"duplicate-model": strings.Replace(configuredModels, `}]}`, `},{"id":"plan","object":"model","owned_by":"local"}]}`, 1),
		"null":            `{"object":"list","data":null,"id":"plan"}`,
		"malformed":       configuredModels + `!`,
		"duplicate-key":   strings.Replace(configuredModels, `"id":"plan"`, `"id":"other","id":"plan"`, 1),
		"owner":           strings.Replace(configuredModels, `"local"`, `"other"`, 1),
		"object":          strings.Replace(configuredModels, `"model"`, `"other"`, 1),
		"root":            strings.Replace(configuredModels, `"list"`, `"other"`, 1),
		"extra-field":     strings.Replace(configuredModels, `"object":"list"`, `"unexpected":true,"object":"list"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if configuredModelsValid([]byte(body)) {
				t.Fatal("models oracle accepted invalid listing")
			}
		})
	}
	if !configuredModelsValid([]byte(configuredModels)) {
		t.Fatal("valid model listing rejected")
	}
}
