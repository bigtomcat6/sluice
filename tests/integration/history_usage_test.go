package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"net/http"
	"path/filepath"
	"testing"
)

func TestHistoryExtremeAttemptUsageRemainsReadableAndExactOnDisk(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	defer func() { stop() }()
	doc, e := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if e != nil {
		t.Fatal(e)
	}
	doc.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	doc.Links[0].Attempts = 2
	failoverPut(t, f, doc)
	var response map[string]json.RawMessage
	if e = json.Unmarshal([]byte(configuredWire(t, "final-response.json")), &response); e != nil {
		t.Fatal(e)
	}
	response["usage"] = json.RawMessage(`{"prompt_tokens":9223372036854775807,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0}}`)
	body, e := json.Marshal(response)
	if e != nil {
		t.Fatal(e)
	}
	f.spy.mu.Lock()
	f.spy.responses["Bearer synthetic-chat-key"] = reply{status: 200, contentType: "application/json", reader: bytes.NewReader(body)}
	f.spy.mu.Unlock()
	status, _, e := tgPostRaw(base, "huge-usage-private-session", `{"model":"deepseek","messages":[{"role":"user","content":"huge-usage-private-prompt"}]}`)
	if e != nil || status != 200 {
		t.Fatal(status, e)
	}
	// main's completion enqueue is asynchronous (R4); read the same exact
	// history assertions only after the accepted terminal metadata is durable.
	waitForTerminalRecord(t, filepath.Join(f.StateDir, platform.DatabaseName), 1)
	page := queryHistory(t, f, `{"limit":1}`)
	if len(page.Items) != 1 {
		t.Fatal("missing history")
	}
	id := page.Items[0].RequestID
	code, raw, e := c2HTTP(f, http.MethodGet, "/api/v3/history/requests/"+id, nil)
	if e != nil || code != 200 {
		t.Fatal(code, e)
	}
	var envelope struct {
		Attempts []struct {
			Prompt   json.RawMessage `json:"prompt_tokens"`
			Cached   json.RawMessage `json:"cached_tokens"`
			Output   json.RawMessage `json:"output_tokens"`
			Provider string          `json:"provider"`
			Status   string          `json:"status"`
		} `json:"attempts"`
		Total struct {
			Known  bool            `json:"known"`
			Prompt json.RawMessage `json:"prompt_tokens"`
		} `json:"attempt_usage"`
	}
	if e = json.Unmarshal(raw, &envelope); e != nil {
		t.Fatal(e)
	}
	if len(envelope.Attempts) != 1 || string(envelope.Attempts[0].Prompt) != "null" || string(envelope.Attempts[0].Cached) != "0" || string(envelope.Attempts[0].Output) != "1" || envelope.Attempts[0].Provider != "a" || envelope.Attempts[0].Status != "completed" || envelope.Total.Known || string(envelope.Total.Prompt) != "null" {
		t.Fatalf("unsafe history projection %s", raw)
	}
	f.spy.mu.Lock()
	calls := len(f.spy.attempts)
	f.spy.mu.Unlock()
	if calls != 1 {
		t.Fatal("projection caused another dispatch", calls)
	}
	for _, sentinel := range []string{"huge-usage-private-session", "huge-usage-private-prompt", "synthetic-chat-key"} {
		if bytes.Contains(raw, []byte(sentinel)) {
			t.Fatal("private history data")
		}
	}
	stop()
	st, e := store.Open(filepath.Join(f.StateDir, platform.DatabaseName))
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	attempts, e := st.ReadAttempts(context.Background(), id)
	if e != nil || len(attempts) != 1 || attempts[0].PromptTokens == nil || *attempts[0].PromptTokens != 9223372036854775807 {
		t.Fatal("durable integer rounded or discarded", attempts, e)
	}
}
