package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/store"
)

const guardTestBody = `{"model":"qwen3-coder","messages":[{"role":"user","content":"summarize the quarterly report"}]}`

func newGuard(body string) *failureMessageGuard {
	return newFailureMessageGuard(protocol.OpenAIChat, []byte(body))
}

func TestFailureMessageGuardAcceptsSafeMessage(t *testing.T) {
	g := newGuard(guardTestBody)
	g.addSecret("sk-live-abcdef123456")
	failure, ok := g.sanitize("upstream temporarily rejected the model")
	if !ok || failure.Message != "upstream temporarily rejected the model" || failure.Truncated {
		t.Fatalf("sanitize = %+v/%v", failure, ok)
	}
}

func TestFailureMessageGuardRejectsUninspectableRequest(t *testing.T) {
	for _, body := range []string{"", "not json", `{"a":1,"a":2}`, `{"a":"\xff"}`} {
		g := newGuard(body)
		if _, ok := g.sanitize("safe upstream text"); ok {
			t.Fatalf("uninspectable body accepted: %q", body)
		}
	}
	if _, ok := (*failureMessageGuard)(nil).sanitize("safe upstream text"); ok {
		t.Fatal("nil guard accepted")
	}
}

func TestFailureMessageGuardRemovesCredentialVariants(t *testing.T) {
	cases := []struct {
		name   string
		secret string
		body   string
		echo   string
		absent string
	}{
		{name: "raw", secret: "sk-raw-abcdef123456", body: guardTestBody, echo: "key sk-raw-abcdef123456 invalid", absent: "sk-raw-abcdef123456"},
		{name: "json slash escape", secret: "sk/live123456", body: guardTestBody, echo: `key sk\/live123456 invalid`, absent: `sk\/live123456`},
		{name: "url escape", secret: "sk+live/123456", body: guardTestBody, echo: "key sk%2Blive%2F123456 invalid", absent: "sk%2Blive%2F123456"},
		{name: "lowercase percent escape", secret: "sk|live/123456", body: guardTestBody, echo: "key sk%7clive%2f123456 invalid", absent: "sk%7clive%2f123456"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newGuard(tc.body)
			g.addSecret(tc.secret)
			failure, ok := g.sanitize(tc.echo)
			if !ok {
				t.Fatalf("sanitized message rejected: %q", tc.echo)
			}
			if strings.Contains(failure.Message, tc.absent) || strings.Contains(failure.Message, tc.secret) {
				t.Fatalf("credential survived: %q", failure.Message)
			}
			if !strings.Contains(failure.Message, "[redacted]") {
				t.Fatalf("credential was not replaced: %q", failure.Message)
			}
		})
	}
}

func TestFailureMessageGuardRejectsUnrecognizedCredentialEscape(t *testing.T) {
	// A mixed-case hex escape matches no exact variant. It cannot be rewritten
	// proof-safely, so the whole message must be dropped rather than cached.
	g := newGuard(guardTestBody)
	g.addSecret("sk|live/123456")
	if failure, ok := g.sanitize("key sk%7clive%2F123456 invalid"); ok {
		t.Fatalf("mixed-case escaped credential accepted: %+v", failure)
	}
}

func TestFailureMessageGuardRejectsSurvivingNormalizedCredentials(t *testing.T) {
	for _, tc := range []struct{ secret, message string }{
		{"sk<secret>", `invalid key sk\u003Csecret\u003E`},
		{"sk<secret>", `invalid key \u0073k%3csecret\u003e`},
		{"sk+secret!tail", "invalid key sk%2Bsecret!tail"},
		{"sk+secret!tail", `invalid key sk%2b\u0073ecret!tail`},
		{"sk-private-secret", "invalid key sk-private-\nsecret"},
		{"sk-private-secret", `invalid key sk-private-\u000asecret`},
		{"sk/private-secret", `invalid key sk%252fprivate-secret`},
		{"sk<secret>", `invalid key sk%5cu003Csecret%5cu003e`},
		{"sk%2Fsecret", "invalid key sk%2Fsec\nret"},
		{"sk%2Fsecret", `invalid key sk%25%32%46secret`},
		{`sk\nsecret`, `invalid key sk%5cnsecret`},
	} {
		g := newGuard(guardTestBody)
		g.addSecret(tc.secret)
		if failure, ok := g.sanitize(tc.message); ok && failure.Message != "invalid key [redacted]" {
			t.Errorf("credential representation survived: %+v", failure)
		}
	}
	for _, secret := range []string{"sk\nprivate", strings.Repeat("a", 8193)} {
		g := newGuard(guardTestBody)
		g.addSecret(secret)
		if _, ok := g.sanitize("safe upstream text"); ok {
			t.Error("uninspectable known credential did not fail closed")
		}
	}
}

func TestFailureMessageGuardRechecksNormalizedRequestEcho(t *testing.T) {
	g := newGuard(`{"messages":[{"content":"abc"}]}`)
	for _, message := range []string{"invalid a\nbc", `invalid a\u0062c`, `invalid a%62c`} {
		if failure, ok := g.sanitize(message); ok {
			t.Errorf("normalized body echo accepted: %+v", failure)
		}
	}
}

func TestFailureMessageGuardInspectsSerializedToolArguments(t *testing.T) {
	for _, tc := range []struct{ arguments, message string }{
		{`{"value":"abc"}`, "invalid value abc"},
		{`{"text":[{"value":"abc"}]}`, "invalid value abc"},
		{`{"text":[{"value":"abcdefghi"}]}`, "invalid bcdefghi"},
		{`{"text":[{"value":"甲乙丙丁戊己庚辛壬"}]}`, "invalid 乙丙丁戊己庚辛壬"},
		{`{"text":"xyz"}`, "invalid text field"},
		{`{"private":"xyz"}`, "invalid private field"},
		{`{"value":"abc"`, "safe upstream text"},
		{`{"value":"abc","value":"def"}`, "safe upstream text"},
		{`{"value":"\ud800"}`, "safe upstream text"},
		{strings.Repeat("[", 64) + `"abc"` + strings.Repeat("]", 64), "safe upstream text"},
	} {
		encoded, _ := json.Marshal(tc.arguments)
		body := `{"model":"qwen3-coder","messages":[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":` + string(encoded) + `}}]},{"role":"tool","tool_call_id":"call_1","content":"ok"}]}`
		if _, err := gateway.ValidateRequest([]byte(body)); err != nil {
			t.Fatalf("request not admitted: %v", err)
		}
		if failure, ok := newGuard(body).sanitize(tc.message); ok {
			t.Errorf("tool argument echo or incomplete inspection accepted: %+v", failure)
		}
	}
	encoded, _ := json.Marshal(`{"value":"abc"}`)
	body := `{"function":{"arguments":` + string(encoded) + `}}`
	if _, ok := newGuard(body).sanitize("upstream temporarily unavailable"); !ok {
		t.Fatal("safe message for fully inspected tool arguments rejected")
	}
}

func TestFailureMessageGuardInspectsNativeToolArgumentKeys(t *testing.T) {
	for _, body := range []string{
		`{"messages":[{"tool_calls":[{"function":{"arguments":{"text":[{"value":"abc"}]}}}]}]}`,
		`{"contents":[{"parts":[{"functionCall":{"args":{"text":[{"value":"abc"}]}}}]}]}`,
		`{"messages":[{"content":[{"type":"tool_use","input":{"text":[{"value":"abc"}]}}]}]}`,
	} {
		for _, message := range []string{"invalid abc", "invalid text field"} {
			if failure, ok := newGuard(body).sanitize(message); ok {
				t.Errorf("native tool argument echo accepted: %+v", failure)
			}
		}
	}
}

func TestFailoverFailureMessagesUseAllActualAttemptCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		secondStatus        int
		attempt             int64
	}{
		{"prior key without message", `{}`, `{"error":{"message":"invalid key C1_FAKE_SECRET"}}`, 503, 2},
		{"later key without message", `{"error":{"message":"invalid key KEY_b"}}`, `{}`, 503, 1},
		{"later successful key", `{"error":{"message":"invalid key KEY_b"}}`, `{"id":"r","choices":[{"message":{"role":"assistant","content":"yes"},"finish_reason":"stop"}]}`, 200, 1},
		{"client key", `{"error":{"message":"invalid key CLIENT_TEST_KEY"}}`, `{}`, 503, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var st *store.Store
			d, actualStore := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return hotResponse(503, tc.first), nil
				}
				if _, ok := st.UpstreamFailure(fmt.Sprintf("%032x", 1), 1); ok {
					t.Error("failure became readable before the credential set was final")
				}
				return hotResponse(tc.secondStatus, tc.second), nil
			}))
			st = actualStore
			header := http.Header{"X-Session-Id": {"failure-credential-test"}, "Authorization": {"Bearer CLIENT_TEST_KEY"}}
			body := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"FAILURE_PRIVATE_PROMPT"}]}`)
			_ = d.DispatchRequest(context.Background(), httptest.NewRecorder(), configured.RequestContext{Resource: "chat"}, header, body)
			if calls != 2 {
				t.Fatalf("actual sends = %d", calls)
			}
			failure, ok := st.UpstreamFailure(fmt.Sprintf("%032x", 1), tc.attempt)
			if !ok || failure.Message != "invalid key [redacted]" {
				t.Fatalf("final failure = %+v/%v", failure, ok)
			}
		})
	}
}

func TestFailureMessageGuardCoversRetryCredential(t *testing.T) {
	g := newGuard(guardTestBody)
	g.addSecret("sk-first-abcdef123456")
	g.addSecret("sk-second-abcdef123456")
	failure, ok := g.sanitize("auth failed for sk-second-abcdef123456")
	if !ok || strings.Contains(failure.Message, "sk-second") {
		t.Fatalf("retry credential survived: %+v/%v", failure, ok)
	}
}

func TestFailureMessageGuardRejectsRequestTextEcho(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		message string
	}{
		{name: "long value window", body: `{"messages":[{"role":"user","content":"summarize the quarterly report"}]}`, message: "prefix summarize the quarterly report suffix"},
		{name: "exact long value", body: `{"messages":[{"role":"user","content":"summarize the quarterly report"}]}`, message: "summarize the quarterly report"},
		{name: "short value", body: `{"messages":[{"role":"user","content":"abcd"}]}`, message: "the value abcd was rejected"},
		{name: "eight rune window", body: `{"messages":[{"role":"user","content":"0123456789abcdef"}]}`, message: "rejected: 456789ab"},
		{name: "non-protocol key name", body: `{"vendor_note":"ok"}`, message: "vendor_note is unknown"},
		{name: "tool argument", body: `{"messages":[{"role":"assistant","tool_calls":[{"function":{"arguments":"{\"path\":\"secret/file\"}"}}]}]}`, message: `invalid path secret/file`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newGuard(tc.body)
			if failure, ok := g.sanitize(tc.message); ok {
				t.Fatalf("request echo accepted: %+v", failure)
			}
		})
	}
}

func TestFailureMessageGuardAllowsProtocolKeyNames(t *testing.T) {
	g := newGuard(`{"model":"qwen3-coder","messages":[{"role":"assistant","content":"zzzzzzzzzzzz"}]}`)
	if failure, ok := g.sanitize("messages must be shorter than the model limit"); !ok {
		t.Fatalf("protocol key vocabulary rejected: %+v", failure)
	}
}

func TestFailureMessageGuardStripsControlsAndBoundsUTF8(t *testing.T) {
	g := newGuard(guardTestBody)
	failure, ok := g.sanitize("bad\u0000reason\u001fhere")
	if !ok || failure.Message != "badreasonhere" {
		t.Fatalf("controls = %+v/%v", failure, ok)
	}
	if _, ok := g.sanitize("\u0000\u0001"); ok {
		t.Fatal("all-control message accepted")
	}

	exact := strings.Repeat("a", store.MaxUpstreamFailureMessageBytes)
	failure, ok = g.sanitize(exact)
	if !ok || failure.Truncated || len(failure.Message) != len(exact) {
		t.Fatalf("exact bound = %d/%v/%v", len(failure.Message), failure.Truncated, ok)
	}

	// The last rune does not fit in the byte bound, so it is dropped whole.
	split := strings.Repeat("a", store.MaxUpstreamFailureMessageBytes-1) + "é"
	failure, ok = g.sanitize(split)
	if !ok || !failure.Truncated || len(failure.Message) != store.MaxUpstreamFailureMessageBytes-1 || !utf8.ValidString(failure.Message) {
		t.Fatalf("split rune = %d/%v/%v", len(failure.Message), failure.Truncated, ok)
	}

	over := strings.Repeat("a", (64<<10)+1)
	if _, ok := g.sanitize(over); ok {
		t.Fatal("over-unit message accepted")
	}
	if _, ok := g.sanitize(strings.Repeat("a", store.MaxUpstreamFailureMessageBytes+1)); !ok {
		t.Fatal("long message should truncate, not reject")
	}
	if _, ok := g.sanitize("\xff"); ok {
		t.Fatal("invalid UTF-8 accepted")
	}
}

func failureRecordFixture(t *testing.T) (*store.Store, control.HistoryAPI, string) {
	t.Helper()
	st, api := historyControlFixture(t)
	ctx := context.Background()
	id := fmt.Sprintf("%032x", 1)
	at := int64(1793145599000)
	for n := int64(1); n <= 2; n++ {
		if err := st.StartAttempt(ctx, store.AttemptStart{RequestID: id, Number: n, ProviderID: "a", ModelID: "m", UpstreamModel: "m", ConfigRevision: strings.Repeat("b", 64), Reason: "initial", StartedAtMS: at}); err != nil {
			t.Fatal(err)
		}
		if err := st.FinishAttempt(ctx, store.AttemptOutcome{RequestID: id, Number: n, FinishedAtMS: at + 100, Status: "failed", CommitState: "no"}); err != nil {
			t.Fatal(err)
		}
	}
	return st, api, id
}

func TestRecordUpstreamFailureReachesHistoryDetail(t *testing.T) {
	st, api, id := failureRecordFixture(t)
	ctx := withFailureMessageGuard(context.Background(), protocol.OpenAIChat, []byte(guardTestBody))
	d := &Dispatcher{store: st}
	d.recordUpstreamFailure(ctx, store.AttemptOutcome{RequestID: id, Number: 1, Status: "failed"}, "sk-live-abcdef123456", "upstream rejected sk-live-abcdef123456: model unavailable")
	d.flushUpstreamFailures(ctx)
	guard := failureMessageGuardFromContext(ctx)
	if guard.body != nil || guard.secrets != nil || guard.pending != nil {
		t.Fatal("dispatch cleanup retained request text, credentials or raw failures")
	}
	detail, err := api.Detail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	first := detail.Attempts[0].UpstreamError
	if first == nil || !strings.Contains(first.Message, "[redacted]") || strings.Contains(first.Message, "sk-live-abcdef123456") {
		t.Fatalf("attempt 1 upstream_error = %+v", first)
	}
	if detail.Attempts[1].UpstreamError != nil {
		t.Fatalf("attempt 2 upstream_error = %+v", detail.Attempts[1].UpstreamError)
	}
	raw, err := json.Marshal(detail)
	if err != nil || strings.Contains(string(raw), "sk-live-abcdef123456") {
		t.Fatalf("detail retained credential: %s err=%v", raw, err)
	}
}

func TestRecordUpstreamFailureIgnoresUnsafeOrNonFailureAttempts(t *testing.T) {
	cases := []struct {
		name    string
		ctx     func() context.Context
		status  string
		message string
	}{
		{name: "completed attempt", ctx: func() context.Context {
			return withFailureMessageGuard(context.Background(), protocol.OpenAIChat, []byte(guardTestBody))
		}, status: "completed", message: "upstream text"},
		{name: "no guard", ctx: context.Background, status: "failed", message: "upstream text"},
		{name: "request echo", ctx: func() context.Context {
			return withFailureMessageGuard(context.Background(), protocol.OpenAIChat, []byte(`{"messages":[{"role":"user","content":"summarize the quarterly report"}]}`))
		}, status: "failed", message: "cannot process summarize the quarterly report"},
		{name: "serialized tool argument", ctx: func() context.Context {
			return withFailureMessageGuard(context.Background(), protocol.OpenAIChat, []byte(`{"function":{"arguments":"{\"value\":\"abc\"}"}}`))
		}, status: "failed", message: "invalid value abc"},
		{name: "over-unit message", ctx: func() context.Context {
			return withFailureMessageGuard(context.Background(), protocol.OpenAIChat, []byte(guardTestBody))
		}, status: "failed", message: strings.Repeat("a", (64<<10)+1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, _, id := failureRecordFixture(t)
			d := &Dispatcher{store: st}
			ctx := tc.ctx()
			d.recordUpstreamFailure(ctx, store.AttemptOutcome{RequestID: id, Number: 1, Status: tc.status}, "sk-live-abcdef123456", tc.message)
			d.flushUpstreamFailures(ctx)
			if _, ok := st.UpstreamFailure(id, 1); ok {
				t.Fatal("unsafe or non-failure attempt was recorded")
			}
		})
	}
}
