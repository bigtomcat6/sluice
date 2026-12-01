package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"sluice/internal/upstream"
)

func TestRelayUnknown402UsesFixedMessage(t *testing.T) {
	const (
		fakeKey    = "SYNTHETIC_402_KEY_7c31"
		fakePrompt = "SYNTHETIC_402_PROMPT_9a14"
		privateURL = "https://synthetic.invalid/private/endpoint"
		fakeQuota  = "insufficient_quota SYNTHETIC_402_QUOTA_5e82"
	)
	body := `{"error":{"message":"` + fakeKey + ` ` + fakePrompt + ` ` + privateURL + ` ` + fakeQuota + `"},"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`
	resp := jsonResponse([]byte(body))
	resp.StatusCode = 402

	w := httptest.NewRecorder()
	result, err := Relay(context.Background(), w, resp, RelayOptions{RequestID: testRequestID})
	if err == nil {
		t.Fatal("HTTP 402 must fail the relay")
	}
	if result.Failure.Class != upstream.FailureUnknown402 || result.Failure.Evidence != upstream.EvidenceHTTPStatus || result.Failure.Scope != upstream.ScopeCandidate || result.Failure.Penalty != upstream.PenaltyC60 || !result.Failure.CanFallback {
		t.Fatalf("failure = %+v, want an eligible unknown-402 candidate failure", result.Failure)
	}
	if !strings.Contains(string(result.RawUsage), `"total_tokens":10`) {
		t.Fatalf("RawUsage = %s, want the complete usage object", result.RawUsage)
	}
	message := hotClientMessage(t, w)
	if !strings.Contains(message, "HTTP 402，具体原因未确认") {
		t.Fatalf("client message = %q, want the fixed HTTP 402 explanation", message)
	}
	for _, sentinel := range []string{fakeKey, fakePrompt, privateURL, fakeQuota, "insufficient_quota"} {
		if strings.Contains(message, sentinel) {
			t.Fatalf("client message reflected upstream text %q: %q", sentinel, message)
		}
		if strings.Contains(w.Body.String(), sentinel) {
			t.Fatalf("client body reflected upstream text %q: %q", sentinel, w.Body.String())
		}
		if strings.Contains(result.ErrorCode, sentinel) || strings.Contains(err.Error(), sentinel) {
			t.Fatalf("relay result/error reflected upstream text %q", sentinel)
		}
	}
}

func businessProbe(stream bool, field string) (RelayOptions, *int) {
	callbacks := 0
	return RelayOptions{
		RequestID:      testRequestID,
		ExpectedStream: stream,
		ReasoningField: field,
		OnFirstSemantic: func() {
			callbacks++
		},
	}, &callbacks
}

func assertBusinessSuccess(t *testing.T, result RelayResult, callbacks int) {
	t.Helper()
	if callbacks != 1 || !result.BusinessSuccess || result.Recovery.Candidate == 0 {
		t.Fatalf("business success = %+v, callbacks = %d", result, callbacks)
	}
}

func assertNoBusinessSuccess(t *testing.T, result RelayResult, callbacks, wantCallbacks int) {
	t.Helper()
	if callbacks != wantCallbacks || result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) {
		t.Fatalf("unexpected success evidence = %+v, callbacks = %d want %d", result, callbacks, wantCallbacks)
	}
}

func TestRelayBusinessSuccessEvidence(t *testing.T) {
	t.Run("non-stream content", func(t *testing.T) {
		options, callbacks := businessProbe(false, "")
		result, err := Relay(context.Background(), httptest.NewRecorder(), jsonResponse([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`)), options)
		if err != nil {
			t.Fatal(err)
		}
		assertBusinessSuccess(t, result, *callbacks)
	})

	t.Run("non-stream configured reasoning", func(t *testing.T) {
		options, callbacks := businessProbe(false, "reasoning")
		result, err := Relay(context.Background(), httptest.NewRecorder(), jsonResponse([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning":"why"},"finish_reason":"stop"}]}`)), options)
		if err != nil {
			t.Fatal(err)
		}
		assertBusinessSuccess(t, result, *callbacks)
	})

	t.Run("non-stream tool output", func(t *testing.T) {
		options, callbacks := businessProbe(false, "")
		body := `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"ping","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`
		result, err := Relay(context.Background(), httptest.NewRecorder(), jsonResponse([]byte(body)), options)
		if err != nil {
			t.Fatal(err)
		}
		assertBusinessSuccess(t, result, *callbacks)
	})

	t.Run("non-stream empty result", func(t *testing.T) {
		options, callbacks := businessProbe(false, "")
		result, err := Relay(context.Background(), httptest.NewRecorder(), jsonResponse([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":null},"finish_reason":"stop"}]}`)), options)
		if err != nil {
			t.Fatal(err)
		}
		assertNoBusinessSuccess(t, result, *callbacks, 0)
	})

	t.Run("non-stream error envelope", func(t *testing.T) {
		options, callbacks := businessProbe(false, "")
		result, err := Relay(context.Background(), httptest.NewRecorder(), jsonResponse([]byte(`{"error":{"message":"synthetic failure"}}`)), options)
		if err == nil {
			t.Fatal("a 200 error envelope must fail the relay")
		}
		assertNoBusinessSuccess(t, result, *callbacks, 0)
	})

	t.Run("non-stream shape failure", func(t *testing.T) {
		options, callbacks := businessProbe(false, "")
		result, err := Relay(context.Background(), httptest.NewRecorder(), jsonResponse([]byte(`{"choices":[]}`)), options)
		if err == nil {
			t.Fatal("an invalid non-stream shape must fail")
		}
		assertNoBusinessSuccess(t, result, *callbacks, 0)
	})

	t.Run("non-stream transform failure", func(t *testing.T) {
		options, callbacks := businessProbe(false, "reasoning")
		body := `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning":"why","reasoning_content":"why"},"finish_reason":"stop"}]}`
		result, err := Relay(context.Background(), httptest.NewRecorder(), jsonResponse([]byte(body)), options)
		if err == nil {
			t.Fatal("a reasoning collision must fail")
		}
		assertNoBusinessSuccess(t, result, *callbacks, 0)
	})

	t.Run("non-stream cancellation", func(t *testing.T) {
		options, callbacks := businessProbe(false, "")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		result, err := Relay(ctx, httptest.NewRecorder(), jsonResponse([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`)), options)
		if err == nil {
			t.Fatal("a cancelled non-stream relay must fail")
		}
		assertNoBusinessSuccess(t, result, *callbacks, 0)
	})

	t.Run("non-stream read failure", func(t *testing.T) {
		options, callbacks := businessProbe(false, "")
		resp := jsonResponse(nil)
		resp.Body = io.NopCloser(hotReadFailure{})
		result, err := Relay(context.Background(), httptest.NewRecorder(), resp, options)
		if err == nil {
			t.Fatal("a read failure must fail")
		}
		assertNoBusinessSuccess(t, result, *callbacks, 0)
	})

	t.Run("non-stream write failure", func(t *testing.T) {
		options, callbacks := businessProbe(false, "")
		result, err := Relay(context.Background(), &failingWriter{}, jsonResponse([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`)), options)
		if err == nil {
			t.Fatal("a downstream write failure must fail")
		}
		assertNoBusinessSuccess(t, result, *callbacks, 0)
	})

	t.Run("stream metadata only", func(t *testing.T) {
		options, callbacks := businessProbe(true, "")
		body := "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
			"data: {\"choices\":[{\"index\":0,\"delta\":{}}]}\n\n" +
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"type\":\"function\"}]}}]}\n\n" +
			": keep-alive\n\n" +
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1}}\n\n" +
			"data: [DONE]\n\n"
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse([]byte(body)), options)
		if err != nil {
			t.Fatal(err)
		}
		assertNoBusinessSuccess(t, result, *callbacks, 0)
	})

	t.Run("stream pure metadata DONE", func(t *testing.T) {
		options, callbacks := businessProbe(true, "")
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse([]byte("data: [DONE]\n\n")), options)
		if err != nil {
			t.Fatal(err)
		}
		assertNoBusinessSuccess(t, result, *callbacks, 0)
	})

	t.Run("stream content", func(t *testing.T) {
		options, callbacks := businessProbe(true, "")
		body := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\ndata: [DONE]\n\n"
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse([]byte(body)), options)
		if err != nil {
			t.Fatal(err)
		}
		assertBusinessSuccess(t, result, *callbacks)
	})

	t.Run("stream configured reasoning", func(t *testing.T) {
		options, callbacks := businessProbe(true, "reasoning")
		body := "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"why\"}}]}\n\ndata: [DONE]\n\n"
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse([]byte(body)), options)
		if err != nil {
			t.Fatal(err)
		}
		assertBusinessSuccess(t, result, *callbacks)
	})

	t.Run("stream tool output", func(t *testing.T) {
		options, callbacks := businessProbe(true, "")
		body := "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"type\":\"function\",\"function\":{\"name\":\"ping\",\"arguments\":\"{}\"}}]}}]}\n\ndata: [DONE]\n\n"
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse([]byte(body)), options)
		if err != nil {
			t.Fatal(err)
		}
		assertBusinessSuccess(t, result, *callbacks)
	})

	t.Run("first semantic callback is not final success", func(t *testing.T) {
		callbacks := 0
		w := httptest.NewRecorder()
		run := &relayRun{
			ctx:            context.Background(),
			w:              w,
			resp:           sseResponse([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\ndata: [DONE]\n\n")),
			requestID:      testRequestID,
			expectedStream: true,
			mapping:        upstream.ReasoningMapping{UpstreamField: upstream.LocalReasoningField, LocalField: upstream.LocalReasoningField},
			t:              defaultRelayTimeouts(),
			committer:      newCommitter(w),
		}
		run.onFirstSemantic = func() {
			callbacks++
			if run.res.BusinessSuccess {
				t.Error("first-semantic callback observed final business success")
			}
		}
		result, err := run.execute()
		if err != nil {
			t.Fatal(err)
		}
		assertBusinessSuccess(t, result, callbacks)
	})

	t.Run("stream explicit error after semantic", func(t *testing.T) {
		options, callbacks := businessProbe(true, "")
		body := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n" +
			"data: {\"error\":{\"code\":429,\"message\":\"synthetic rate limit\"}}\n\n"
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse([]byte(body)), options)
		if err == nil {
			t.Fatal("an explicit error after semantic output must fail")
		}
		assertNoBusinessSuccess(t, result, *callbacks, 1)
		if result.Failure.CanFallback {
			t.Fatal("a stream error must never gain fallback eligibility")
		}
	})

	t.Run("privacy stream success", func(t *testing.T) {
		value := "SYNTHETIC_PRIVACY_BUSINESS_6f21"
		fixture := newPrivacyWordFixture(t, value)
		options, callbacks := businessProbe(true, "")
		options.PrivacyRestorer = fixture.restorer
		wire := privacySSEWire(
			privacyStreamFrame(t, map[string]any{"content": fixture.replacement[value]}, nil),
			[]byte("data: [DONE]\n\n"),
		)
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse(wire), options)
		if err != nil {
			t.Fatal(err)
		}
		assertBusinessSuccess(t, result, *callbacks)
	})

	t.Run("privacy stream restoration failure", func(t *testing.T) {
		value := "SYNTHETIC_PRIVACY_FAILURE_2c73"
		fixture := newPrivacyWordFixture(t, value)
		replacement := fixture.replacement[value]
		frames := [][]byte{privacyStreamFrame(t, map[string]any{"content": "kept-prefix"}, nil)}
		for index := 0; index < 129; index++ {
			frames = append(frames, privacyStreamFrame(t, privacyToolDelta(index, fmt.Sprintf("call-%d", index), "tool", replacement, true), nil))
		}
		frames = append(frames, []byte("data: [DONE]\n\n"))
		options, callbacks := businessProbe(true, "")
		options.PrivacyRestorer = fixture.restorer
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse(privacySSEWire(frames...)), options)
		if err == nil {
			t.Fatal("a privacy restoration failure must fail")
		}
		assertNoBusinessSuccess(t, result, *callbacks, 1)
	})

	t.Run("stream cancellation", func(t *testing.T) {
		options, callbacks := businessProbe(true, "")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		body := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n"
		result, err := Relay(ctx, httptest.NewRecorder(), sseResponse([]byte(body)), options)
		if err == nil {
			t.Fatal("a cancelled stream must fail")
		}
		assertNoBusinessSuccess(t, result, *callbacks, 0)
	})

	t.Run("stream write failure", func(t *testing.T) {
		options, callbacks := businessProbe(true, "")
		body := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n"
		result, err := Relay(context.Background(), &failingWriter{}, sseResponse([]byte(body)), options)
		if err == nil {
			t.Fatal("a downstream write failure must fail")
		}
		assertNoBusinessSuccess(t, result, *callbacks, 0)
	})

	t.Run("stream read failure", func(t *testing.T) {
		options, callbacks := businessProbe(true, "")
		resp := sseResponse(nil)
		resp.Body = io.NopCloser(hotReadFailure{})
		result, err := Relay(context.Background(), httptest.NewRecorder(), resp, options)
		if err == nil {
			t.Fatal("a stream read failure must fail")
		}
		assertNoBusinessSuccess(t, result, *callbacks, 0)
	})

	t.Run("stream error envelope before commit", func(t *testing.T) {
		options, callbacks := businessProbe(true, "")
		body := "data: {\"error\":{\"message\":\"synthetic failure\"}}\n\n"
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse([]byte(body)), options)
		if err == nil {
			t.Fatal("a first-frame stream error must fail")
		}
		assertNoBusinessSuccess(t, result, *callbacks, 0)
	})

	t.Run("stream shape failure", func(t *testing.T) {
		options, callbacks := businessProbe(true, "")
		body := "data: {\"choices\":[]}\n\n"
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse([]byte(body)), options)
		if err == nil {
			t.Fatal("an invalid stream shape must fail")
		}
		assertNoBusinessSuccess(t, result, *callbacks, 0)
	})
}

func TestUpstreamErrorMessageTemplates(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		failure upstream.Failure
		want    string
	}{
		{"unknown 401", 401, upstream.Failure{Class: upstream.FailureUnknown401}, "上游返回 HTTP 401，具体原因未确认"},
		{"unknown 402", 402, upstream.Failure{Class: upstream.FailureUnknown402}, "上游返回 HTTP 402，具体原因未确认"},
		{"unknown 403", 403, upstream.Failure{Class: upstream.FailureUnknown403}, "上游返回 HTTP 403，具体原因未确认"},
		{"unknown 404", 404, upstream.Failure{Class: upstream.FailureUnknown404}, "上游所请求资源不可用，请检查模型或端点配置"},
		{"temporary", 503, upstream.Failure{Class: upstream.FailureTemporary}, "上游暂时不可用，请稍后重试"},
		{"rate limit", 429, upstream.Failure{Class: upstream.FailureRateLimit}, "上游触发速率限制，请稍后重试"},
		{"context 400", 400, upstream.Failure{Class: upstream.FailureContext}, "上游上下文长度超过限制，请缩短输入后重试"},
		{"context 413", 413, upstream.Failure{Class: upstream.FailureContext}, "上游上下文长度超过限制，请缩短输入后重试"},
		{"context 422", 422, upstream.Failure{Class: upstream.FailureContext}, "上游上下文长度超过限制，请缩短输入后重试"},
		{"context outside legacy status", 402, upstream.Failure{Class: upstream.FailureContext}, "上游返回 HTTP 402，具体原因未确认"},
		{"context outside legacy 5xx", 500, upstream.Failure{Class: upstream.FailureContext}, "上游暂时不可用，请稍后重试"},
		{"request", 400, upstream.Failure{Class: upstream.FailureRequest}, "上游拒绝了该请求，请检查请求内容"},
		{"content", 400, upstream.Failure{Class: upstream.FailureContent}, "上游拒绝了该请求内容，请调整后重试"},
		{"model", 400, upstream.Failure{Class: upstream.FailureModel}, "上游模型不可用，请检查模型或端点配置"},
		{"capability", 400, upstream.Failure{Class: upstream.FailureCapability}, "上游不支持该请求能力，请检查模型能力配置"},
		{"credential", 401, upstream.Failure{Class: upstream.FailureCredential}, "上游凭据不可用，请检查凭据配置"},
		{"account", 403, upstream.Failure{Class: upstream.FailureAccount}, "上游账户不可用，请检查账户配置"},
		{"quota", 402, upstream.Failure{Class: upstream.FailureQuota}, "上游额度不足，请检查账户额度"},
		{"status fallback 401", 401, upstream.Failure{}, "上游返回 HTTP 401，具体原因未确认"},
		{"status fallback 404", 404, upstream.Failure{}, "上游所请求资源不可用，请检查模型或端点配置"},
		{"status fallback 400", 400, upstream.Failure{}, "上游拒绝了该请求，请检查请求内容"},
		{"status fallback 5xx", 502, upstream.Failure{}, "上游暂时不可用，请稍后重试"},
		{"status fallback unknown", 301, upstream.Failure{}, "上游返回 HTTP 301，具体原因未确认"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := UpstreamErrorMessage(tc.status, tc.failure)
			if got != tc.want {
				t.Fatalf("UpstreamErrorMessage(%d, %+v) = %q, want %q", tc.status, tc.failure, got, tc.want)
			}
			if len(got) > 2*1024 || !utf8.ValidString(got) || strings.IndexFunc(got, unicode.IsControl) >= 0 {
				t.Fatalf("message is not a valid bounded template: %q", got)
			}
		})
	}
}

func TestSafeErrorMessage(t *testing.T) {
	const key = "SYNTHETIC_KEY_6_ONLY"
	t.Run("control reassembly before redaction", func(t *testing.T) {
		var redactorInput string
		got := SafeErrorMessage("rejected Bea\x00rer "+key, func(s string) string {
			redactorInput = s
			s = strings.ReplaceAll(s, "Bearer "+key, "[redacted]")
			return strings.ReplaceAll(s, key, "[redacted]")
		})
		if redactorInput != "rejected Bearer "+key {
			t.Fatalf("redactor input = %q, want control-removed text", redactorInput)
		}
		if got != "rejected [redacted]" {
			t.Fatalf("SafeErrorMessage = %q, want %q", got, "rejected [redacted]")
		}
	})

	t.Run("chinese truncation keeps UTF-8 boundary", func(t *testing.T) {
		got := SafeErrorMessage(strings.Repeat("界", 1000), nil)
		if len(got) > 2*1024 || !utf8.ValidString(got) || strings.IndexFunc(got, unicode.IsControl) >= 0 {
			t.Fatalf("bounded Chinese message is invalid (%d bytes)", len(got))
		}
		if got != strings.Repeat("界", 682) {
			t.Fatalf("Chinese message truncated to %d runes, want 682", utf8.RuneCountInString(got))
		}
	})

	t.Run("redactor output is bounded", func(t *testing.T) {
		got := SafeErrorMessage("safe", func(string) string { return strings.Repeat("r", 3000) })
		if len(got) != 2*1024 || strings.Trim(got, "r") != "" {
			t.Fatalf("redactor output bound = %d bytes", len(got))
		}
	})

	t.Run("invalid UTF-8 and controls are removed", func(t *testing.T) {
		got := SafeErrorMessage("bad\xffinput\x00\n\r\t\x7f\u0085", nil)
		if got != "bad\uFFFDinput" {
			t.Fatalf("sanitized message = %q", got)
		}
	})

	t.Run("provider prefix is inside the final bound", func(t *testing.T) {
		run := &relayRun{providerID: "safe-id_1.2"}
		got := run.clientErrorMessage(strings.Repeat("界", 1000))
		if len(got) > 2*1024 || !utf8.ValidString(got) || !strings.HasPrefix(got, "[safe-id_1.2] ") {
			t.Fatalf("prefixed message is %d bytes and invalid", len(got))
		}
	})
}

func TestRelayEnvelopeBoundAndPostSemanticFailure(t *testing.T) {
	t.Run("200 chat error envelope", func(t *testing.T) {
		cases := []struct {
			name  string
			body  string
			class upstream.FailureClass
		}{
			{"unknown", `{"error":{"message":"synthetic failure"}}`, upstream.FailureNone},
			{"context", `{"error":{"code":"context_length_exceeded","message":"synthetic failure"}}`, upstream.FailureContext},
			{"sse code not generalized", `{"error":{"code":429,"message":"synthetic failure"}}`, upstream.FailureNone},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				options, callbacks := businessProbe(false, "")
				result, err := Relay(context.Background(), httptest.NewRecorder(), jsonResponse([]byte(tc.body)), options)
				if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch {
					t.Fatalf("err = %v, code = %s, want the original protocol failure", err, result.ErrorCode)
				}
				assertNoBusinessSuccess(t, result, *callbacks, 0)
				if result.Failure.Class != tc.class {
					t.Fatalf("failure = %+v, want class %d", result.Failure, tc.class)
				}
				if tc.class == upstream.FailureContext {
					if result.Failure.Evidence != upstream.EvidenceChatProtocol || result.Failure.CanFallback {
						t.Fatalf("context envelope failure = %+v, want protocol evidence without fallback", result.Failure)
					}
				}
			})
		}
	})

	t.Run("trusted SSE error codes before and after semantic", func(t *testing.T) {
		content := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n"
		for _, tc := range []struct {
			code  string
			class upstream.FailureClass
		}{
			{"408", upstream.FailureTemporary},
			{"429", upstream.FailureRateLimit},
			{"500", upstream.FailureTemporary},
			{"599", upstream.FailureTemporary},
		} {
			for _, prefix := range []string{"", content} {
				t.Run(tc.code+"/prefix="+fmt.Sprint(prefix != ""), func(t *testing.T) {
					options, callbacks := businessProbe(true, "")
					body := prefix + "data: {\"error\":{\"code\":" + tc.code + ",\"message\":\"synthetic failure\"}}\n\n"
					result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse([]byte(body)), options)
					if err == nil {
						t.Fatal("a trusted stream error must fail")
					}
					wantCallbacks := 0
					if prefix != "" {
						wantCallbacks = 1
					}
					assertNoBusinessSuccess(t, result, *callbacks, wantCallbacks)
					if result.Failure.Class != tc.class || result.Failure.Evidence != upstream.EvidenceChatProtocol || result.Failure.CanFallback {
						t.Fatalf("failure = %+v, want class %d with protocol evidence and no fallback", result.Failure, tc.class)
					}
				})
			}
		}
	})

	t.Run("error data bound", func(t *testing.T) {
		for _, size := range []int{65536, 65537} {
			t.Run(fmt.Sprint(size), func(t *testing.T) {
				data := streamErrorPayload("429", size)
				options, callbacks := businessProbe(true, "")
				body := append(append([]byte("data: "), data...), '\n', '\n')
				result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse(body), options)
				if err == nil || result.ErrorCode != CodeStreamFailed {
					t.Fatalf("err = %v, code = %s, want the original stream failure", err, result.ErrorCode)
				}
				assertNoBusinessSuccess(t, result, *callbacks, 0)
				if size == 65536 {
					if result.Failure.Class != upstream.FailureRateLimit || result.Failure.Evidence != upstream.EvidenceChatProtocol {
						t.Fatalf("bounded error failure = %+v", result.Failure)
					}
				} else if result.Failure != (upstream.Failure{}) {
					t.Fatalf("oversized error failure = %+v, want neutral", result.Failure)
				}
			})
		}
	})

	t.Run("error words in normal output", func(t *testing.T) {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
				options, callbacks := businessProbe(stream, "")
				body := `{"choices":[{"index":0,"message":{"role":"assistant","content":"error insufficient_quota 429","tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{\"error\":\"rate_limit\"}"}}]},"finish_reason":"tool_calls"}]}`
				resp := jsonResponse([]byte(body))
				if stream {
					body = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"error insufficient_quota 429\",\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"error\\\":\\\"rate_limit\\\"}\"}}]}}]}\n\ndata: [DONE]\n\n"
					resp = sseResponse([]byte(body))
				}
				result, err := Relay(context.Background(), httptest.NewRecorder(), resp, options)
				if err != nil {
					t.Fatal(err)
				}
				assertBusinessSuccess(t, result, *callbacks)
				if result.Failure != (upstream.Failure{}) {
					t.Fatalf("ordinary output produced a failure: %+v", result.Failure)
				}
			})
		}
	})

	t.Run("first frame and deadline cleanup", func(t *testing.T) {
		t.Run("normal first frame", func(t *testing.T) {
			pr, pw := io.Pipe()
			t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
			resp := sseResponse(nil)
			resp.Body = newObserveBody(pr)
			rec := newSignalRecorder()
			callbacks := 0
			done := make(chan RelayResult, 1)
			go func() {
				result, _ := relayWith(context.Background(), rec, resp, RelayOptions{
					RequestID:       testRequestID,
					ExpectedStream:  true,
					OnFirstSemantic: func() { callbacks++ },
				}, relayTimeouts{write: time.Second, idle: time.Second, total: 300 * time.Millisecond})
				done <- result
			}()
			first := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n")
			if _, err := pw.Write(first); err != nil {
				t.Fatal(err)
			}
			select {
			case <-rec.wrote:
			case <-time.After(2 * time.Second):
				t.Fatal("the first frame was not written before the terminal")
			}
			if _, err := pw.Write([]byte(": keep-alive\n\n")); err != nil {
				t.Fatal(err)
			}
			result := <-done
			if result.ErrorCode != CodeUpstreamTimeout || callbacks != 1 || result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) {
				t.Fatalf("deadline result = %+v, callbacks = %d", result, callbacks)
			}
			if !strings.Contains(rec.Body.String(), "hello") || !strings.Contains(rec.Body.String(), ": keep-alive") || strings.Contains(rec.Body.String(), "[DONE]") {
				t.Fatalf("deadline body = %q", rec.Body.String())
			}
		})

		t.Run("privacy retained tail", func(t *testing.T) {
			value := "SYNTHETIC_DEADLINE_TAIL_3e02"
			fixture := newPrivacyWordFixture(t, value)
			replacement := fixture.replacement[value]
			cut := len(replacement) / 2
			if cut == 0 {
				t.Fatal("replacement cannot be split")
			}
			pr, pw := io.Pipe()
			t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
			resp := sseResponse(nil)
			resp.Body = newObserveBody(pr)
			rec := newSignalRecorder()
			callbacks := 0
			done := make(chan RelayResult, 1)
			go func() {
				result, _ := relayWith(context.Background(), rec, resp, RelayOptions{
					RequestID:       testRequestID,
					ExpectedStream:  true,
					PrivacyRestorer: fixture.restorer,
					OnFirstSemantic: func() { callbacks++ },
				}, relayTimeouts{write: time.Second, idle: time.Second, total: 300 * time.Millisecond})
				done <- result
			}()
			first := privacyStreamFrame(t, map[string]any{"content": replacement[:cut]}, nil)
			if _, err := pw.Write(first); err != nil {
				t.Fatal(err)
			}
			if _, err := pw.Write([]byte(": keep-alive\n\n")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-rec.wrote:
			case <-time.After(2 * time.Second):
				t.Fatal("the keepalive was not forwarded while a candidate tail was retained")
			}
			result := <-done
			if result.ErrorCode != CodeUpstreamTimeout || callbacks != 0 || result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) {
				t.Fatalf("privacy deadline result = %+v, callbacks = %d", result, callbacks)
			}
			if !strings.Contains(rec.Body.String(), ": keep-alive") || strings.Contains(rec.Body.String(), replacement) || strings.Contains(rec.Body.String(), value) || strings.Contains(rec.Body.String(), "[DONE]") {
				t.Fatalf("privacy deadline body leaked or faked completion")
			}
		})
	})

	t.Run("write and flush failures have no evidence", func(t *testing.T) {
		content := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n")
		for _, tc := range []struct {
			name string
			w    http.ResponseWriter
		}{
			{"write", &failingWriter{}},
			{"flush", &flushFailingWriter{err: fmt.Errorf("synthetic flush failure")}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				options, callbacks := businessProbe(true, "")
				result, err := Relay(context.Background(), tc.w, sseResponse(content), options)
				if err == nil {
					t.Fatal("a downstream failure must fail")
				}
				assertNoBusinessSuccess(t, result, *callbacks, 0)
			})
		}
		t.Run("privacy flush", func(t *testing.T) {
			value := "SYNTHETIC_PRIVACY_FLUSH_91ab"
			fixture := newPrivacyWordFixture(t, value)
			options, callbacks := businessProbe(true, "")
			options.PrivacyRestorer = fixture.restorer
			wire := privacySSEWire(
				privacyStreamFrame(t, map[string]any{"content": value}, nil),
				[]byte("data: [DONE]\n\n"),
			)
			w := &flushCountingWriter{failAfter: 0}
			result, err := Relay(context.Background(), w, sseResponse(wire), options)
			if err == nil {
				t.Fatal("a privacy flush failure must fail")
			}
			assertNoBusinessSuccess(t, result, *callbacks, 0)
		})
	})

	t.Run("observations are not duplicated", func(t *testing.T) {
		value := "SYNTHETIC_OBSERVATION_COUNT_4d37"
		fixture := newPrivacyWordFixture(t, value)
		replacement := fixture.replacement[value]
		options, callbacks := businessProbe(true, "")
		options.PrivacyRestorer = fixture.restorer
		wire := privacySSEWire(
			privacyStreamFrame(t, map[string]any{"content": replacement}, "stop"),
			privacyUsageFrame(t, map[string]any{"prompt_tokens": 1, "completion_tokens": 2, "total_tokens": 3}),
			[]byte("data: [DONE]\n\n"),
		)
		w := httptest.NewRecorder()
		result, err := Relay(context.Background(), w, sseResponse(wire), options)
		if err != nil {
			t.Fatal(err)
		}
		assertBusinessSuccess(t, result, *callbacks)
		if result.Failure != (upstream.Failure{}) || result.FinishReason == nil || *result.FinishReason != "stop" {
			t.Fatalf("normal observation = %+v", result)
		}
		if !strings.Contains(string(result.RawUsage), `"total_tokens":3`) || result.PrivacyRestored[replacement] != 1 {
			t.Fatalf("usage/restored counts = %s / %v", result.RawUsage, result.PrivacyRestored)
		}
		body := w.Body.String()
		if strings.Count(body, `"finish_reason":"stop"`) != 1 || strings.Count(body, `"total_tokens":3`) != 1 || strings.Count(body, "[DONE]") != 1 {
			t.Fatalf("duplicated finish/usage/DONE in %q", body)
		}
	})
}

func streamErrorPayload(code string, size int) []byte {
	prefix := `{"error":{"code":` + code + `,"message":"`
	suffix := `"}}`
	padding := size - len(prefix) - len(suffix)
	return []byte(prefix + strings.Repeat("x", padding) + suffix)
}
