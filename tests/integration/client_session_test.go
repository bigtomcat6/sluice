package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/control"
)

// The native v2 runtime sends its real logical session id in
// x-opencode-session-id while parent and child sessions may share the affinity
// headers. Admission must bind each request to its own value without changing
// routing: concurrent children on one affinity stay distinct, and a duplicate or
// invalid header stays unknown instead of failing the request.
func TestOpenCodeClientSessionBindingEndToEnd(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	defer stop()

	post := func(affinity, clientSession string) int {
		t.Helper()
		body := `{"model":"deepseek","messages":[{"role":"user","content":"client-session-binding"}]}`
		r, err := http.NewRequest("POST", base+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+t16DataToken)
		r.Header.Set("X-Session-ID", affinity)
		if clientSession != "" {
			r.Header.Add("x-opencode-session-id", clientSession)
		}
		resp, err := f.client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	const affinity = "shared-affinity-parent-and-child"
	children := []string{"ses_child_alpha", "ses_child_beta"}
	codes := make([]int, len(children))
	var wg sync.WaitGroup
	for i, id := range children {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = post(affinity, id)
		}()
	}
	wg.Wait()
	for i, code := range codes {
		if code != 200 {
			t.Fatalf("child %d status = %d", i, code)
		}
	}

	// A repeated header and a comma-joined value are unknown but never change
	// the response path.
	duplicate := func() int {
		body := `{"model":"deepseek","messages":[{"role":"user","content":"duplicate"}]}`
		r, _ := http.NewRequest("POST", base+"/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+t16DataToken)
		r.Header.Set("X-Session-ID", affinity)
		r.Header.Add("x-opencode-session-id", "ses_repeated")
		r.Header.Add("X-Opencode-Session-Id", "ses_repeated")
		resp, err := f.client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	if code := duplicate(); code != 200 {
		t.Fatalf("duplicate header changed the response: %d", code)
	}
	if code := post(affinity, "ses_comma,joined"); code != 200 {
		t.Fatalf("invalid header changed the response: %d", code)
	}
	if code := post(affinity, ""); code != 200 {
		t.Fatalf("missing header changed the response: %d", code)
	}

	page := queryHistory(t, f, `{"endpoint":"deepseek","limit":10}`)
	if len(page.Items) != 5 {
		t.Fatalf("history items = %d", len(page.Items))
	}
	seen := map[string]int{}
	for _, item := range page.Items {
		if item.SessionHash == "" {
			t.Fatal("history row lost its session hash")
		}
		if item.ClientSession == nil {
			continue
		}
		if item.ClientSession.Client != "opencode" || !strings.HasPrefix(item.ClientSession.ID, "ses_child_") {
			t.Fatalf("unexpected client session %+v", item.ClientSession)
		}
		seen[item.ClientSession.ID]++
	}
	if len(seen) != 2 || seen["ses_child_alpha"] != 1 || seen["ses_child_beta"] != 1 {
		t.Fatalf("child sessions crossed or repeated: %v", seen)
	}

	// Detail is the same request object, so it carries the same observation.
	for _, item := range page.Items {
		if item.ClientSession == nil {
			continue
		}
		if detail := historyDetail(t, f, item.RequestID); detail.Request.ClientSession == nil || detail.Request.ClientSession.ID != item.ClientSession.ID {
			t.Fatalf("detail client session = %+v, list = %+v", detail.Request.ClientSession, item.ClientSession)
		}
	}

	// Wire absence: exactly the two known records serialize the object; the
	// duplicate, invalid and missing ones omit the member entirely.
	status, raw, err := c2HTTP(f, "POST", "/api/v3/history/requests/query", []byte(`{"endpoint":"deepseek","limit":10}`))
	if err != nil || status != 200 {
		t.Fatalf("raw history %d %v", status, err)
	}
	if got := bytes.Count(raw, []byte(`"client_session":`)); got != 2 {
		t.Fatalf("serialized client_session members = %d, want 2", got)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}

	// The snapshot projects the same request object, so recent requests agree.
	// The producer publishes on its own interval; poll a bounded few times
	// instead of reading the startup snapshot. Only the attempt cap scales with
	// the race budget; the polling cadence stays fixed.
	var snapshot control.Snapshot
	for attempt := 0; attempt < 40*waitBudgetScale; attempt++ {
		status, raw, err = c2HTTP(f, "GET", "/api/v3/snapshot", nil)
		if err != nil || status != 200 || json.Unmarshal(raw, &snapshot) != nil {
			t.Fatalf("snapshot %d %v", status, err)
		}
		if len(snapshot.RecentRequests) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	snapshotSeen := map[string]int{}
	for _, item := range snapshot.RecentRequests {
		if item.ClientSession != nil {
			snapshotSeen[item.ClientSession.ID]++
		}
	}
	if len(snapshotSeen) != 2 || snapshotSeen["ses_child_alpha"] != 1 || snapshotSeen["ses_child_beta"] != 1 {
		t.Fatalf("snapshot client sessions = %v", snapshotSeen)
	}
	for _, item := range decoded["items"].([]any) {
		row := item.(map[string]any)
		if session, ok := row["client_session"]; ok {
			value := session.(map[string]any)
			if len(value) != 2 || value["client"] != "opencode" || value["id"] == "" {
				t.Fatalf("client session shape = %v", value)
			}
		}
	}
}
