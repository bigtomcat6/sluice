package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"sluice/internal/upstream"
)

func hotRelayOptions(stream bool, field string) RelayOptions {
	return RelayOptions{RequestID: testRequestID, ProviderID: "a", ReasoningField: field, ExpectedStream: stream}
}

func hotClientMessage(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error     struct{ Code, Message string }
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.RequestID != testRequestID || body.Error.Code == "" {
		t.Fatalf("local error envelope: %s", w.Body.String())
	}
	return body.Error.Message
}

func TestHotUpstreamStatus(t *testing.T) {
	for _, tc := range []struct {
		upstream, want int
		code           string
		class          upstream.FailureClass
		message        string
	}{
		{401, 401, "upstream_auth_failed", upstream.FailureUnknown401, "上游返回 HTTP 401，具体原因未确认"},
		{403, 403, "upstream_auth_failed", upstream.FailureUnknown403, "上游返回 HTTP 403，具体原因未确认"},
		{429, 429, "upstream_rate_limited", upstream.FailureRateLimit, "上游触发速率限制，请稍后重试"},
		{400, 400, "upstream_rejected", upstream.FailureRequest, "上游拒绝了该请求，请检查请求内容"},
		{404, 404, "upstream_rejected", upstream.FailureUnknown404, "上游所请求资源不可用，请检查模型或端点配置"},
		{422, 422, "upstream_rejected", upstream.FailureRequest, "上游拒绝了该请求，请检查请求内容"},
		{499, 499, "upstream_rejected", upstream.FailureNone, "上游拒绝了该请求，请检查请求内容"},
		{500, 502, "upstream_unavailable", upstream.FailureTemporary, "上游暂时不可用，请稍后重试"},
		{503, 502, "upstream_unavailable", upstream.FailureTemporary, "上游暂时不可用，请稍后重试"},
		{599, 502, "upstream_unavailable", upstream.FailureTemporary, "上游暂时不可用，请稍后重试"},
		{301, 502, "upstream_unavailable", upstream.FailureNone, "上游返回 HTTP 301，具体原因未确认"},
		{302, 502, "upstream_unavailable", upstream.FailureNone, "上游返回 HTTP 302，具体原因未确认"},
		{307, 502, "upstream_unavailable", upstream.FailureNone, "上游返回 HTTP 307，具体原因未确认"},
	} {
		t.Run(fmt.Sprint(tc.upstream), func(t *testing.T) {
			w := httptest.NewRecorder()
			resp := jsonResponse([]byte(`{"error":{"message":"context too long"}}`))
			resp.StatusCode = tc.upstream
			resp.Header.Set("Location", "https://synthetic.invalid/no-follow")
			resp.Header.Set("Authorization", "synthetic-secret-header")
			r, err := Relay(context.Background(), w, resp, hotRelayOptions(false, "reasoning_content"))
			if err == nil || w.Code != tc.want || r.DownstreamStatus != tc.want || r.UpstreamStatus != tc.upstream || r.ErrorCode != tc.code || r.TerminalState != TerminalFailed || r.Failure.Class != tc.class || hotClientMessage(t, w) != "[a] "+tc.message {
				t.Fatalf("status=%d result=%+v err=%v", w.Code, r, err)
			}
			var typed *RelayError
			if !errors.As(err, &typed) || typed.Code != tc.code || !strings.Contains(w.Body.String(), `"code":"`+tc.code+`"`) || r.RawUsage != nil || r.FinishReason != nil {
				t.Fatal("status category or content-free result disagrees with client envelope")
			}
			if strings.Contains(fmt.Sprintf("%+v %v", r, err), "context too long") || w.Header().Get("Location") != "" || w.Header().Get("Authorization") != "" {
				t.Fatal("error content retained or forbidden header forwarded")
			}
		})
	}
}

func TestHotRetryAfter(t *testing.T) {
	for _, value := range []string{"0", "7", "Wed, 21 Oct 2015 07:28:00 GMT", "", "-1", "1.5", "tomorrow", "7\r\nsecret"} {
		for _, status := range []int{429, 400, 503} {
			resp := jsonResponse(nil)
			resp.StatusCode = status
			resp.Header.Set("Retry-After", value)
			w := httptest.NewRecorder()
			_, err := Relay(context.Background(), w, resp, hotRelayOptions(false, ""))
			want := ""
			if status == 429 && (value == "0" || value == "7" || value == "Wed, 21 Oct 2015 07:28:00 GMT") {
				want = value
			}
			if err == nil || w.Header().Get("Retry-After") != want {
				t.Fatalf("status=%d Retry-After=%q want=%q", status, w.Header().Get("Retry-After"), want)
			}
		}
	}
}

func TestHotErrorMessages(t *testing.T) {
	const sentinel = "SYNTHETIC_ERROR_TEXT_4b71"
	const key = "SYNTHETIC_KEY_6_ONLY"
	for _, tc := range []struct {
		name       string
		body       string
		upstream   int
		wantStatus int
		code       string
		class      upstream.FailureClass
		message    string
		usage      string
	}{
		{
			name: "400 rejected", body: `{"error":{"message":"` + sentinel + ` ` + key + `","extra":"not returned"},"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
			upstream: 400, wantStatus: 400, code: CodeUpstreamRejected, class: upstream.FailureRequest,
			message: "上游拒绝了该请求，请检查请求内容", usage: `"total_tokens":5`,
		},
		{
			name: "402 unknown", body: `{"error":{"message":"insufficient_quota ` + sentinel + ` https://synthetic.invalid/private"}}`,
			upstream: 402, wantStatus: 402, code: CodeUpstreamRejected, class: upstream.FailureUnknown402,
			message: "上游返回 HTTP 402，具体原因未确认",
		},
		{
			name: "404 resource", body: `{"error":{"message":"` + sentinel + ` not found"}}`,
			upstream: 404, wantStatus: 404, code: CodeUpstreamRejected, class: upstream.FailureUnknown404,
			message: "上游所请求资源不可用，请检查模型或端点配置",
		},
		{
			name: "429 rate", body: `{"error":{"message":"` + sentinel + ` rate"}}`,
			upstream: 429, wantStatus: 429, code: CodeUpstreamRateLimited, class: upstream.FailureRateLimit,
			message: "上游触发速率限制，请稍后重试",
		},
		{
			name: "500 temporary", body: `{"error":{"message":"` + sentinel + ` unavailable"}}`,
			upstream: 500, wantStatus: 502, code: CodeUpstreamUnavailable, class: upstream.FailureTemporary,
			message: "上游暂时不可用，请稍后重试",
		},
		{
			name: "413 unclassified stays generic", body: `{"error":{"message":"` + sentinel + `"}}`,
			upstream: 413, wantStatus: 413, code: CodeUpstreamRejected, class: upstream.FailureNone,
			message: "上游拒绝了该请求，请检查请求内容",
		},
		{
			name: "413 clear context phrase", body: `{"error":{"message":"maximum context length ` + sentinel + `"}}`,
			upstream: 413, wantStatus: 413, code: CodeContextLengthExceeded, class: upstream.FailureNone,
			message: "上游上下文长度超过限制，请缩短输入后重试",
		},
		{
			name: "422 structured context", body: `{"error":{"code":"context_length_exceeded","message":"` + sentinel + `"}}`,
			upstream: 422, wantStatus: 400, code: CodeContextLengthExceeded, class: upstream.FailureContext,
			message: "上游上下文长度超过限制，请缩短输入后重试",
		},
		{
			name: "400 legacy phrase", body: `{"error":{"message":"maximum context length ` + sentinel + `"}}`,
			upstream: 400, wantStatus: 400, code: CodeContextLengthExceeded, class: upstream.FailureRequest,
			message: "上游上下文长度超过限制，请缩短输入后重试",
		},
		{
			name: "plain text", body: "plain rejection " + sentinel,
			upstream: 400, wantStatus: 400, code: CodeUpstreamRejected, class: upstream.FailureRequest,
			message: "上游拒绝了该请求，请检查请求内容",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := jsonResponse([]byte(tc.body))
			resp.StatusCode = tc.upstream
			options := hotRelayOptions(false, "")
			var redactorSawRaw bool
			options.RedactError = func(s string) string {
				if strings.Contains(s, sentinel) || strings.Contains(s, key) {
					redactorSawRaw = true
				}
				return strings.ReplaceAll(s, key, "[redacted]")
			}
			w := httptest.NewRecorder()
			r, err := Relay(context.Background(), w, resp, options)
			message := hotClientMessage(t, w)
			if err == nil || w.Code != tc.wantStatus || r.DownstreamStatus != tc.wantStatus || r.UpstreamStatus != tc.upstream || r.ErrorCode != tc.code || r.Failure.Class != tc.class {
				t.Fatalf("status=%d result=%+v err=%v", w.Code, r, err)
			}
			if message != "[a] "+tc.message || !utf8.ValidString(message) || strings.IndexFunc(message, unicode.IsControl) >= 0 {
				t.Fatalf("message=%q want=%q", message, "[a] "+tc.message)
			}
			if tc.usage == "" {
				if r.RawUsage != nil {
					t.Fatalf("RawUsage = %s, want nil", r.RawUsage)
				}
			} else if !strings.Contains(string(r.RawUsage), tc.usage) {
				t.Fatalf("RawUsage = %s, want %s", r.RawUsage, tc.usage)
			}
			var typed *RelayError
			if !errors.As(err, &typed) || strings.Contains(w.Body.String(), sentinel) || strings.Contains(w.Body.String(), key) || strings.Contains(fmt.Sprintf("%+v %v", r, typed), sentinel) || strings.Contains(fmt.Sprintf("%+v %v", r, typed), key) || redactorSawRaw {
				t.Fatal("raw error content or credential escaped safe result")
			}
		})
	}
}

// Arbitrary body errors must never have Error/Is/As invoked by the redactor.
type hotHostileError struct{}

func (hotHostileError) Error() string { panic("untrusted error method") }
func (hotHostileError) Is(error) bool { panic("untrusted Is method") }
func (hotHostileError) As(any) bool   { panic("untrusted As method") }

type hotErrorReader struct{}

func (hotErrorReader) Read(p []byte) (int, error) {
	return copy(p, `{"error":{"message":"SYNTHETIC_PARTIAL_READ_KEY"}}`), hotHostileError{}
}

type hotReadFailure struct{}

func (hotReadFailure) Read([]byte) (int, error) { return 0, errors.New("synthetic read failure") }

func TestHotErrorReadAndBound(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reader io.Reader
		want   string
	}{
		{"read error", hotErrorReader{}, "[a] 上游暂时不可用，请稍后重试"},
		{"oversize", strings.NewReader(strings.Repeat("z", 100000)), "[a] 上游暂时不可用，请稍后重试"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := newObserveBody(tc.reader)
			resp := jsonResponse(nil)
			resp.StatusCode, resp.Body = 503, body
			w := httptest.NewRecorder()
			r, err := Relay(context.Background(), w, resp, hotRelayOptions(false, ""))
			if err == nil || hotClientMessage(t, w) != tc.want || body.count.Load() != 1 || r.RawUsage != nil || r.FinishReason != nil || r.Failure != (upstream.Failure{}) {
				t.Fatalf("read failure outcome: %+v", r)
			}
		})
	}
	// The cap+1 read is also an I/O bound, not only a display bound.
	reader := &hotCountingReader{remaining: 100000}
	resp := jsonResponse(nil)
	resp.StatusCode, resp.Body = 400, io.NopCloser(reader)
	_, _ = Relay(context.Background(), httptest.NewRecorder(), resp, hotRelayOptions(false, ""))
	if reader.read != 65537 {
		t.Fatalf("read=%d, want cap+1", reader.read)
	}
}

type hotCountingReader struct{ remaining, read int }

func (r *hotCountingReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.remaining)
	for i := range p[:n] {
		p[i] = 'x'
	}
	r.remaining -= n
	r.read += n
	return n, nil
}

func TestHotProviderPrefixSafe(t *testing.T) {
	for _, id := range []string{"a", "safe-id_1.2", "bad\nprovider", "x] forged", strings.Repeat("x", 65), "UPPER"} {
		options := hotRelayOptions(false, "reasoning_content")
		options.ProviderID = id
		resp := jsonResponse([]byte("rejected"))
		resp.StatusCode = 400
		w := httptest.NewRecorder()
		_, err := Relay(context.Background(), w, resp, options)
		if err == nil {
			t.Fatal("expected rejection")
		}
		want := "上游拒绝了该请求，请检查请求内容"
		if id == "a" || id == "safe-id_1.2" {
			want = "[" + id + "] " + want
		}
		if hotClientMessage(t, w) != want {
			t.Fatal("unvalidated provider reflected")
		}
	}
}

func TestHotReasoningResponse(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, field := range []string{"thinking", "reasoning", "reasoning_content", ""} {
			t.Run(fmt.Sprintf("stream=%t/field=%s", stream, field), func(t *testing.T) {
				wireField := field
				if wireField == "" {
					wireField = "reasoning_content"
				}
				box := `{"role":"assistant","content":null,"` + wireField + `":"synthetic thought","reasoning_details":[{"signature":"opaque","number":9007199254740993}],"vendor_extra":{"n":9007199254740993}}`
				body := ` {"choices":[{"index":0,"message":` + box + `,"finish_reason":"tool_calls"}],"extra":9007199254740993} `
				resp := jsonResponse([]byte(body))
				if stream {
					body = ": comment\r\nid: 6\r\nx-extension: keep\r\ndata: {\"choices\":[{\"index\":0,\"delta\":" + box + ",\"finish_reason\":\"tool_calls\"}],\"extra\":9007199254740993}\r\n\r\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":10}}\n\ndata: [DONE]\n\n"
					resp = sseResponse([]byte(body))
				}
				w := httptest.NewRecorder()
				options := hotRelayOptions(stream, field)
				r, err := Relay(context.Background(), w, resp, options)
				if err != nil || r.FirstSemanticAt == nil || r.FinishReason == nil || *r.FinishReason != "tool_calls" {
					t.Fatalf("reasoning result=%+v err=%v", r, err)
				}
				out := w.Body.String()
				if !strings.Contains(out, `"reasoning_content":"synthetic thought"`) || !strings.Contains(out, `"signature":"opaque"`) || !strings.Contains(out, `9007199254740993`) || !strings.Contains(out, `"vendor_extra"`) || strings.Contains(out, `"content":"synthetic thought"`) {
					t.Fatal("reasoning mapping lost opaque fields or entered content")
				}
				if wireField == "reasoning_content" && out != body {
					t.Fatal("no-rename path changed raw bytes")
				}
				if stream && (!strings.HasPrefix(out, ": comment\r\nid: 6\r\nx-extension: keep\r\n") || r.RawUsage == nil) {
					t.Fatal("SSE metadata or usage lost")
				}
				if strings.Contains(fmt.Sprint(r), "synthetic thought") || strings.Contains(fmt.Sprint(r), "opaque") {
					t.Fatal("reasoning history retained")
				}
			})
		}
	}
}

func TestHotFinishLatestNonNull(t *testing.T) {
	for _, tc := range []struct{ frames, want string }{
		{`{"index":0,"delta":{},"finish_reason":"tool_calls"}`, "tool_calls"},
		{`{"index":0,"delta":{},"finish_reason":"tool_calls"}` + "\n" + `{"index":0,"delta":{},"finish_reason":"stop"}`, "stop"},
		{`{"index":0,"delta":{},"finish_reason":null}`, ""},
		{`{"index":0,"delta":{}}`, ""},
	} {
		body := ""
		for _, frame := range strings.Split(tc.frames, "\n") {
			body += "data: {\"choices\":[" + frame + "]}\n\n"
		}
		body += "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":null}]}\n\ndata: {\"choices\":[],\"usage\":{\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"
		w := httptest.NewRecorder()
		r, err := Relay(context.Background(), w, sseResponse([]byte(body)), hotRelayOptions(true, ""))
		if err != nil || w.Body.String() != body || r.RawUsage == nil || (tc.want == "" && r.FinishReason != nil) || (tc.want != "" && (r.FinishReason == nil || *r.FinishReason != tc.want)) {
			t.Fatalf("finish=%v err=%v", r.FinishReason, err)
		}
	}
}

// Preserves the existing TTFT eligibility rules on configuration-driven paths;
// reasoning is not required to carry legacy signed reasoning_details.
func TestHotReasoningSemanticEligibility(t *testing.T) {
	for _, tc := range []struct {
		box      string
		semantic bool
	}{
		{`{"reasoning":"unsigned thought"}`, true},
		{`{"reasoning":"unsigned thought","reasoning_details":[{"text":"unsigned detail"}]}`, true},
		{`{"reasoning":""}`, false}, {`{"reasoning":null}`, false},
		{`{"reasoning_details":[{"text":"not TTFT"}]}`, false},
		{`{"reasoning_content":"unmapped extension"}`, false},
		{`{"vendor_extra":{"opaque":9007199254740993}}`, false},
		{`{"content":"answer"}`, true},
		{`{"tool_calls":[{"index":0,"function":{"arguments":"partial"}}]}`, true},
	} {
		wire := "data: {\"choices\":[{\"index\":0,\"delta\":" + tc.box + "}]}\n\ndata: [DONE]\n\n"
		w := httptest.NewRecorder()
		options := hotRelayOptions(true, "reasoning")
		r, err := Relay(context.Background(), w, sseResponse([]byte(wire)), options)
		if err != nil || (r.FirstSemanticAt != nil) != tc.semantic || r.FinishReason != nil {
			t.Fatalf("eligibility=%t result=%+v err=%v", tc.semantic, r, err)
		}
		if !strings.Contains(tc.box, `"reasoning":`) && w.Body.String() != wire {
			t.Fatal("no configured-field rename must preserve raw bytes")
		}
	}
}

func TestHotCollisionAndShape(t *testing.T) {
	valid := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"kept\"}}]}\n\n"
	for _, tc := range []struct{ name, raw, code string }{
		{"collision", `{"choices":[{"index":0,"delta":{"thinking":"secret","reasoning_content":"secret"}}]}`, CodeTransformFailed},
		{"missing index", `{"choices":[{"delta":{"thinking":"secret"}}]}`, CodeUpstreamProtocolMismatch},
		{"nonzero index", `{"choices":[{"index":1,"delta":{}}]}`, CodeUpstreamProtocolMismatch},
		{"multiple choices", `{"choices":[{"index":0,"delta":{}},{"index":1,"delta":{}}]}`, CodeUpstreamProtocolMismatch},
		{"empty choices without usage", `{"choices":[]}`, CodeUpstreamProtocolMismatch},
		{"null usage", `{"choices":[],"usage":null}`, CodeUpstreamProtocolMismatch},
		{"duplicate", `{"choices":[{"index":0,"delta":{"thinking":"secret","thinking":"other"}}]}`, CodeUpstreamProtocolMismatch},
		{"error", `{"error":{"message":"secret"}}`, CodeStreamFailed},
		{"bad UTF8", "{\"choices\":[{\"index\":0,\"delta\":{\"content\":\"secret\xff\"}}]}", CodeUpstreamProtocolMismatch},
	} {
		for _, prefix := range []string{"", valid} {
			t.Run(tc.name+fmt.Sprint(prefix != ""), func(t *testing.T) {
				w := httptest.NewRecorder()
				r, err := Relay(context.Background(), w, sseResponse([]byte(prefix+"data: "+tc.raw+"\n\ndata: [DONE]\n\n")), hotRelayOptions(true, "thinking"))
				if err == nil || r.ErrorCode != tc.code || strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "[DONE]") || r.FinishReason != nil {
					t.Fatalf("result=%+v err=%v", r, err)
				}
				if prefix == "" {
					if w.Code != 502 || r.DownstreamStatus != 502 || r.FirstSemanticAt != nil {
						t.Fatal("precommit must replace with 502, no TTFT")
					}
				} else if w.Code != 200 || w.Body.String() != valid {
					t.Fatal("postcommit must terminate retaining only prefix")
				}
			})
		}
	}
	for _, raw := range []string{
		`{"choices":[{"index":0,"message":{"role":"assistant","content":null,"thinking":"secret","reasoning_content":"secret"},"finish_reason":"stop"}]}`,
		`{"choices":[]}`, `{"choices":[{"index":0,"message":{"role":"user","content":"secret"},"finish_reason":"stop"}]}`,
	} {
		w := httptest.NewRecorder()
		r, err := Relay(context.Background(), w, jsonResponse([]byte(raw)), hotRelayOptions(false, "thinking"))
		if err == nil || w.Code != 502 || r.FirstSemanticAt != nil || r.FinishReason != nil || strings.Contains(w.Body.String(), "secret") {
			t.Fatal("nonstream bad shape/collision escaped")
		}
	}
}

func TestHotResponseModes(t *testing.T) {
	for _, stream := range []bool{false, true} {
		resp := sseResponse([]byte("secret"))
		if stream {
			resp = jsonResponse([]byte("secret"))
		}
		w := httptest.NewRecorder()
		r, err := Relay(context.Background(), w, resp, hotRelayOptions(stream, ""))
		if err == nil || w.Code != 502 || r.ErrorCode != CodeUpstreamProtocolMismatch || r.FirstByteAt != nil || strings.Contains(w.Body.String(), "secret") {
			t.Fatal("wrong response mode accepted")
		}
	}
}

func TestHotResponseReadCancelTimeout(t *testing.T) {
	for _, stream := range []bool{false, true} {
		resp := jsonResponse(nil)
		if stream {
			resp = sseResponse(nil)
		}
		resp.Body = io.NopCloser(hotReadFailure{})
		r, err := Relay(context.Background(), httptest.NewRecorder(), resp, hotRelayOptions(stream, ""))
		if err == nil || r.ErrorCode != CodeUpstreamReadFailed {
			t.Fatal("read failure not safely classified")
		}
	}
	for _, status := range []int{200, 503} {
		for _, cause := range []string{"cancel", "deadline", "idle", "total"} {
			t.Run(fmt.Sprintf("%d/%s", status, cause), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if cause == "deadline" {
					var deadlineCancel context.CancelFunc
					ctx, deadlineCancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
					defer deadlineCancel()
				}
				pr, pw := io.Pipe()
				defer pw.Close()
				resp := sseResponse(nil)
				body := newObserveBody(pr)
				resp.StatusCode, resp.Body = status, body
				timeouts := relayTimeouts{write: time.Second}
				if cause == "cancel" {
					cancel()
				}
				if cause == "idle" {
					timeouts.idle = 10 * time.Millisecond
				}
				if cause == "total" {
					timeouts.total = 10 * time.Millisecond
				}
				w := httptest.NewRecorder()
				r, err := relayWith(ctx, w, resp, hotRelayOptions(true, ""), timeouts)
				want := CodeUpstreamTimeout
				if cause == "cancel" {
					want = CodeCancelled
				}
				if err == nil || r.ErrorCode != want || body.count.Load() != 1 || strings.Contains(w.Body.String(), "[DONE]") {
					t.Fatalf("result=%+v err=%v", r, err)
				}
			})
		}
	}
}
