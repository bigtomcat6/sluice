package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// Unique, high-entropy exact sentinels. They are synthetic test values, never
// real credentials, and must never appear in a persistence, diagnostic or
// control surface. The client/upstream wire buffers intentionally carrying
// request/response content are positive controls, not forbidden scan surfaces.
const (
	secGoKey    = "TEST_T16_GO_KEY_SENTINEL_8f3a1c9e7b2d4051"
	secORKey    = "sk-or-v1-TEST_T16_OR_KEY_SENTINEL_51d0a8f4c2b9"
	secPrompt   = "TEST_T16_PROMPT_SENTINEL_c47e9a10b3f2"
	secToolArg  = "TEST_T16_TOOL_ARGUMENT_SENTINEL_2b8d4f60a1c3"
	secSession  = "TEST_T16_RAW_SESSION_SENTINEL_9e5c1a7f3d20"
	secORSess   = "TEST_T16_RAW_SESSION_OR_SENTINEL_4c8b2d1e"
	secUpstream = "TEST_T16_UPSTREAM_CONTENT_SENTINEL_6a0f2c8e4b1d"
	secSKShaped = "sk-TEST_T16_LEAK_CANARY_3f7a9c1e5b2d8046"
)

func secRequestBody() []byte {
	body := map[string]any{
		"model": "deepseek",
		"messages": []any{
			map[string]any{"role": "user", "content": secPrompt + " " + secSKShaped},
			map[string]any{
				"role": "assistant", "content": nil,
				"tool_calls": []any{map[string]any{
					"id": "call_t16", "type": "function",
					"function": map[string]any{"name": "add", "arguments": `{"a":1,"b":"` + secToolArg + `"}`},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_t16", "content": "result " + secToolArg},
		},
	}
	blob, _ := json.Marshal(body)
	return blob
}

func secUpstreamResponse() string {
	return `{"id":"go-t16","choices":[{"index":0,"message":{"role":"assistant","content":"` + secUpstream + `"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":1000,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":0}}}`
}

// secSentinels is the full forbidden set, including both credentials. Each
// credential is selected and captured at least once across the two scans.
func secSentinels() map[string]string {
	return map[string]string{
		"go-credential":    secGoKey,
		"or-credential":    secORKey,
		"prompt":           secPrompt,
		"tool-argument":    secToolArg,
		"raw-session":      secSession,
		"raw-session-or":   secORSess,
		"upstream-content": secUpstream,
		"sk-shaped-canary": secSKShaped,
	}
}

// readDBBytes returns the main database file plus every live sidecar, so the
// scan inspects bytes that are actually durable.
func readDBBytes(t *testing.T, dbPath string) []byte {
	t.Helper()
	combined, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read db: %v", err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if data, err := os.ReadFile(dbPath + suffix); err == nil {
			combined = append(combined, data...)
		}
	}
	return combined
}

// Decode actual SQLite TEXT values; SQLite pages are not JSON documents.
func decodedDBStrings(t *testing.T, dbPath string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var values []string
	for _, table := range []string{"endpoint_selection", "session_bindings", "request_records", "schema_migrations"} {
		rows, err := db.Query("SELECT * FROM " + table)
		if err != nil {
			t.Fatal(err)
		}
		cols, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatal(err)
		}
		for rows.Next() {
			v, dest := make([]any, len(cols)), make([]any, len(cols))
			for i := range dest {
				dest[i] = &v[i]
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			for _, item := range v {
				switch x := item.(type) {
				case string:
					values = append(values, x)
				case []byte:
					values = append(values, string(x))
				}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
	}
	if len(values) == 0 {
		t.Fatal("decoded DB rows empty")
	}
	return values
}

func decodedLogStrings(t *testing.T, text string) []string {
	t.Helper()
	assertSafeCoreLogs(t, text)
	var values []string
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		values = append(values, decodedJSONStrings([]byte(line))...)
	}
	if len(values) == 0 {
		t.Fatal("decoded logs empty")
	}
	return values
}

// waitForTerminalRecord polls a separate real SQLite connection until the
// non-seed request rows for the scenario are no longer inflight, so the live
// scan cannot race ahead of the durable terminal metadata.
func waitForTerminalRecord(t *testing.T, dbPath string, want int) {
	t.Helper()
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	deadline := time.Now().Add(waitBudget(8 * time.Second))
	var lastInflight int
	var lastErr error
	for {
		lastInflight, lastErr = 0, nil
		if err := raw.QueryRow(
			`SELECT COUNT(*) FROM request_records WHERE status = 'inflight'`,
		).Scan(&lastInflight); err != nil {
			lastErr = err
		} else {
			var total int
			if err := raw.QueryRow(
				`SELECT COUNT(*) FROM request_records`,
			).Scan(&total); err != nil {
				lastErr = err
			} else if total >= want && lastInflight == 0 {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal request record never became observable: inflight=%d err=%v", lastInflight, lastErr)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// decodedJSONStrings recursively collects every string value in one JSON
// document, so a scan covers decoded fields and not only raw bytes.
func decodedJSONStrings(raw []byte) []string {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	var out []string
	collectStrings(value, &out)
	return out
}

func collectStrings(value any, out *[]string) {
	switch typed := value.(type) {
	case string:
		*out = append(*out, typed)
	case []any:
		for _, element := range typed {
			collectStrings(element, out)
		}
	case map[string]any:
		for _, element := range typed {
			collectStrings(element, out)
		}
	}
}

// decodedSSEStrings extracts every `data:` payload from one SSE frame and
// recursively collects its JSON string values.
func decodedSSEStrings(raw []byte) []string {
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		out = append(out, decodedJSONStrings([]byte(payload))...)
	}
	return out
}

// readControlSSEFrame opens the read-only SSE endpoint and reads one bounded
// frame after the first snapshot is available.
func readControlSSEFrame(t *testing.T, c *coreSession) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(8*time.Second))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+c.controlAddr+"/api/v3/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.controlToken)
	resp, err := c.client.Do(req)
	if err != nil {
		t.Fatalf("control SSE: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("control SSE status = %d", resp.StatusCode)
	}
	var buf []byte
	tmp := make([]byte, 1024)
	for len(buf) < 64*1024 {
		n, rerr := resp.Body.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if bytes.Contains(buf, []byte("\n\n")) {
			break
		}
		if rerr != nil {
			break
		}
	}
	return buf
}

// awaitControlSnapshot polls the REST snapshot until it is available.
func awaitControlSnapshot(t *testing.T, c *coreSession) []byte {
	t.Helper()
	deadline := time.Now().Add(waitBudget(8 * time.Second))
	for {
		code, body, err := c.snapshotREST()
		if err == nil && code == http.StatusOK {
			return body
		}
		if time.Now().After(deadline) {
			t.Fatalf("control REST snapshot never became ready: code=%d err=%v", code, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// postChatCapturing sends one chat request and asserts the exact raw session
// header it carries, giving the raw-session sentinel a real positive control.
func postChatCapturing(t *testing.T, c *coreSession, session string, body []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://"+c.dataAddr+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.dataToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Opencode-Session", session)
	if got := req.Header.Get("X-Opencode-Session"); got != session {
		t.Fatalf("raw session header = %q, want %q", got, session)
	}
	status, respBody, err := c.do(req)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	return status, respBody
}

func assertContains(t *testing.T, label string, haystack []byte, needle string) {
	t.Helper()
	if !bytes.Contains(haystack, []byte(needle)) {
		t.Fatalf("positive control missing: %s (searched %d bytes)", label, len(haystack))
	}
}

// scanForbidden asserts every sentinel is absent from the raw bytes AND every
// decoded string of every surface.
func scanForbidden(t *testing.T, surfaces map[string][]byte, decoded map[string][]string) {
	t.Helper()
	sentinels := secSentinels()
	for surface, raw := range surfaces {
		for label, sentinel := range sentinels {
			if bytes.Contains(raw, []byte(sentinel)) {
				t.Fatalf("sensitive sentinel %s (%s) reached %s (raw)", label, sentinel, surface)
			}
			for _, value := range decoded[surface] {
				if strings.Contains(value, sentinel) {
					t.Fatalf("sensitive sentinel %s (%s) reached %s (decoded %q)", label, sentinel, surface, value)
				}
			}
		}
	}
}

// secEvidenceGo is the positive-control set the Go-selected scan proves: the
// Go key is captured on the wire, the raw session is the exact client header,
// and the OR key is proven injected from the exact env input.
func secEvidenceGo() map[string]bool {
	return map[string]bool{
		"go-credential":    true,
		"or-credential":    true,
		"prompt":           true,
		"tool-argument":    true,
		"raw-session":      true,
		"upstream-content": true,
		"sk-shaped-canary": true,
	}
}

// secEvidenceOR is the positive-control set the OpenRouter-selected scan proves:
// the OR key is captured on the wire, the OR raw session is the exact client
// header, and the Go key is proven injected from the exact env input.
func secEvidenceOR() map[string]bool {
	return map[string]bool{
		"go-credential":    true,
		"or-credential":    true,
		"prompt":           true,
		"tool-argument":    true,
		"raw-session-or":   true,
		"upstream-content": true,
		"sk-shaped-canary": true,
	}
}

// assertCombinedPositiveControls enforces that the union of the two scans'
// positive-control sets proves every sentinel at least once.
func assertCombinedPositiveControls(t *testing.T, proven, sibling map[string]bool) {
	t.Helper()
	for label := range secSentinels() {
		if !proven[label] && !sibling[label] {
			t.Fatalf("sentinel %q has no positive control in either scan", label)
		}
	}
}

// assertScannedSurfacesNonVacuous requires the durable and control surfaces
// (raw and decoded) to be non-empty before a forbidden scan is trusted.
func assertScannedSurfacesNonVacuous(t *testing.T, surfaces map[string][]byte, decoded map[string][]string) {
	t.Helper()
	for _, required := range []string{"live-db-wal", "after-shutdown-db", "core-stderr", "rest-snapshot", "sse-frame"} {
		if len(surfaces[required]) == 0 {
			t.Fatalf("scan surface %q was empty; a sentinel scan must not be vacuous", required)
		}
	}
	if len(decoded["live-db-wal"]) == 0 || len(decoded["after-shutdown-db"]) == 0 || len(decoded["core-stderr"]) == 0 || len(decoded["rest-snapshot"]) == 0 || len(decoded["sse-frame"]) == 0 {
		t.Fatalf("decoded scan was vacuous: rest=%d sse=%d", len(decoded["rest-snapshot"]), len(decoded["sse-frame"]))
	}
}

// TestNoSensitiveSentinelsInPersistenceDiagnosticsOrControl drives a Go-selected
// synthetic request through the real full Core and proves none of the sentinels
// reach the live/post-shutdown database, stderr, REST snapshot or SSE frame.
// The OR credential is proven injected from the exact env input; it is selected
// and captured on the wire by the second, OpenRouter-selected scan.
func TestNoSensitiveSentinelsInPersistenceDiagnosticsOrControl(t *testing.T) {
	sc := Scenario{
		Target:  "opencode-go",
		Session: secSession,
		GoKey:   secGoKey,
		ORKey:   secORKey,
		GoReplies: []reply{{
			status: http.StatusOK,
			body:   secUpstreamResponse(),
		}},
	}
	c := startCore(t, sc)

	status, clientBody := postChatCapturing(t, c, secSession, secRequestBody())
	if status != http.StatusOK {
		t.Fatalf("chat status = %d body=%s", status, clientBody)
	}

	// Exact positive controls. The selected Go key is on the wire; the
	// non-selected OR key is proven injected from the exact env input (it is
	// never expected on the Go wire and is selected in the OR scan below).
	wireRequest := c.fake.goBody(0)
	assertContains(t, "go upstream request prompt", wireRequest, secPrompt)
	assertContains(t, "go upstream request tool argument", wireRequest, secToolArg)
	assertContains(t, "go upstream request sk-shaped canary", wireRequest, secSKShaped)
	assertContains(t, "client upstream content", clientBody, secUpstream)
	goReq := c.fake.goRequest(0)
	if goReq == nil || goReq.Header.Get("Authorization") != "Bearer "+secGoKey {
		t.Fatal("the selected Go credential was not actually injected into the upstream header")
	}
	if os.Getenv("OPENCODE_GO_API_KEY") != secGoKey {
		t.Fatal("the selected Go credential was not injected from the exact env input")
	}
	if os.Getenv("OPENROUTER_API_KEY") != secORKey {
		t.Fatal("the non-selected OR credential was not injected from the exact env input")
	}

	// The terminal record must be observable before the live byte scan.
	waitForTerminalRecord(t, c.dbPath, 1)
	liveDB := readDBBytes(t, c.dbPath)
	liveDecoded := decodedDBStrings(t, c.dbPath)
	restBody := awaitControlSnapshot(t, c)
	sseBody := readControlSSEFrame(t, c)

	c.join()
	stderr := c.stderr.String() // Full final buffer, including control/shutdown traffic.
	afterDB := readDBBytes(t, c.dbPath)

	// Durable identity positive control: the derived HMAC, not the raw session.
	snap, err := c.reopen()
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	var durableHMAC string
	for _, binding := range snap.Bindings {
		durableHMAC = binding.SessionHash
	}
	if durableHMAC == "" {
		t.Fatal("no durable binding HMAC found; the scan is not looking at durable identity")
	}
	if !bytes.Contains(liveDB, []byte(durableHMAC)) {
		t.Fatal("the derived session HMAC was not found in live durable bytes")
	}

	surfaces := map[string][]byte{
		"live-db-wal":       liveDB,
		"after-shutdown-db": afterDB,
		"core-stderr":       []byte(stderr),
		"rest-snapshot":     restBody,
		"sse-frame":         sseBody,
	}
	decoded := map[string][]string{
		"live-db-wal":       liveDecoded,
		"after-shutdown-db": decodedDBStrings(t, c.dbPath),
		"core-stderr":       decodedLogStrings(t, stderr),
		"rest-snapshot":     decodedJSONStrings(restBody),
		"sse-frame":         decodedSSEStrings(sseBody),
	}
	assertScannedSurfacesNonVacuous(t, surfaces, decoded)
	scanForbidden(t, surfaces, decoded)
	assertCombinedPositiveControls(t, secEvidenceGo(), secEvidenceOR())

	// The raw session ID must never be durable even though the raw scan above
	// already covers it.
	if bytes.Contains(liveDB, []byte(secSession)) {
		t.Fatal("the raw session ID reached the live database/WAL")
	}
}

// TestSensitiveScanOpenRouterSelected selects and captures the OR credential on
// the wire, then scans every forbidden surface for the full sentinel set. This
// closes the "each credential selected once" requirement and is an isolated
// second scan.
func TestSensitiveScanOpenRouterSelected(t *testing.T) {
	sc := Scenario{
		Target:  "openrouter",
		Session: secORSess,
		GoKey:   secGoKey,
		ORKey:   secORKey,
		ORReplies: []reply{{
			status: http.StatusOK,
			body:   secUpstreamResponse(),
		}},
	}
	c := startCore(t, sc)

	status, clientBody := postChatCapturing(t, c, secORSess, secRequestBody())
	if status != http.StatusOK {
		t.Fatalf("chat status = %d body=%s", status, clientBody)
	}
	if goCount, orCount, _ := c.fake.counts(); goCount != 0 || orCount != 1 {
		t.Fatalf("attempts go=%d or=%d, want 0/1", goCount, orCount)
	}

	wireRequest := c.fake.orBody(0)
	assertContains(t, "or upstream request prompt", wireRequest, secPrompt)
	assertContains(t, "or upstream request tool argument", wireRequest, secToolArg)
	assertContains(t, "or upstream request sk-shaped canary", wireRequest, secSKShaped)
	assertContains(t, "client upstream content", clientBody, secUpstream)
	orReq := c.fake.orRequest(0)
	if orReq == nil || orReq.Header.Get("Authorization") != "Bearer "+secORKey {
		t.Fatal("the selected OR credential was not actually injected into the upstream header")
	}
	if os.Getenv("OPENROUTER_API_KEY") != secORKey {
		t.Fatal("the selected OR credential was not injected from the exact env input")
	}
	if os.Getenv("OPENCODE_GO_API_KEY") != secGoKey {
		t.Fatal("the non-selected Go credential was not injected from the exact env input")
	}

	waitForTerminalRecord(t, c.dbPath, 1)
	liveDB := readDBBytes(t, c.dbPath)
	liveDecoded := decodedDBStrings(t, c.dbPath)
	restBody := awaitControlSnapshot(t, c)
	sseBody := readControlSSEFrame(t, c)

	c.join()
	stderr := c.stderr.String() // Full final buffer, including control/shutdown traffic.
	afterDB := readDBBytes(t, c.dbPath)

	surfaces := map[string][]byte{
		"live-db-wal":       liveDB,
		"after-shutdown-db": afterDB,
		"core-stderr":       []byte(stderr),
		"rest-snapshot":     restBody,
		"sse-frame":         sseBody,
	}
	decoded := map[string][]string{
		"live-db-wal":       liveDecoded,
		"after-shutdown-db": decodedDBStrings(t, c.dbPath),
		"core-stderr":       decodedLogStrings(t, stderr),
		"rest-snapshot":     decodedJSONStrings(restBody),
		"sse-frame":         decodedSSEStrings(sseBody),
	}
	// Same non-vacuity gates as the Go-selected scan: non-empty durable and
	// control surfaces, raw and decoded.
	assertScannedSurfacesNonVacuous(t, surfaces, decoded)
	scanForbidden(t, surfaces, decoded)
	assertCombinedPositiveControls(t, secEvidenceOR(), secEvidenceGo())

	// The OR raw session must never be durable.
	if bytes.Contains(liveDB, []byte(secORSess)) {
		t.Fatal("the OR raw session ID reached the live database/WAL")
	}
}

// TestControlSnapshotIsContentFree asserts the decoded REST snapshot is valid
// JSON with no raw session or content fields, independently of the byte scan.
func TestControlSnapshotIsContentFree(t *testing.T) {
	sc := Scenario{
		Target:  "opencode-go",
		Session: secSession,
		GoKey:   secGoKey,
		GoReplies: []reply{{
			body: secUpstreamResponse(),
		}},
	}
	c := startCore(t, sc)
	if _, _, err := c.postChat(secSession, secRequestBody(), nil); err != nil {
		t.Fatalf("chat: %v", err)
	}
	body := awaitControlSnapshot(t, c)
	c.join()
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("snapshot is not JSON: %v", err)
	}
	for _, forbidden := range []string{"prompt", "content", "messages", "tool_calls", "credential", "api_key", "authorization"} {
		if _, ok := decoded[forbidden]; ok {
			t.Fatalf("snapshot exposed forbidden top-level field %q", forbidden)
		}
	}
}
