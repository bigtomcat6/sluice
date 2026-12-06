package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"sluice/internal/platform"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"time"

	"io"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestFailoverEndToEndTTLHistoryUsageAndRestart(t *testing.T) { failoverEndToEnd(t, false) }
func TestFailoverEndToEndTargetGroupAndTTL(t *testing.T)         { failoverEndToEnd(t, true) }
func failoverEndToEnd(t *testing.T, grouped bool) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	if grouped {
		g := tgGroup()
		g.DefaultTarget = "a"
		tgAttachGroup(t, f, g, []string{"deepseek"}, map[string]string{"deepseek": "a"})
	}
	base, stop := startConfiguredCore(t, f)
	defer func() { stop() }()
	doc, e := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if e != nil {
		t.Fatal(e)
	}
	doc.Links[0].Providers = nil
	doc.Links[0].Failover = nil
	if grouped {
		// Keep the converted rules-group card and append the real backup.
		doc.Links[0].Route = append(doc.Links[0].Route, routepolicy.Card{Provider: "b"})
	} else {
		doc.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	}
	doc.Links[0].Attempts = 2
	failoverPut(t, f, doc)
	statusConfig, configRaw, configErr := c2HTTP(f, "GET", "/api/v3/config", nil)
	var configWire struct{ Links []map[string]json.RawMessage }
	if configErr != nil || statusConfig != 200 || json.Unmarshal(configRaw, &configWire) != nil {
		t.Fatal("config GET failed", configErr)
	}
	if len(configWire.Links) == 0 || configWire.Links[0]["providers"] != nil {
		t.Fatal("config GET exposed obsolete route membership")
	}
	saved, readErr := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if readErr != nil || saved.Version != credentials.RouterVersionCurrent || len(saved.Links[0].Providers) != 0 {
		t.Fatal("config save retained obsolete membership", readErr)
	}
	f.spy.mu.Lock()
	f.spy.responses["Bearer synthetic-chat-key"] = reply{status: 429, contentType: "application/json", reader: strings.NewReader(`{"error":"FAILOVER_RAW_PRIVATE","usage":{"prompt_tokens":7,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":2}}}`)}
	f.spy.mu.Unlock()
	post := func(session, role string) int {
		t.Helper()
		r, _ := http.NewRequest("POST", base+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek","messages":[{"role":"`+role+`","content":"FAILOVER_PRIVATE_PROMPT"}]}`))
		r.Header.Set("Authorization", "Bearer "+t16DataToken)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Session-ID", session)
		resp, e := f.client.Do(r)
		if e != nil {
			t.Fatal(e)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	if post("FAILOVER_PRIVATE_SESSION", "user") != 200 {
		t.Fatal("backup failed")
	}
	s := configuredTerminalSnapshot(t, f)
	if len(s.RecentRequests) != 1 || s.RecentRequests[0].AttemptCount != 2 || s.RecentRequests[0].EffectiveProvider == nil || *s.RecentRequests[0].EffectiveProvider != "b" || s.Selections[0].Current != "a" || len(s.Sessions) != 1 || s.Sessions[0].Provider != "b" {
		t.Fatalf("selection/effective/binding %#v", s.RecentRequests)
	}
	status, raw, e := c2HTTP(f, "GET", "/api/v3/history/requests/"+s.RecentRequests[0].RequestID, nil)
	var detail control.HistoryDetail
	if e != nil || status != 200 || json.Unmarshal(raw, &detail) != nil || len(detail.Attempts) != 2 || detail.Attempts[0].UpstreamStatus == nil || *detail.Attempts[0].UpstreamStatus != 429 {
		t.Fatal(status, e, string(raw))
	}
	// Two different providers serve the same frozen public model; the failed
	// row keeps its real status and explicit unknown usage.
	if detail.Attempts[0].Provider != "a" || detail.Attempts[1].Provider != "b" || detail.Attempts[0].Model != detail.Attempts[1].Model || detail.Attempts[0].UpstreamModel == detail.Attempts[1].UpstreamModel {
		t.Fatalf("same public-model/different provider attempts=%+v", detail.Attempts)
	}
	if detail.Attempts[0].Status != "failed" || detail.Attempts[1].Status != "completed" || detail.Request.AttemptCount != 2 || detail.Request.Provider != "a" || detail.Request.EffectiveProvider == nil || *detail.Request.EffectiveProvider != "b" || detail.Request.FailoverState != "used" {
		t.Fatalf("selected/admitted/effective/attempts=%+v %+v", detail.Request, detail.Attempts)
	}
	// The bounded error body carries factual attempt usage; the successful
	// reply has none and must stay explicitly unknown rather than zero.
	if detail.Attempts[0].UsageState == nil || *detail.Attempts[0].UsageState != "complete" || detail.Attempts[0].PromptTokens == nil || *detail.Attempts[0].PromptTokens != 7 || detail.Attempts[0].CachedTokens == nil || *detail.Attempts[0].CachedTokens != 2 || detail.Attempts[0].OutputTokens == nil || *detail.Attempts[0].OutputTokens != 1 {
		t.Fatalf("failed attempt usage not factual: %+v", detail.Attempts[0])
	}
	if detail.Attempts[1].PromptTokens != nil || detail.Attempts[1].CachedTokens != nil || detail.Attempts[1].OutputTokens != nil || detail.Attempts[1].UsageState == nil || *detail.Attempts[1].UsageState != "missing" {
		t.Fatalf("successful attempt usage fabricated: %+v", detail.Attempts[1])
	}
	if detail.Request.Usage.PromptTokens != nil || detail.Request.Usage.State == nil || *detail.Request.Usage.State != "missing" {
		t.Fatalf("logical reply usage fabricated: %+v", detail.Request.Usage)
	}
	for _, sentinel := range []string{"FAILOVER_RAW_PRIVATE", "FAILOVER_PRIVATE_PROMPT", "FAILOVER_PRIVATE_SESSION", "synthetic-chat-key", "synthetic-code-key"} {
		if bytes.Contains(raw, []byte(sentinel)) {
			t.Fatal("history leaked sentinel")
		}
	}
	if grouped && (detail.Decision.Source != "target_group" || detail.Decision.GroupID == nil) {
		t.Fatal("group trace lost")
	}
	if post("FAILOVER_PRIVATE_SESSION", "assistant") != 200 {
		t.Fatal("continuation failed")
	}
	f.spy.mu.Lock()
	calls := append([]configuredAttempt{}, f.spy.attempts...)
	f.spy.mu.Unlock()
	if len(calls) != 3 || calls[0].host != "chat.example.invalid" || calls[1].host != "code.example.invalid" || calls[2].host != "code.example.invalid" || calls[0].session != detail.Request.SessionHash || calls[1].session != "" {
		t.Fatal("attempt sequence or HMAC changed", len(calls))
	}
	status, raw, e = c2HTTP(f, "GET", "/api/v3/providers/a/health", nil)
	var report control.ProviderHealth
	if e != nil || status != 200 || json.Unmarshal(raw, &report) != nil || len(report.Observations) != 1 || report.Observations[0].State != "cooling" {
		t.Fatal(status, e, string(raw))
	}
	stop()
	base, stop = startConfiguredCore(t, f)
	status, raw, e = c2HTTP(f, "GET", "/api/v3/providers/a/health", nil)
	if e != nil || status != 200 || json.Unmarshal(raw, &report) != nil || len(report.Observations) != 0 {
		t.Fatal("restart health not unknown", status, e)
	}
	f.spy.mu.Lock()
	count := len(f.spy.attempts)
	f.spy.mu.Unlock()
	if count != 3 {
		t.Fatal("restart replay", count)
	}
	// Cooling and recovery owners are memory-only: a fresh session may dispatch
	// the previously cooled admitted provider again in place.
	f.spy.mu.Lock()
	f.spy.responses["Bearer synthetic-chat-key"] = reply{status: 200, body: configuredWire(t, "final-response.json")}
	f.spy.mu.Unlock()
	if post("FAILOVER_AFTER_RESTART", "user") != 200 {
		t.Fatal("restart did not clear cooling/owners")
	}
	f.spy.mu.Lock()
	calls = append([]configuredAttempt{}, f.spy.attempts...)
	f.spy.mu.Unlock()
	if len(calls) != 4 || calls[3].host != "chat.example.invalid" {
		t.Fatal("post-restart dispatch did not probe the original provider", len(calls))
	}
	assertSafeCoreLogs(t, f.stderr.String())
}

func TestFailoverTelemetryFailureAfterReply(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	defer stop()
	f.expectedStopExit = 3
	doc, e := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if e != nil {
		t.Fatal(e)
	}
	doc.Links[0].Failover = nil
	doc.Links[0].Providers = nil
	doc.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	doc.Links[0].Attempts = 2
	failoverPut(t, f, doc)
	db, e := sql.Open("sqlite", filepath.Join(f.StateDir, platform.DatabaseName))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	// The Core's metadata retry may be writing while this connection changes
	// the fault trigger; wait for that bounded write instead of failing the
	// fixture with SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	if _, e = db.Exec(waitBusyTimeoutPragma()); e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(`CREATE TRIGGER fail_terminal BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'test'); END`); e != nil {
		t.Fatal(e)
	}
	defer db.Exec(`DROP TRIGGER IF EXISTS fail_terminal`)
	f.spy.mu.Lock()
	f.spy.failHost = "chat.example.invalid"
	f.spy.mu.Unlock()
	// The held finalize gate waits up to 5s, exactly the fixture client's
	// timeout. This request needs a client bounded above that wait so a slow
	// runner observes the intended 503 instead of a client-side timeout.
	client := &http.Client{Transport: f.client.Transport, Timeout: waitBudget(10 * time.Second)}
	post := func(role string) (int, []byte) {
		t.Helper()
		r, _ := http.NewRequest("POST", base+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek","messages":[{"role":"`+role+`","content":"`+fpPendingSentinel+`"}]}`))
		r.Header.Set("Authorization", "Bearer "+t16DataToken)
		r.Header.Set("X-Session-ID", "barrier-session")
		r.Header.Set("Content-Type", "application/json")
		resp, e := client.Do(r)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		raw, e := io.ReadAll(resp.Body)
		if e != nil {
			t.Fatal(e)
		}
		return resp.StatusCode, raw
	}
	if status, raw := post("user"); status != 200 || !json.Valid(raw) {
		t.Fatal("reply overwritten", status, string(raw))
	}
	if status, raw := post("assistant"); status != 503 || !bytes.Contains(raw, []byte("session_finalize_pending")) {
		t.Fatal(status, string(raw))
	}
	f.spy.mu.Lock()
	count := len(f.spy.attempts)
	f.spy.mu.Unlock()
	if count != 2 {
		t.Fatal("pending request dispatched", count)
	}
	if _, e = db.Exec(`DROP TRIGGER fail_terminal`); e != nil {
		t.Fatal(e)
	}
	deadline := time.Now().Add(waitBudget(4 * time.Second))
	for {
		var terminal int
		if e = db.QueryRow(`SELECT COUNT(*) FROM request_records WHERE status='completed' AND finalization_hash IS NOT NULL`).Scan(&terminal); e != nil {
			t.Fatal(e)
		}
		if terminal == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("metadata never retried")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status, _ := post("assistant"); status != 200 {
		t.Fatal(status)
	}
	f.spy.mu.Lock()
	count = len(f.spy.attempts)
	f.spy.mu.Unlock()
	if count != 3 {
		t.Fatal("metadata retry resent network", count)
	}
	var completedID string
	if e = db.QueryRow(`SELECT request_id FROM request_records WHERE status='completed' ORDER BY started_at_ms LIMIT 1`).Scan(&completedID); e != nil {
		t.Fatal(e)
	}
	if status, raw, e := c2HTTP(f, "GET", "/api/v3/history/requests/"+completedID, nil); e != nil || status != 200 || bytes.Contains(raw, []byte(fpPendingSentinel)) || bytes.Contains(raw, []byte("synthetic-chat-key")) || bytes.Contains(raw, []byte("barrier-session")) {
		t.Fatal("pending metadata retained body/key", status, e)
	}
	stop()
	if e = db.Close(); e != nil {
		t.Fatal(e)
	}
	fpAssertDatabase(t, f)
}

func failoverPut(t *testing.T, f *configuredCoreFixture, doc credentials.RouterDocument) {
	t.Helper()
	raw, e := json.Marshal(control.ConfigUpdate{RouterVersion: doc.Version, BaseRevision: c2Get(t, f).Revision, Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
	if e != nil {
		t.Fatal(e)
	}
	status, out, e := c2HTTP(f, "PUT", "/api/v3/config", raw)
	if e != nil || status != 200 {
		t.Fatal("failover PUT", status, e, string(out))
	}
}

func TestFailoverEndToEndRestartInterruptedNoReplay(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	_, stop := startConfiguredCore(t, f)
	doc, e := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if e != nil {
		t.Fatal(e)
	}
	doc.Links[0].Failover = nil
	doc.Links[0].Providers = nil
	doc.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	doc.Links[0].Attempts = 2
	failoverPut(t, f, doc)
	revision := c2Get(t, f).Revision
	stop()
	st, e := store.Open(filepath.Join(f.StateDir, platform.DatabaseName))
	if e != nil {
		t.Fatal(e)
	}
	at := time.Now().UnixMilli()
	id := strings.Repeat("e", 32)
	model := doc.Links[0].Model
	in := store.TurnStartInput{RequestID: id, Binding: store.TurnBinding{SessionHash: strings.Repeat("d", 64), EndpointID: "deepseek", ProviderID: "a", ModelID: model, CreatedAtMS: at, LastActivityAtMS: at}, UpstreamModel: "synthetic-upstream", ConfigRevision: revision, TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: at}
	if e = st.StartTurn(context.Background(), in); e != nil {
		t.Fatal(e)
	}
	if e = st.StartAttempt(context.Background(), store.AttemptStart{RequestID: id, Number: 1, ProviderID: "a", ModelID: model, UpstreamModel: "synthetic-upstream", ConfigRevision: revision, Reason: "initial", StartedAtMS: at}); e != nil {
		t.Fatal(e)
	}
	if e = st.Close(); e != nil {
		t.Fatal(e)
	}
	_, stop = startConfiguredCore(t, f)
	defer stop()
	status, raw, e := c2HTTP(f, "GET", "/api/v3/history/requests/"+id, nil)
	var detail control.HistoryDetail
	if e != nil || status != 200 || json.Unmarshal(raw, &detail) != nil || detail.Request.Status != "interrupted" || len(detail.Attempts) != 1 || detail.Attempts[0].Status != "interrupted" || detail.Attempts[0].FinishedAtMS != nil || detail.Attempts[0].CommitState != "unknown" || len(detail.Skips) != 0 {
		t.Fatal("recovery invented outcome", status, e, string(raw))
	}
	f.spy.mu.Lock()
	calls := len(f.spy.attempts)
	f.spy.mu.Unlock()
	if calls != 0 {
		t.Fatal("recovery replay", calls)
	}
	// Restart restores audit metadata only; health/owners stay empty.
	for _, provider := range []string{"a", "b"} {
		status, raw, e := c2HTTP(f, "GET", "/api/v3/providers/"+provider+"/health", nil)
		var report control.ProviderHealth
		if e != nil || status != 200 || json.Unmarshal(raw, &report) != nil || len(report.Observations) != 0 {
			t.Fatal("interrupted recovery restored health", provider, status, e)
		}
	}
}
