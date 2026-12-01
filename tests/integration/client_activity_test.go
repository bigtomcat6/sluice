package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"sluice/internal/control"
	"net/http"
	"strings"
	"testing"
)

func clientReport(t *testing.T, f *configuredCoreFixture) control.ClientActivityReport {
	t.Helper()
	code, raw, e := c2HTTP(f, "GET", control.ClientActivityPath, nil)
	var out control.ClientActivityReport
	if e != nil || code != 200 || json.Unmarshal(raw, &out) != nil {
		t.Fatalf("activity %d %v %s", code, e, raw)
	}
	for _, sentinel := range []string{t16ControlToken, t16DataToken, "CLIENT_PRIVATE_PROMPT", "CLIENT_PRIVATE_SESSION", "synthetic-chat-key"} {
		if bytes.Contains(raw, []byte(sentinel)) {
			t.Fatal("activity leaked sentinel")
		}
	}
	return out
}
func TestClientDiagnosticsEndToEnd(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	defer func() { stop() }()
	initial := clientReport(t, f)
	if len(initial.Clients) != 0 {
		t.Fatal("startup activity invented")
	}
	post := func(marker, token, body string) int {
		t.Helper()
		r, _ := http.NewRequest("POST", base+"/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Opencode-Session", "CLIENT_PRIVATE_SESSION")
		if marker != "" {
			r.Header.Set("X-ModelRouter-Client", marker)
		}
		resp, e := f.client.Do(r)
		if e != nil {
			t.Fatal(e)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	body := `{"model":"deepseek","messages":[{"role":"user","content":"CLIENT_PRIVATE_PROMPT"}]}`
	if code := post("opencode", "wrong-token", body); code != 401 {
		t.Fatal(code)
	}
	if len(clientReport(t, f).Clients) != 0 {
		t.Fatal("bad auth polluted observation")
	}
	if code := post("opencode", t16DataToken, body); code != 200 {
		t.Fatal(code)
	}
	r := clientReport(t, f)
	if len(r.Clients) != 1 || r.Clients[0].LastOutcome != "completed" || r.Clients[0].LastAdmission != "accepted" || r.Clients[0].LastRequestID == nil {
		t.Fatalf("marked=%+v", r)
	}
	before := configuredFinalSnapshot(t, f)
	if code := post("", t16DataToken, body); code != 200 {
		t.Fatal(code)
	}
	after := configuredFinalSnapshot(t, f)
	if len(after.Sessions) != 1 || len(before.Sessions) != 1 || after.Sessions[0].SessionHash != before.Sessions[0].SessionHash {
		t.Fatal("marker changed session identity")
	}
	if len(clientReport(t, f).Clients) != 2 {
		t.Fatal("unmarked traffic not separate")
	}
	f.spy.mu.Lock()
	f.spy.failHost = "chat.example.invalid"
	f.spy.mu.Unlock()
	if code := post("opencode", t16DataToken, body); code != 502 {
		t.Fatal("failed upstream", code)
	}
	r = clientReport(t, f)
	if r.Clients[0].LastOutcome != "failed" || r.Clients[0].LastAdmission != "accepted" {
		t.Fatal("failed request not observed")
	}
	if code := post("opencode", t16DataToken, `{"model":"deepseek","messages":null}`); code != 400 {
		t.Fatal(code)
	}
	r = clientReport(t, f)
	if r.Clients[0].LastAdmission != "rejected" {
		t.Fatal("validation rejection missing")
	}
	id := r.Clients[0].LastRequestID
	if code := post("unknown", t16DataToken, body); code != 400 {
		t.Fatal(code)
	}
	if current := clientReport(t, f).Clients[0].LastRequestID; current != id {
		t.Fatal("invalid marker polluted observation")
	}
	stop()
	_, stop = startConfiguredCore(t, f)
	r = clientReport(t, f)
	if len(r.Clients) != 0 || r.ServerEpoch == initial.ServerEpoch {
		t.Fatal("restart retained observation")
	}
	if strings.Contains(f.stderr.String(), "CLIENT_PRIVATE_PROMPT") || strings.Contains(f.stderr.String(), "CLIENT_PRIVATE_SESSION") {
		t.Fatal("logs leaked sentinel")
	}
}
