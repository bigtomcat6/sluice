package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/health"
	"sluice/internal/privacy"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/targetgroup"
)

func localOffsetNow() string { return time.Now().Format("-07:00") }

func testRequestID(fill byte) string { return strings.Repeat(string(fill), 32) }

func readInt64Ptr(v int64) *int64    { return &v }
func readStringPtr(v string) *string { return &v }
func readIntPtr(v int) *int          { return &v }
func readBoolPtr(v bool) *bool       { return &v }

// briefSnapshot builds a full, decodable snapshot with a core identity, one
// link, provider health inputs, usage and capacity. Unknown rate usage is kept
// explicit so the display can prove it never becomes zero.
func briefSnapshot(t *testing.T) []byte {
	t.Helper()
	var snapshot control.Snapshot
	if err := json.Unmarshal(hotUseSnapshot(t, false), &snapshot); err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 11, 22, 6, 30, 0, 123456789, time.UTC).UnixMilli()
	snapshot.Core = &control.CoreIdentity{PID: 4242, StartedAt: started, Version: "1.2.3", Commit: "abc123", State: "running"}
	snapshot.Status.Ready = true
	snapshot.Capacity = &control.Capacity{
		Scopes: []control.CapacityScope{{
			Provider:    "a",
			Concurrency: &control.CapacityConcurrency{Limit: 4, InFlight: 2},
			Rates: []control.CapacityRate{
				{Unit: "requests", Per: "minute", Limit: 60, Used: readInt64Ptr(12)},
				{Unit: "tokens", Per: "minute", Limit: 100000, Used: nil},
			},
		}},
		Holds: []control.CapacityHold{}, HoldsTotal: 0,
	}
	snapshot.UsageTodayUTC = &control.UsageToday{
		Day:      "2026-11-22",
		Coverage: "retained_records",
		Providers: []control.ProviderStats{
			{Provider: "a", Requests: 10, Errors: 1},
			{Provider: "b", Requests: 0, Errors: 0},
		},
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func runWithBuffers(t *testing.T, deps cliDeps, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := runWithDeps(context.Background(), args, &out, &errOut, deps)
	return code, out.String(), errOut.String()
}

// readCommandDeps supplies the compatible snapshot every read command fetches
// before it queries history or configuration. Tests that exercise a later
// control call never depend on a real loopback Core.
func readCommandDeps(t *testing.T, call controlRequestFunc) cliDeps {
	t.Helper()
	snapshot := hotUseSnapshot(t, false)
	return cliDeps{
		controlFetch: func(context.Context, string, string) ([]byte, error) { return snapshot, nil },
		controlCall:  call,
	}
}

func TestParseHistoryBoundLocalTime(t *testing.T) {
	now := time.Date(2026, 11, 22, 15, 0, 0, 0, time.Local)
	for _, tc := range []struct {
		name string
		raw  string
		want time.Time
	}{
		{name: "duration", raw: "30m", want: now.Add(-30 * time.Minute)},
		{name: "hours", raw: "2h", want: now.Add(-2 * time.Hour)},
		{name: "today", raw: "14:30", want: time.Date(2026, 11, 22, 14, 30, 0, 0, time.Local)},
		{name: "previous day", raw: "16:00", want: time.Date(2026, 11, 21, 16, 0, 0, 0, time.Local)},
		{name: "seconds", raw: "15:00:01", want: time.Date(2026, 11, 21, 15, 0, 1, 0, time.Local)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseHistoryBound(tc.raw, now)
			if err != nil || !got.Equal(tc.want) {
				t.Fatalf("parse %q = %v, %v; want %v", tc.raw, got, err, tc.want)
			}
		})
	}
	offset, err := time.Parse(time.RFC3339Nano, "2026-11-22T10:00:00+08:00")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := parseHistoryBound("2026-11-22T10:00:00+08:00", now); err != nil || !got.Equal(offset) {
		t.Fatalf("RFC3339 offset = %v, %v", got, err)
	}
	for _, raw := range []string{"", "0m", "-1h", "25:00", "12:60", "tomorrow", "2026-11-22"} {
		if _, err := parseHistoryBound(raw, now); err == nil {
			t.Fatalf("invalid bound %q accepted", raw)
		}
	}
}

func TestFormatLocalTimeIncludesZone(t *testing.T) {
	raw := "2026-11-22T07:04:05.123Z"
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t.Fatal(err)
	}
	want := parsed.In(time.Local).Format(localTimeLayout)
	if got := formatLocalTime(raw); got != want {
		t.Fatalf("formatLocalTime = %q, want %q", got, want)
	}
	if !strings.Contains(formatLocalTime(raw), localOffsetNow()) {
		t.Fatalf("local time lacks the local offset: %q", formatLocalTime(raw))
	}
	if got := formatLocalTime("not-a-time"); got == "" || strings.Contains(got, "\x00") {
		t.Fatalf("unexpected fallback: %q", got)
	}
}

func TestFreeTextRedactsCredentials(t *testing.T) {
	placeholder := "{" + "{" + "SECRET" + "_kc4gb6sxr23aq57ug2262pnbdy" + "}" + "}"
	passwordPlaceholder := "{" + "{" + "PASSWORD" + "_4jogjotgajeelg33onmh23zzwq" + "}" + "}"
	for _, tc := range []struct {
		name    string
		raw     string
		secrets []string
	}{
		{
			name:    "placeholder authorization",
			raw:     "Authorization: " + placeholder,
			secrets: []string{placeholder},
		},
		{
			name:    "quoted json bearer key",
			raw:     `{"Authorization": "quotedbearersecret", "next": 1}`,
			secrets: []string{"quotedbearersecret"},
		},
		{
			name:    "quoted json api key",
			raw:     `{"api_key": "plainquotedsecret", "next": 1}`,
			secrets: []string{"plainquotedsecret"},
		},
		{
			name:    "non bearer authorization",
			raw:     "Authorization: Basic basicschemecredential",
			secrets: []string{"basicschemecredential"},
		},
		{
			name:    "quoted non bearer authorization",
			raw:     `"Authorization": "Basic quotedbasicschemecredential"`,
			secrets: []string{"quotedbasicschemecredential"},
		},
		{
			name:    "quoted json token authorization",
			raw:     `{"Authorization":"Token quotedtokensecret","next":1}`,
			secrets: []string{"quotedtokensecret"},
		},
		{
			name:    "digest authorization",
			raw:     `Authorization: Digest username="user", response="digestsecretvalue", nonce="n"`,
			secrets: []string{"digestsecretvalue"},
		},
		{
			name:    "multiline authorization",
			raw:     "request abc\nAuthorization: Token multilinesecretvalue\nnext line",
			secrets: []string{"multilinesecretvalue"},
		},
		{
			name:    "bare bearer",
			raw:     "failed with Bearer abcdefghijklmnop",
			secrets: []string{"abcdefghijklmnop"},
		},
		{
			name:    "assignment",
			raw:     "password=plainSecretValue",
			secrets: []string{"plainSecretValue"},
		},
		{
			name:    "password assignment",
			raw:     "PASSWORD=plainPasswordSecret",
			secrets: []string{"plainPasswordSecret"},
		},
		{
			name:    "passphrase assignment",
			raw:     "passphrase=plainPassphraseSecret",
			secrets: []string{"plainPassphraseSecret"},
		},
		{
			name:    "url userinfo",
			raw:     "url https://user:" + passwordPlaceholder + "@host/v1",
			secrets: []string{passwordPlaceholder},
		},
		{
			name:    "prefixed token",
			raw:     "failed sk-abcdefghijklmnop",
			secrets: []string{"sk-abcdefghijklmnop"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := safeFreeText(tc.raw, 4096)
			for _, secret := range tc.secrets {
				if strings.Contains(got, secret) {
					t.Fatalf("free text leaked %q: %s", secret, got)
				}
			}
			if !strings.Contains(got, "[redacted]") || strings.Contains(got, "\n") || strings.Contains(got, "\r") {
				t.Fatalf("free text was not flattened/redacted: %q", got)
			}
		})
	}
}

func TestCLIReadFreeTextCredentialBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want string // Empty means the entire log line is unsafe to show.
	}{
		{name: "JSON header array", raw: `failed {"X-API-Key":["array-first","array-second"]}`},
		{name: "escaped JSON header array", raw: `failed {\"X-API-Key\":[\"array-first\",\"array-second\"]}`},
		{name: "JSON auth object", raw: `failed {"auth":{"label":"object-first","value":"object-second"}}`},
		{name: "marker is not proof of redaction", raw: `failed api_key=[redacted],marker-second`},
		{name: "comma-joined header", raw: `failed x-api-key: joined-first,joined-second`},
		{name: "unterminated quote", raw: `failed api_key="quote-first,quote-second`},
		{name: "continued value", raw: "failed api_key=fold-first\r\n fold-second"},
		{name: "password scalar", raw: `upstream rejected PASSWORD=sample`, want: `upstream rejected [redacted]`},
		{name: "quoted scalar with escaped quote", raw: `upstream rejected "x-api-key":"sample\",rest"`, want: `upstream rejected [redacted]`},
		{name: "escaped assignment separator", raw: `upstream rejected x-api-key\=sample`, want: `upstream rejected [redacted]`},
		{name: "Gemini header", raw: `upstream rejected X-Goog-Api-Key: sample`, want: `upstream rejected [redacted]`},
		{name: "benign diagnostic", raw: `provider rejected request: token budget exceeded, max_tokens=12`, want: `provider rejected request: token budget exceeded, max_tokens=12`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := safeFreeTextChecked(tc.raw, 2048)
			if got != tc.want || ok != (tc.want != "") {
				t.Fatalf("log projection = %q, %t; want %q, %t", got, ok, tc.want, tc.want != "")
			}
			if tc.want == "" && safeFreeText(tc.raw, 4096) != "[redacted]" {
				t.Fatal("ambiguous diagnostic was not replaced in full")
			}
		})
	}
}

func TestControlErrorCodeUsesPublicAllowlist(t *testing.T) {
	if got := controlErrorCode([]byte(`{"error":{"code":"history_not_found"}}`), 404); got != "history_not_found" {
		t.Fatalf("known code = %q", got)
	}
	if got := controlErrorCode([]byte(`{"error":{"code":"Authorization: Bearer abc"}}`), 500); got != "control_http_error" {
		t.Fatalf("untrusted code = %q", got)
	}
	if got := controlErrorCode([]byte(`{"error":{"code":"evil%0Acode"}}`), 404); got != "not_found" {
		t.Fatalf("unknown code did not fall back to status: %q", got)
	}
	if got := controlErrorCode([]byte("not json"), 422); got != "invalid_request" {
		t.Fatalf("malformed body = %q", got)
	}
	for _, tc := range []struct {
		name   string
		code   string
		status int
		want   string
	}{
		{"arbitrary code", "attacker_controlled\ncode", 500, "control_http_error"},
		{"arbitrary not found", "attacker_controlled\ncode", 404, "not_found"},
	} {
		he := &controlHTTPError{Status: tc.status, Code: tc.code}
		if got := controlErrorMessage(he); got != tc.want {
			t.Fatalf("%s message = %q", tc.name, got)
		}
		if got := he.Error(); got != tc.want {
			t.Fatalf("%s Error = %q", tc.name, got)
		}
	}
}

func TestRequestsQueryFiltersAndJSONAllowlist(t *testing.T) {
	path, state := hotUsePaths(t)
	status402 := int64(402)
	status500 := int64(500)
	itemMatch := control.RoutingRequest{
		RequestID: testRequestID('a'), Endpoint: "running", Provider: "a", EffectiveProvider: readStringPtr("b"),
		AttemptCount: 2, Status: "failed", UpstreamStatus: &status402,
		ErrorCode: readStringPtr("upstream_payment_required"), FailoverState: "attempting",
		StartedAt:     "2026-11-22T07:04:05.123Z",
		ClientSession: &control.ClientSession{Client: "opencode", ID: "ses_match"},
	}
	itemOtherSession := control.RoutingRequest{
		RequestID: testRequestID('b'), Endpoint: "running", Provider: "a", AttemptCount: 1,
		Status: "failed", UpstreamStatus: &status500, ErrorCode: readStringPtr("upstream_error"),
		FailoverState: "used", StartedAt: "2026-11-22T07:05:05Z",
		ClientSession: &control.ClientSession{Client: "opencode", ID: "ses_other"},
	}
	page, err := json.Marshal(control.HistoryPage{
		ServerEpoch: "epoch", AsOf: time.Now().UTC().Format(time.RFC3339Nano),
		Items:    []control.RoutingRequest{itemMatch, itemOtherSession},
		Coverage: control.HistoryCoverage{RetentionDays: 14, Live: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	var queries []control.HistoryQuery
	code, out, errOut := runWithBuffers(t, readCommandDeps(t, func(_ context.Context, addr, token string, req controlRequest) ([]byte, error) {
		if addr != "127.0.0.1:18788" || token == "" || req.Method != "POST" || req.Path != control.HistoryQueryPath {
			t.Fatalf("unexpected control request: %s %s %s", addr, req.Method, req.Path)
		}
		var q control.HistoryQuery
		if err := json.Unmarshal(req.Body, &q); err != nil {
			t.Fatal(err)
		}
		queries = append(queries, q)
		return page, nil
	}), "--config", path, "--state-dir", state,
		"requests", "--failed", "--since", "30m", "--endpoint", "running", "--provider", "a",
		"--error", "upstream_payment_required", "--status", "402", "--session", "ses_match",
		"--limit", "20", "--json")
	if code != 0 {
		t.Fatalf("requests: code=%d err=%q out=%q", code, errOut, out)
	}
	if len(queries) != 1 {
		t.Fatalf("query count = %d", len(queries))
	}
	q := queries[0]
	if q.Limit != 20 || q.Status != "failed" || q.Endpoint != "running" || q.Provider != "a" || q.ErrorCode != "upstream_payment_required" || q.Model != "" {
		t.Fatalf("query filters = %+v", q)
	}
	from, err := time.Parse(time.RFC3339Nano, q.From)
	if err != nil || !strings.HasSuffix(q.From, "Z") || !strings.HasSuffix(q.To, "Z") {
		t.Fatalf("from/to not server RFC3339: %q %q %v", q.From, q.To, err)
	}
	to, err := time.Parse(time.RFC3339Nano, q.To)
	if err != nil || to.Sub(from) != 30*time.Minute {
		t.Fatalf("window = %v..%v", from, to)
	}
	var result struct {
		Items []struct {
			StartedAt     string  `json:"started_at"`
			RequestID     string  `json:"request_id"`
			Endpoint      string  `json:"endpoint"`
			Provider      string  `json:"provider"`
			Attempts      int64   `json:"attempts"`
			Status        string  `json:"status"`
			UpstreamHTTP  *int64  `json:"upstream_http"`
			ErrorCode     *string `json:"error_code"`
			FailoverState string  `json:"failover_state"`
		} `json:"items"`
		Incomplete bool `json:"incomplete"`
		Coverage   struct {
			RetentionDays int  `json:"retention_days"`
			Live          bool `json:"live"`
		} `json:"coverage"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("requests --json: %v (%s)", err, out)
	}
	if len(result.Items) != 1 || result.Items[0].RequestID != itemMatch.RequestID || result.Items[0].Provider != "b" || result.Items[0].Attempts != 2 || result.Items[0].UpstreamHTTP == nil || *result.Items[0].UpstreamHTTP != 402 || result.Items[0].ErrorCode == nil || *result.Items[0].ErrorCode != "upstream_payment_required" || result.Incomplete || !result.Coverage.Live || result.Coverage.RetentionDays != 14 {
		t.Fatalf("trimmed result = %+v", result)
	}
	if !strings.Contains(result.Items[0].StartedAt, localOffsetNow()) {
		t.Fatalf("JSON start is not local with offset: %q", result.Items[0].StartedAt)
	}
	for _, forbidden := range []string{"session_hash", "upstream_model", "authorization", "api_key"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("requests output exposed %q: %s", forbidden, out)
		}
	}
	if strings.Contains(out, "ses_other") {
		t.Fatal("--session did not filter client-side")
	}
}

func TestRequestsEmptyAndIncomplete(t *testing.T) {
	path, state := hotUsePaths(t)
	t.Run("empty", func(t *testing.T) {
		page, _ := json.Marshal(control.HistoryPage{Items: []control.RoutingRequest{}, Coverage: control.HistoryCoverage{RetentionDays: 14, Live: true}})
		code, out, errOut := runWithBuffers(t, readCommandDeps(t, func(context.Context, string, string, controlRequest) ([]byte, error) { return page, nil }),
			"--config", path, "--state-dir", state, "requests")
		if code != 0 || !strings.Contains(out, "没有匹配的请求") || errOut != "" {
			t.Fatalf("empty: code=%d out=%q err=%q", code, out, errOut)
		}
	})
	t.Run("limit reached with more pages", func(t *testing.T) {
		cursor := "next"
		page, _ := json.Marshal(control.HistoryPage{
			Items: []control.RoutingRequest{
				{RequestID: testRequestID('a'), Endpoint: "running", Provider: "a", StartedAt: "2026-11-22T07:00:00Z", Status: "failed"},
			},
			NextCursor: &cursor, Coverage: control.HistoryCoverage{RetentionDays: 14, Live: true},
		})
		code, out, errOut := runWithBuffers(t, readCommandDeps(t, func(context.Context, string, string, controlRequest) ([]byte, error) { return page, nil }),
			"--config", path, "--state-dir", state, "requests", "--limit", "1")
		if code != 0 || !strings.Contains(out, "结果不全") || errOut != "" {
			t.Fatalf("incomplete: code=%d out=%q err=%q", code, out, errOut)
		}
	})
	t.Run("fixed page cap with session filter", func(t *testing.T) {
		cursor := "next"
		items := make([]control.RoutingRequest, 100)
		for i := range items {
			items[i] = control.RoutingRequest{RequestID: testRequestID('a'), Endpoint: "running", Provider: "a", StartedAt: "2026-11-22T07:00:00Z", Status: "failed"}
		}
		page, _ := json.Marshal(control.HistoryPage{Items: items, NextCursor: &cursor, Coverage: control.HistoryCoverage{RetentionDays: 14, Live: true}})
		calls := 0
		code, out, errOut := runWithBuffers(t, readCommandDeps(t, func(_ context.Context, _, _ string, req controlRequest) ([]byte, error) {
			calls++
			var q control.HistoryQuery
			_ = json.Unmarshal(req.Body, &q)
			if q.Cursor == "" && calls > 1 {
				t.Fatalf("page %d lost the cursor", calls)
			}
			return page, nil
		}), "--config", path, "--state-dir", state, "requests", "--session", "ses_missing", "--limit", "20")
		if code != 0 || calls != requestsMaxPages || !strings.Contains(out, "结果不全") || errOut != "" {
			t.Fatalf("page cap: code=%d calls=%d out=%q err=%q", code, calls, out, errOut)
		}
	})
}

func TestRequestDetailLogsAndAllowlist(t *testing.T) {
	path, state := hotUsePaths(t)
	id := testRequestID('c')
	public := "deepseek-v4.1-flash"
	allocationPath := &control.AllocationPathWire{
		Source: []routepolicy.Step{{Kind: "route", Index: 0}, {Kind: "group", ID: "fallback", Index: 1}},
		Nodes: []control.AllocationStepWire{{
			NodeKey: "g1", GroupID: "fallback",
			Member:    control.AllocationMemberWire{Kind: "provider", ID: "b"},
			RuleEpoch: "2", BindingRevision: "3",
		}},
	}
	detail := control.HistoryDetail{
		Request: control.RoutingRequest{
			RequestID: id, Endpoint: "running", Provider: "a", EffectiveProvider: readStringPtr("b"),
			Model: public, UpstreamModel: "upstream-model", AttemptCount: 2,
			Decision: "target_group", SelectionGeneration: "7", DurationMS: readInt64Ptr(1500), TTFTMS: readInt64Ptr(250),
			Status: "failed", UpstreamStatus: readInt64Ptr(500), ErrorCode: readStringPtr("upstream_stream"),
			FailoverState: "used", StartedAt: "2026-11-22T07:04:05Z", FinishedAt: readStringPtr("2026-11-22T07:04:06.500Z"),
			SessionHash: strings.Repeat("d", 64),
			Allocation: &control.AllocationObservation{
				State: "complete", Scope: "allocation", Reason: "bound", Revision: "4", Generation: "5",
				Path:     allocationPath,
				Attempts: []control.AllocationAttemptWire{{Number: 1, Scope: "provider", Path: allocationPath}},
				Waits:    []control.AllocationWaitWire{{Attempt: 1, Kind: "capacity", ElapsedMS: readStringPtr("12")}},
			},
		},
		Decision: storeDecisionTrace(),
		Attempts: []control.HistoryAttempt{
			{Number: 1, Provider: "a", Model: public, UpstreamModel: "upstream-model", Reason: "primary", StartedAtMS: time.Date(2026, 11, 22, 7, 4, 5, 0, time.UTC).UnixMilli(), FinishedAtMS: readInt64Ptr(time.Date(2026, 11, 22, 7, 4, 6, 0, time.UTC).UnixMilli()), TTFTMS: readInt64Ptr(250), UpstreamStatus: readInt64Ptr(500), Status: "failed", ErrorCode: readStringPtr("upstream_stream"), CommitState: "no", FirstTextAtMS: readInt64Ptr(300), AnswerGenerationMS: readInt64Ptr(900), DispatchStarted: readBoolPtr(true), PromptTokens: readInt64Ptr(10), CachedTokens: readInt64Ptr(3), OutputTokens: readInt64Ptr(20), ReasoningTokens: readInt64Ptr(5), UpstreamError: &control.HistoryUpstreamError{Message: `unsafe upstream diagnostic {"api_key":["plainquotedsecret","upstream-array-second"]} Authorization: Basic basicschemecredential`, Truncated: true}},
		},
		Skips:           []store.FailoverSkip{storeSkip(), {Provider: "b", Model: "large", Reason: store.SkipReasonImageRefused}},
		AttemptUsage:    &control.AttemptUsageTotal{Known: true, PromptTokens: readInt64Ptr(10), CachedTokens: readInt64Ptr(3), OutputTokens: readInt64Ptr(20)},
		DispatchStarted: readBoolPtr(true),
		Diagnostics: &control.HistoryDiagnostics{State: "available", Records: []control.HistoryDiagnostic{{
			AttemptNo: 1, Stage: "dispatch", Reason: "http", Source: "upstream", ObservedAtMS: time.Date(2026, 11, 22, 7, 4, 5, 0, time.UTC).UnixMilli(), UpstreamHTTP: readIntPtr(500), DownstreamHTTP: readIntPtr(502), DispatchStarted: readBoolPtr(true), DownstreamCommitted: readBoolPtr(false),
		}}},
	}
	detailRaw, _ := json.Marshal(detail)
	maskingRaw, _ := json.Marshal(struct {
		ReusedTexts         int                    `json:"reused_texts"`
		ReusedModelArtifact *privacy.ModelIdentity `json:"reused_model_artifact"`
	}{
		ReusedTexts: 2,
		ReusedModelArtifact: &privacy.ModelIdentity{
			ModelSHA256: strings.Repeat("c", 64), HelperArchiveSHA256: strings.Repeat("d", 64),
			Target: "darwin-arm64", DetectorVersion: "filter-v1",
		},
	})
	logRaw, _ := json.Marshal(control.LogResult{Available: true, Lines: []string{
		"request " + id + ` {"authorization":"plainlogsecret"}`,
		"request " + id + " api_key=plainlogsecret",
		"request " + id + ` unsafe matching log {"X-API-Key":["log-array-first","log-array-second"]}`,
		"request " + id + " upstream timed out after 1500ms",
		"unrelated line",
	}})
	forbidden := []string{"plainquotedsecret", "plainlogsecret", "basicschemecredential", "upstream-array-second", "log-array-first", "log-array-second", "unsafe upstream diagnostic", "unsafe matching log", "authorization", "api_key", "x-api-key", "session_hash", `"auth"`, "key_hint"}
	calls := 0
	deps := readCommandDeps(t, func(_ context.Context, _, _ string, req controlRequest) ([]byte, error) {
		calls++
		switch req.Path {
		case "/api/v3/history/requests/" + id:
			if req.Method != "GET" {
				t.Fatalf("detail method = %s", req.Method)
			}
			return detailRaw, nil
		case "/api/v3/privacy/masking/records/" + id:
			if !req.Details {
				t.Fatal("masking detail request did not opt in")
			}
			return maskingRaw, nil
		case "/api/v3/core/logs?tail=500":
			return logRaw, nil
		default:
			t.Fatalf("unexpected path %q", req.Path)
			return nil, nil
		}
	})
	code, out, errOut := runWithBuffers(t, deps, "--config", path, "--state-dir", state, "request", id, "--log", "--json")
	if code != 0 || calls != 3 || errOut != "" {
		t.Fatalf("request: code=%d calls=%d err=%q out=%q", code, calls, errOut, out)
	}
	for _, want := range []string{
		id, `"state": "complete"`, `"provider": "b"`, `"ttft_ms": 250`, `"first_text_at"`,
		`"prompt": 10`, `"logs"`, "request " + id + " upstream timed out after 1500ms",
		`"decision": "target_group"`, `"duration_ms": 1500`,
		`"source": "target_group"`, `"admitted_provider": "a"`, `"selected_provider": "b"`,
		`"group": "fallback"`, `"rule": "peak"`, `"conditions"`,
		`"binding_provider": "a"`, `"binding_model": "deepseek-v4.1-flash"`, `"cache_ttl_seconds": 300`,
		`"binding_last_activity"`, `"evaluated_at"`, `"desired_provider": "b"`, `"group_state": "matched"`,
		`"elapsed_ms": 1000`, `"waits"`, `"elapsed_ms": "12"`, `"node_key": "g1"`, `[redacted]`,
		`"reused_texts": 2`, `"detector_version": "filter-v1"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("request --log missing %q: %s", want, out)
		}
	}
	for _, secret := range forbidden {
		if strings.Contains(strings.ToLower(out), secret) {
			t.Fatalf("request output exposed %q: %s", secret, out)
		}
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("request --json: %v", err)
	}

	textCode, textOut, textErr := runWithBuffers(t, deps, "--config", path, "--state-dir", state, "request", id, "--log")
	if textCode != 0 || calls != 6 || textErr != "" {
		t.Fatalf("request text: code=%d calls=%d err=%q out=%q", textCode, calls, textErr, textOut)
	}
	for _, want := range []string{
		"binding_provider=a", "binding_model=" + public, "cache_ttl=300",
		"decision: state=complete source=target_group admitted=a selected=b",
		"allocation: state=complete", "path: kind=route", "attempt_path 1:", "node: key=g1",
		"wait: attempt=1 kind=capacity elapsed_ms=12", "elapsed_ms=1000",
		"request " + id + " upstream timed out after 1500ms", "[redacted]",
		"skip: provider=b model=large reason=image_refused",
		"masking: reused_texts=2 reused_model_sha256=" + strings.Repeat("c", 64),
	} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("request text missing %q:\n%s", want, textOut)
		}
	}
	for _, secret := range forbidden {
		if strings.Contains(strings.ToLower(textOut), secret) {
			t.Fatalf("request text exposed %q: %s", secret, textOut)
		}
	}
}

func TestRequestDetailAllocationDefaultsAndUnknownElapsed(t *testing.T) {
	path, state := hotUsePaths(t)
	id := testRequestID('f')
	detail := control.HistoryDetail{
		Request: control.RoutingRequest{
			RequestID: id, Endpoint: "running", Provider: "a", Model: "m",
			Status: "failed", StartedAt: "2026-11-22T07:00:00Z", Decision: "turn_continuation",
			Allocation: &control.AllocationObservation{
				State: "bound", Scope: "allocation", Reason: "initial", Revision: "1", Generation: "2",
			},
		},
		Decision: store.DecisionTrace{Version: 1, State: "unavailable", Source: "unknown", AdmittedProvider: "a", SelectedProvider: "a", ConfigRevision: strings.Repeat("e", 64), SelectedGeneration: 1, Conditions: []store.DecisionCondition{}},
		Attempts: []control.HistoryAttempt{{
			Number: 1, Provider: "a", Model: "m", UpstreamModel: "up", Reason: "primary",
			StartedAtMS: time.Date(2026, 11, 22, 7, 0, 0, 0, time.UTC).UnixMilli(), Status: "failed",
		}},
	}
	raw, _ := json.Marshal(detail)
	code, out, errOut := runWithBuffers(t, readCommandDeps(t, func(_ context.Context, _, _ string, req controlRequest) ([]byte, error) {
		if strings.HasPrefix(req.Path, "/api/v3/privacy/masking/records/") {
			// Best-effort: an older Core without the route must not fail detail.
			return nil, errors.New("synthetic-missing-record")
		}
		if req.Path != "/api/v3/history/requests/"+id {
			t.Fatalf("unexpected path %q", req.Path)
		}
		return raw, nil
	}), "--config", path, "--state-dir", state, "request", id, "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("request defaults: code=%d err=%q out=%q", code, errOut, out)
	}
	for _, want := range []string{`"path": null`, `"attempts": []`, `"waits": []`} {
		if !strings.Contains(out, want) {
			t.Fatalf("request defaults missing %q: %s", want, out)
		}
	}
	if strings.Contains(out, `"elapsed_ms"`) {
		t.Fatalf("unknown attempt elapsed must stay absent: %s", out)
	}
	var parsed struct {
		Allocation struct {
			Path     any   `json:"path"`
			Attempts []any `json:"attempts"`
			Waits    []any `json:"waits"`
		} `json:"allocation"`
		Attempts []map[string]any `json:"attempts"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("request defaults json: %v", err)
	}
	if parsed.Allocation.Path != nil || parsed.Allocation.Attempts == nil || len(parsed.Allocation.Attempts) != 0 || parsed.Allocation.Waits == nil || len(parsed.Allocation.Waits) != 0 {
		t.Fatalf("allocation defaults = %+v", parsed.Allocation)
	}
	if len(parsed.Attempts) != 1 {
		t.Fatalf("attempts = %+v", parsed.Attempts)
	}
	if _, ok := parsed.Attempts[0]["elapsed_ms"]; ok {
		t.Fatalf("attempt elapsed should be omitted: %+v", parsed.Attempts[0])
	}

	textCode, textOut, textErr := runWithBuffers(t, readCommandDeps(t, func(_ context.Context, _, _ string, req controlRequest) ([]byte, error) {
		return raw, nil
	}), "--config", path, "--state-dir", state, "request", id)
	if textCode != 0 || textErr != "" || !strings.Contains(textOut, "path: 无") || !strings.Contains(textOut, "wait: 无") {
		t.Fatalf("request defaults text: code=%d err=%q out=%q", textCode, textErr, textOut)
	}
}

func TestRequestNotFoundIsInputError(t *testing.T) {
	path, state := hotUsePaths(t)
	code, out, errOut := runWithBuffers(t, readCommandDeps(t, func(context.Context, string, string, controlRequest) ([]byte, error) {
		return nil, &controlHTTPError{Status: 404, Code: "history_not_found"}
	}), "--config", path, "--state-dir", state, "request", testRequestID('e'))
	if code != 2 || out != "" || !strings.Contains(errOut, "history_not_found") {
		t.Fatalf("not found: code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestStatusBriefTextAndJSON(t *testing.T) {
	path, state := hotUsePaths(t)
	snapshot := briefSnapshot(t)
	startedMS := time.Date(2026, 11, 22, 6, 30, 0, 123456789, time.UTC).UnixMilli()
	wantStarted := time.UnixMilli(startedMS).In(time.Local).Format("2006-01-02 15:04:05 -07:00")
	retry := time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339Nano)
	healthCalls := 0
	call := func(_ context.Context, _, _ string, req controlRequest) ([]byte, error) {
		healthCalls++
		switch req.Path {
		case "/api/v3/providers/a/health":
			raw, _ := json.Marshal(control.ProviderHealth{Provider: "a", Observations: []health.Observation{{Model: "deepseek-v4.1-flash", State: "cooling", RetryAt: &retry, Requests: 5, Errors: 2}}})
			return raw, nil
		case "/api/v3/providers/b/health":
			raw, _ := json.Marshal(control.ProviderHealth{Provider: "b", Observations: []health.Observation{{Model: "deepseek-v4.1-flash", State: "healthy", Requests: 5, Errors: 0}}})
			return raw, nil
		default:
			t.Fatalf("unexpected health path %q", req.Path)
			return nil, nil
		}
	}
	deps := cliDeps{
		controlFetch: func(context.Context, string, string) ([]byte, error) { return snapshot, nil },
		controlCall:  call,
	}
	code, out, errOut := runWithBuffers(t, deps, "--config", path, "--state-dir", state, "status", "--brief")
	if code != 0 || errOut != "" {
		t.Fatalf("status --brief: code=%d err=%q", code, errOut)
	}
	wantCoreLine := "core: pid=4242 version=1.2.3 commit=abc123 started=" + wantStarted + " ready=true\n"
	if !strings.Contains(out, wantCoreLine) {
		t.Fatalf("brief core line = %q, want %q\n%s", out, wantCoreLine, out)
	}
	for _, want := range []string{"version=1.2.3", "commit=abc123", "pid=4242", "started=" + wantStarted, "ready=true", "usage_day_utc: 2026-11-22", "current=a", "health=cooling", "health=healthy", "rpm=12/60", "concurrency=2/4", "today_requests_utc=10", "today_errors_utc=1", "未知/100000"} {
		if !strings.Contains(out, want) {
			t.Fatalf("brief text missing %q:\n%s", want, out)
		}
	}
	if len(out) > maxBriefBytes {
		t.Fatalf("brief text exceeds %d bytes: %d", maxBriefBytes, len(out))
	}
	if !strings.Contains(out, localOffsetNow()) {
		t.Fatalf("brief text is not local with offset: %s", out)
	}

	jsonCode, jsonOut, jsonErr := runWithBuffers(t, deps, "--config", path, "--state-dir", state, "status", "--brief", "--json")
	if jsonCode != 0 || jsonErr != "" || len(jsonOut) > maxBriefBytes {
		t.Fatalf("brief json: code=%d err=%q size=%d", jsonCode, jsonErr, len(jsonOut))
	}
	var parsed struct {
		Core struct {
			PID     *int    `json:"pid"`
			Version *string `json:"version"`
			Commit  *string `json:"commit"`
			Started *string `json:"started_at"`
			Ready   bool    `json:"ready"`
		} `json:"core"`
		UsageDay  string           `json:"usage_day_utc"`
		Links     []map[string]any `json:"links"`
		Providers []struct {
			ID            string           `json:"id"`
			Health        string           `json:"health"`
			TodayRequests *int64           `json:"today_requests_utc"`
			TodayErrors   *int64           `json:"today_errors_utc"`
			Capacity      []map[string]any `json:"capacity"`
		} `json:"providers"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("brief json invalid: %v (%s)", err, jsonOut)
	}
	if parsed.Core.PID == nil || *parsed.Core.PID != 4242 || parsed.Core.Version == nil || *parsed.Core.Version != "1.2.3" || parsed.Core.Commit == nil || *parsed.Core.Commit != "abc123" || !parsed.Core.Ready || parsed.Core.Started == nil || *parsed.Core.Started != wantStarted || !strings.Contains(*parsed.Core.Started, localOffsetNow()) {
		t.Fatalf("brief core = %+v, started %q", parsed.Core, wantStarted)
	}
	if parsed.UsageDay != "2026-11-22" {
		t.Fatalf("brief usage day = %q", parsed.UsageDay)
	}
	if len(parsed.Links) != 1 || parsed.Providers[0].ID != "a" || parsed.Providers[0].Health != "cooling" || parsed.Providers[0].TodayRequests == nil || *parsed.Providers[0].TodayRequests != 10 || parsed.Providers[0].TodayErrors == nil || *parsed.Providers[0].TodayErrors != 1 {
		t.Fatalf("brief summary = %+v %+v", parsed.Links, parsed.Providers)
	}
	if !strings.Contains(jsonOut, `"used": null`) {
		t.Fatalf("unknown rate usage must stay null, not zero: %s", jsonOut)
	}
	for _, forbidden := range []string{"settings", "config_path", "session_hash", "authorization", "api_key", `"auth"`} {
		if strings.Contains(jsonOut, forbidden) {
			t.Fatalf("brief json exposed %q: %s", forbidden, jsonOut)
		}
	}
	if healthCalls != 4 {
		t.Fatalf("health calls = %d, want 4 (two runs, two providers)", healthCalls)
	}
}

func TestHealthRankCoversEveryPublicState(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  int
	}{
		{"cooling", 4}, {"auth_error", 3}, {"degraded", 2}, {"healthy", 1}, {"unknown", 0}, {"future_state", 0}, {"", 0},
	} {
		if got := healthRank(tc.state); got != tc.want {
			t.Fatalf("healthRank(%q) = %d, want %d", tc.state, got, tc.want)
		}
	}
	summary := summarizeProviderHealth([]health.Observation{
		{State: "healthy"},
		{State: "degraded"},
		{State: "future_state"},
	})
	if summary.State != "degraded" {
		t.Fatalf("summary = %q, want the worst known state", summary.State)
	}
	if got := summarizeProviderHealth([]health.Observation{{State: "future_state"}}).State; got != "未知" {
		t.Fatalf("unknown-only summary = %q", got)
	}
}

func TestStatusBriefCoreDown(t *testing.T) {
	path, state := hotUsePaths(t)
	code, out, errOut := runWithBuffers(t, cliDeps{
		controlFetch: func(context.Context, string, string) ([]byte, error) { return nil, errors.New("offline") },
	}, "--config", path, "--state-dir", state, "status", "--brief")
	if code != 3 || out != "" || errOut == "" {
		t.Fatalf("core down: code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestStatusReleaseMismatchAndTransportErrors(t *testing.T) {
	path, state := hotUsePaths(t)
	mismatch := hotUseSnapshot(t, false)
	var snapshot map[string]any
	if err := json.Unmarshal(mismatch, &snapshot); err != nil {
		t.Fatal(err)
	}
	snapshot["core_build"] = map[string]string{"version": "9.9.9", "commit": "corecommit"}
	mismatch, _ = json.Marshal(snapshot)
	release := cliDeps{
		build:        func() control.CoreBuild { return control.CoreBuild{Version: "1.1.1", Commit: "clicommit"} },
		controlFetch: func(context.Context, string, string) ([]byte, error) { return mismatch, nil },
	}
	for _, args := range [][]string{{"status", "--json"}, {"status", "--brief"}} {
		code, out, errOut := runWithBuffers(t, release, append([]string{"--config", path, "--state-dir", state}, args...)...)
		if code != 3 || out != "" {
			t.Fatalf("%v release mismatch: code=%d out=%q err=%q", args, code, out, errOut)
		}
		for _, want := range []string{"control_release_incompatible", "1.1.1", "clicommit", "9.9.9", "corecommit", "same release"} {
			if !strings.Contains(errOut, want) {
				t.Fatalf("%v release mismatch missing %q: %s", args, want, errOut)
			}
		}
	}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "transport", err: &controlHTTPError{Status: 500, Code: "attacker_controlled\ncode"}, want: "control_unavailable"},
		{name: "legacy incompatible", err: &control.DecodeError{Code: "control_api_incompatible"}, want: "control_api_incompatible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := runWithBuffers(t, cliDeps{
				build:        release.build,
				controlFetch: func(context.Context, string, string) ([]byte, error) { return nil, tc.err },
			}, "--config", path, "--state-dir", state, "status", "--json")
			if code != 3 || out != "" || !strings.Contains(errOut, tc.want) {
				t.Fatalf("%s: code=%d out=%q err=%q", tc.name, code, out, errOut)
			}
			if strings.Contains(errOut, "attacker_controlled") {
				t.Fatalf("%s echoed an arbitrary code: %s", tc.name, errOut)
			}
		})
	}
}

func TestRoutesTextJSONAndNoAuth(t *testing.T) {
	path, state := hotUsePaths(t)
	public := "deepseek-v4.1-flash"
	doc := control.ConfigDocument{
		RouterVersion: 6,
		Revision:      strings.Repeat("f", 64),
		Providers: []control.ConfigProvider{
			{
				ID: "zro", Name: "Zro", Protocol: "openai-compatible", BaseURL: "https://user:plainpassword@api.zro.example/v1?key=SECRETQUERY",
				Auth:   control.ConfigAuth{Type: "api", HasKey: true, KeyHint: "sk-SECRETHINT"},
				Limits: &credentials.RouterLimits{Concurrency: readIntPtr(4), Rates: []credentials.RouterRate{{Unit: "requests", Per: "minute", Limit: 60}}},
				Models: []control.ConfigProviderModel{{Model: public, Upstream: "upstream", Limits: &credentials.RouterLimits{Concurrency: readIntPtr(2), Rates: []credentials.RouterRate{{Unit: "tokens", Per: "minute", Limit: 5000}}}}},
			},
			{ID: "b", Name: "B", Protocol: "anthropic", BaseURL: "https://api.b.example/v1", Auth: control.ConfigAuth{Type: "env", Env: "B_KEY", HasKey: true, KeyHint: "b-SECRETHINT"}, Models: []control.ConfigProviderModel{{Model: public, Upstream: "upstream-b"}}},
			{ID: "presetp", Name: "Preset P", Protocol: "openai-compatible", Preset: readStringPtr("zro-preset"), Auth: control.ConfigAuth{Type: "api", HasKey: true, KeyHint: "p-SECRETHINT"}, Models: []control.ConfigProviderModel{{Model: public}}},
		},
		Presets: []control.ConfigPreset{{
			ID: "zro-preset", Name: "Zro preset", BaseURL: "https://preset.example/v1", Verified: true,
			Models: []control.PresetModel{{ID: public, Upstream: "upstream"}},
		}},
		Schedules: []routepolicy.Schedule{{
			ID: "office", Name: "Office", Timezone: "Asia/Shanghai",
			When: targetgroup.Condition{
				Weekday: []int{1, 2, 3, 4, 5},
				Time:    &targetgroup.TimeCondition{Start: "09:00", End: "18:00"},
			},
		}},
		Links: []credentials.RouterLink{{
			ID: "chat", Model: public, Models: []string{public}, Attempts: 2,
			Route: []routepolicy.Card{{Provider: "zro"}, {Group: "fallback"}},
		}},
		Groups: []routepolicy.Group{{
			ID: "fallback", Kind: "rules",
			Rules: []routepolicy.Rule{{ID: "peak", If: "office", Then: routepolicy.Card{Provider: "b"}}},
			Else:  &routepolicy.Card{Provider: "zro"},
		}},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	deps := readCommandDeps(t, func(_ context.Context, _, _ string, req controlRequest) ([]byte, error) {
		if req.Method != "GET" || req.Path != "/api/v3/config" {
			t.Fatalf("unexpected routes request: %s %s", req.Method, req.Path)
		}
		return raw, nil
	})
	code, out, errOut := runWithBuffers(t, deps, "--config", path, "--state-dir", state, "routes", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("routes --json: code=%d err=%q", code, errOut)
	}
	var parsed struct {
		Links []struct {
			ID    string `json:"id"`
			Route []struct {
				Provider string `json:"provider"`
				Group    string `json:"group"`
			} `json:"route"`
		} `json:"links"`
		Groups []struct {
			ID    string `json:"id"`
			Kind  string `json:"kind"`
			Rules []struct {
				ID   string `json:"id"`
				If   string `json:"if"`
				When struct {
					Weekday []int `json:"weekday"`
					Time    struct {
						Start string `json:"start"`
						End   string `json:"end"`
					} `json:"time"`
				} `json:"when"`
				Then struct {
					Provider string `json:"provider"`
				} `json:"then"`
			} `json:"rules"`
		} `json:"groups"`
		Schedules []struct {
			ID       string `json:"id"`
			Timezone string `json:"timezone"`
			When     struct {
				Weekday []int `json:"weekday"`
				Time    struct {
					Start string `json:"start"`
					End   string `json:"end"`
				} `json:"time"`
			} `json:"when"`
		} `json:"schedules"`
		Providers []struct {
			ID       string `json:"id"`
			Protocol string `json:"protocol"`
			Preset   string `json:"preset"`
			Host     string `json:"host"`
			Limits   struct {
				Concurrency *int `json:"concurrency"`
			} `json:"limits"`
			Models []struct {
				Model  string `json:"model"`
				Limits struct {
					Concurrency *int `json:"concurrency"`
					Rates       []struct {
						Unit  string `json:"unit"`
						Per   string `json:"per"`
						Limit int64  `json:"limit"`
					} `json:"rates"`
				} `json:"limits"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("routes json: %v (%s)", err, out)
	}
	if len(parsed.Links) != 1 || parsed.Links[0].ID != "chat" || len(parsed.Links[0].Route) != 2 || parsed.Links[0].Route[0].Provider != "zro" || parsed.Links[0].Route[1].Group != "fallback" {
		t.Fatalf("link order = %+v", parsed.Links)
	}
	if len(parsed.Groups) != 1 || parsed.Groups[0].ID != "fallback" || parsed.Groups[0].Kind != "rules" || len(parsed.Groups[0].Rules) != 1 || parsed.Groups[0].Rules[0].ID != "peak" || parsed.Groups[0].Rules[0].If != "office" || parsed.Groups[0].Rules[0].Then.Provider != "b" {
		t.Fatalf("groups = %+v", parsed.Groups)
	}
	if len(parsed.Groups[0].Rules[0].When.Weekday) != 5 || parsed.Groups[0].Rules[0].When.Time.Start != "09:00" || parsed.Groups[0].Rules[0].When.Time.End != "18:00" {
		t.Fatalf("rule condition = %+v", parsed.Groups[0].Rules[0].When)
	}
	if len(parsed.Schedules) != 1 || parsed.Schedules[0].ID != "office" || parsed.Schedules[0].Timezone != "Asia/Shanghai" || len(parsed.Schedules[0].When.Weekday) != 5 {
		t.Fatalf("schedules = %+v", parsed.Schedules)
	}
	if len(parsed.Providers) != 3 || parsed.Providers[0].ID != "zro" || parsed.Providers[0].Protocol != "openai-compatible" || parsed.Providers[0].Host != "api.zro.example" || parsed.Providers[0].Limits.Concurrency == nil || *parsed.Providers[0].Limits.Concurrency != 4 {
		t.Fatalf("providers = %+v", parsed.Providers)
	}
	if len(parsed.Providers[0].Models) != 1 || parsed.Providers[0].Models[0].Limits.Concurrency == nil || *parsed.Providers[0].Models[0].Limits.Concurrency != 2 || len(parsed.Providers[0].Models[0].Limits.Rates) != 1 || parsed.Providers[0].Models[0].Limits.Rates[0].Unit != "tokens" || parsed.Providers[0].Models[0].Limits.Rates[0].Limit != 5000 {
		t.Fatalf("model limits = %+v", parsed.Providers[0].Models)
	}
	if parsed.Providers[2].ID != "presetp" || parsed.Providers[2].Preset != "zro-preset" || parsed.Providers[2].Host != "preset.example" {
		t.Fatalf("preset provider = %+v", parsed.Providers[2])
	}
	for _, forbidden := range []string{"auth", "key_hint", "has_key", "SECRETHINT", "SECRETQUERY", "plainpassword", "/v1?"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("routes json exposed %q: %s", forbidden, out)
		}
	}

	textCode, textOut, textErr := runWithBuffers(t, deps, "--config", path, "--state-dir", state, "routes")
	if textCode != 0 || textErr != "" {
		t.Fatalf("routes text: code=%d err=%q", textCode, textErr)
	}
	for _, want := range []string{
		"link: chat", "attempts=2", "route 1: provider=zro", "route 2: group=fallback",
		"group: fallback kind=rules", "rule peak: if=office when=weekday=[1,2,3,4,5] time=09:00-18:00 then provider=b",
		"else: provider=zro", "schedule: office", "timezone=Asia/Shanghai", "when=weekday=[1,2,3,4,5] time=09:00-18:00",
		"provider: zro", "protocol=openai-compatible", "host=api.zro.example", "concurrency=4",
		"model: " + public, "concurrency=2", "tpm=5000",
		"provider: presetp", "preset=zro-preset", "host=preset.example",
	} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("routes text missing %q:\n%s", want, textOut)
		}
	}
	for _, forbidden := range []string{"SECRETHINT", "SECRETQUERY", "plainpassword", "/v1?", "key_hint"} {
		if strings.Contains(textOut, forbidden) {
			t.Fatalf("routes text exposed %q: %s", forbidden, textOut)
		}
	}

	missingCode, missingOut, missingErr := runWithBuffers(t, deps, "--config", path, "--state-dir", state, "routes", "--endpoint", "absent")
	if missingCode != 2 || missingOut != "" || !strings.Contains(missingErr, "endpoint") {
		t.Fatalf("missing endpoint: code=%d out=%q err=%q", missingCode, missingOut, missingErr)
	}
}

func TestRoutesTextNamesUnlimitedAttempts(t *testing.T) {
	view := routesView{Links: []routeLinkView{{
		ID: "chat", Model: "deepseek-v4.1-flash", Attempts: routepolicy.UnlimitedAttempts,
		Route: []routeCardView{{Provider: "a"}},
	}}}
	var out bytes.Buffer
	printRoutes(&out, view)
	if got := out.String(); !strings.Contains(got, "link: chat model=deepseek-v4.1-flash attempts=unlimited") {
		t.Fatalf("unlimited route attempts not named:\n%s", got)
	}
	blob, err := json.Marshal(view.Links[0])
	if err != nil || !strings.Contains(string(blob), `"attempts":-1`) {
		t.Fatalf("routes JSON must keep the wire sentinel: %s %v", blob, err)
	}
}

func TestReadCommandsCoreDownExitThree(t *testing.T) {
	path, state := hotUsePaths(t)
	for _, tc := range []struct {
		name string
		args []string
		deps cliDeps
	}{
		{name: "requests", args: []string{"requests"}, deps: cliDeps{
			controlFetch: func(context.Context, string, string) ([]byte, error) { return nil, errors.New("offline") },
			controlCall: func(context.Context, string, string, controlRequest) ([]byte, error) {
				t.Fatal("control call after an offline snapshot")
				return nil, nil
			},
		}},
		{name: "request", args: []string{"request", testRequestID('a')}, deps: cliDeps{
			controlFetch: func(context.Context, string, string) ([]byte, error) { return nil, errors.New("offline") },
			controlCall: func(context.Context, string, string, controlRequest) ([]byte, error) {
				t.Fatal("control call after an offline snapshot")
				return nil, nil
			},
		}},
		{name: "routes", args: []string{"routes"}, deps: cliDeps{
			controlFetch: func(context.Context, string, string) ([]byte, error) { return nil, errors.New("offline") },
			controlCall: func(context.Context, string, string, controlRequest) ([]byte, error) {
				t.Fatal("control call after an offline snapshot")
				return nil, nil
			},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--config", path, "--state-dir", state}, tc.args...)
			code, out, errOut := runWithBuffers(t, tc.deps, args...)
			if code != 3 || out != "" || errOut == "" {
				t.Fatalf("code=%d out=%q err=%q", code, out, errOut)
			}
		})
	}
}

func TestControlReleaseMismatchNamesBothVersions(t *testing.T) {
	raw := hotUseSnapshot(t, false)
	var snapshot map[string]any
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	snapshot["core_build"] = map[string]string{"version": "9.9.9", "commit": "corecommit"}
	raw, _ = json.Marshal(snapshot)
	if _, err := decodeControlSnapshot(raw, control.CoreBuild{Version: "1.1.1", Commit: "clicommit"}); err == nil {
		t.Fatal("mismatched release decoded")
	} else {
		message := controlErrorMessage(err)
		for _, want := range []string{"control_release_incompatible", "1.1.1", "clicommit", "9.9.9", "corecommit", "same release"} {
			if !strings.Contains(message, want) {
				t.Fatalf("mismatch message missing %q: %s", want, message)
			}
		}
	}
	if _, err := decodeControlSnapshot(raw, control.CoreBuild{Version: "dev", Commit: "none"}); err != nil {
		t.Fatalf("development CLI rejected foreign Core: %v", err)
	}
}

func TestReadCommandsCheckCoreRelease(t *testing.T) {
	path, state := hotUsePaths(t)
	raw := hotUseSnapshot(t, false)
	var snapshot map[string]any
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	snapshot["core_build"] = map[string]string{"version": "9.9.9", "commit": "corecommit"}
	mismatchRaw, _ := json.Marshal(snapshot)
	releaseBuild := func() control.CoreBuild {
		return control.CoreBuild{Version: "1.1.1", Commit: "clicommit"}
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "requests", args: []string{"requests"}},
		{name: "request", args: []string{"request", testRequestID('a')}},
		{name: "routes", args: []string{"routes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			args := append([]string{"--config", path, "--state-dir", state}, tc.args...)
			code, out, errOut := runWithBuffers(t, cliDeps{
				build:        releaseBuild,
				controlFetch: func(context.Context, string, string) ([]byte, error) { return mismatchRaw, nil },
				controlCall: func(context.Context, string, string, controlRequest) ([]byte, error) {
					calls++
					return nil, errors.New("must not query after a release mismatch")
				},
			}, args...)
			if code != 3 || out != "" || calls != 0 {
				t.Fatalf("release mismatch: code=%d calls=%d out=%q err=%q", code, calls, out, errOut)
			}
			for _, want := range []string{"control_release_incompatible", "1.1.1", "clicommit", "9.9.9", "corecommit", "same release"} {
				if !strings.Contains(errOut, want) {
					t.Fatalf("release mismatch missing %q: %s", want, errOut)
				}
			}
		})
	}

	detail, _ := json.Marshal(control.HistoryDetail{
		Request:  control.RoutingRequest{RequestID: testRequestID('a'), Status: "completed", StartedAt: "2026-11-22T07:00:00Z"},
		Attempts: []control.HistoryAttempt{},
	})
	foreign := hotUseSnapshot(t, false)
	var foreignSnapshot map[string]any
	if err := json.Unmarshal(foreign, &foreignSnapshot); err != nil {
		t.Fatal(err)
	}
	foreignSnapshot["core_build"] = map[string]string{"version": "foreign-synthetic-release", "commit": "foreign-synthetic-commit"}
	foreign, _ = json.Marshal(foreignSnapshot)
	responses := map[string][]byte{
		"requests": []byte(`{"items":[],"coverage":{"retention_days":14,"live":true}}`),
		"request":  detail,
		"routes":   []byte(`{"router_version":6,"providers":[],"links":[{"id":"chat","model":"m","models":["m"],"attempts":2,"route":[{"provider":"a"}]}],"schedules":[],"groups":[],"presets":[],"max_concurrent_requests":1}`),
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "requests", args: []string{"requests"}},
		{name: "request", args: []string{"request", testRequestID('a')}},
		{name: "routes", args: []string{"routes"}},
	} {
		t.Run(tc.name+" dev bypass", func(t *testing.T) {
			calls := 0
			args := append([]string{"--config", path, "--state-dir", state}, tc.args...)
			code, out, errOut := runWithBuffers(t, cliDeps{
				controlFetch: func(context.Context, string, string) ([]byte, error) { return foreign, nil },
				controlCall: func(context.Context, string, string, controlRequest) ([]byte, error) {
					calls++
					return responses[tc.name], nil
				},
			}, args...)
			wantCalls := 1
			if tc.name == "request" {
				// Detail plus the best-effort masking-record read.
				wantCalls = 2
			}
			if code != 0 || errOut != "" || calls != wantCalls || out == "" {
				t.Fatalf("dev bypass: code=%d calls=%d out=%q err=%q", code, calls, out, errOut)
			}
		})
	}
}

func TestReadCommandsHelp(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Run(context.Background(), []string{"help"}, &out, &errOut); code != 0 || errOut.Len() != 0 {
		t.Fatalf("help: code=%d err=%q", code, errOut.String())
	}
	for _, want := range []string{"requests [--failed]", "request <REQUEST_ID>", "status --brief", "routes [--endpoint ID]"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("help missing %q", want)
		}
	}
}

func storeDecisionTrace() store.DecisionTrace {
	group := "fallback"
	rule := "peak"
	desired := "b"
	groupState := "matched"
	bindingProvider := "a"
	bindingModel := "deepseek-v4.1-flash"
	cacheTTL := int64(300)
	bindingActivity := time.Date(2026, 11, 22, 7, 3, 0, 0, time.UTC).UnixMilli()
	evaluated := time.Date(2026, 11, 22, 7, 4, 0, 0, time.UTC).UnixMilli()
	return store.DecisionTrace{
		Version: 1, State: "complete", AdmittedProvider: "a", SelectedProvider: "b",
		ConfigRevision: strings.Repeat("e", 64), SelectedGeneration: 7, Source: "target_group",
		GroupID: &group, RuleID: &rule, Conditions: []store.DecisionCondition{
			{Path: "schedules.office", Kind: "weekday", Matched: true},
		},
		DesiredProvider:       &desired,
		GroupState:            &groupState,
		BindingProvider:       &bindingProvider,
		BindingModel:          &bindingModel,
		CacheTTLSeconds:       &cacheTTL,
		BindingLastActivityMS: &bindingActivity,
		EvaluatedAtMS:         &evaluated,
	}
}

func storeSkip() store.FailoverSkip {
	return store.FailoverSkip{Provider: "a", Reason: "cooling", RetryAtMS: readInt64Ptr(time.Now().Add(time.Minute).UnixMilli())}
}
