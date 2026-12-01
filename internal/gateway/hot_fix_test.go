package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"sluice/internal/upstream"
)

func TestHotSanitizedErrorRedaction(t *testing.T) {
	const key = "SYNTHETIC_KEY_6_ONLY"
	for _, tc := range []struct{ name, message string }{
		{"key", "rejected SYNTHETIC_\x00KEY_6_ONLY"},
		{"bearer", "rejected Bea\x00rer SYNTHETIC_\x00KEY_6_ONLY"},
		{"display boundary", strings.Repeat("x", 2040) + "SYNTHETIC_\x00KEY_6_ONLY"},
	} {
		for _, asJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/json=%t", tc.name, asJSON), func(t *testing.T) {
				raw := []byte(tc.message)
				if asJSON {
					raw, _ = json.Marshal(map[string]any{"error": map[string]string{"message": tc.message, "extra": relaySentinelContent}})
				}
				resp := jsonResponse(raw)
				resp.StatusCode = 401
				options := hotRelayOptions(false, "")
				var redactorInput string
				options.RedactError = func(s string) string {
					redactorInput = s
					if strings.ContainsAny(s, "\x00\n\r\t\x7f") || strings.Contains(s, key) || strings.Contains(s, relaySentinelContent) {
						t.Errorf("redactor received raw/unsafe input: %q", s)
					}
					return strings.ReplaceAll(s, key, "[redacted]")
				}
				w := httptest.NewRecorder()
				r, err := Relay(context.Background(), w, resp, options)
				message := hotClientMessage(t, w)
				var typed *RelayError
				if !errors.As(err, &typed) || w.Code != 401 || message != "[a] 上游返回 HTTP 401，具体原因未确认" || r.Failure.Class != upstream.FailureUnknown401 || !utf8.ValidString(message) || strings.IndexFunc(message, unicode.IsControl) >= 0 {
					t.Fatalf("client message=%q status=%d result=%+v err=%v", message, w.Code, r, err)
				}
				if redactorInput == "" {
					t.Fatal("redactor was not part of the final message boundary")
				}
				for _, leak := range []string{key, "Bearer", relaySentinelContent, tc.message} {
					if strings.Contains(w.Body.String(), leak) || strings.Contains(fmt.Sprintf("%+v %v %+v", r, err, typed), leak) {
						t.Fatalf("leak %q escaped client/result/error boundary", leak)
					}
				}
				if r.RawUsage != nil || r.FinishReason != nil {
					t.Fatal("error retained content observation")
				}
			})
		}
	}
}

// Empty configuration must select the same standard contract regardless of the
// deprecated Profile, not an alternate protocol/security mode.
func TestHotProfileIgnoredDefaults(t *testing.T) {
	for _, profile := range []string{"", "reasoning_content", "unused_vendor_a", "unused_vendor_b"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", profile, stream), func(t *testing.T) {
				box := `{"role":"assistant","content":null,"reasoning":"opaque extension","reasoning_content":"visible default","reasoning_details":[{"signature":"opaque"}]}`
				raw := ` {"choices":[{"index":0,"message":` + box + `,"finish_reason":"tool_calls"}]} `
				resp := jsonResponse([]byte(raw))
				if stream {
					raw = "data: {\"choices\":[{\"index\":0,\"delta\":" + box + ",\"finish_reason\":\"tool_calls\"}]}\n\ndata: {\"choices\":[],\"usage\":{}}\n\ndata: [DONE]\n\n"
					resp = sseResponse([]byte(raw))
				}
				w := httptest.NewRecorder()
				r, err := Relay(context.Background(), w, resp, RelayOptions{ReasoningField: profile, RequestID: testRequestID, ExpectedStream: stream})
				wantSemantic := profile == "" || profile == "reasoning_content"
				if err != nil || w.Body.String() != raw || (r.FirstSemanticAt != nil) != wantSemantic || r.FinishReason == nil || *r.FinishReason != "tool_calls" {
					t.Fatalf("default contract result=%+v err=%v body=%s", r, err, w.Body.String())
				}
			})
		}
	}
}

func TestHotProfileCannotBypassShape(t *testing.T) {
	for _, profile := range []string{"", "reasoning_content", "thinking"} {
		for _, stream := range []bool{false, true} {
			for _, choices := range []string{`[]`, `[{"index":1}]`, `[{"index":0},{"index":1}]`} {
				t.Run(fmt.Sprintf("%s/%t/%s", profile, stream, choices), func(t *testing.T) {
					raw := `{"choices":` + choices + `,"extra":"` + relaySentinelContent + `"}`
					resp := jsonResponse([]byte(raw))
					if stream {
						resp = sseResponse([]byte("data: " + raw + "\n\ndata: [DONE]\n\n"))
					}
					w := httptest.NewRecorder()
					r, err := Relay(context.Background(), w, resp, RelayOptions{ReasoningField: profile, RequestID: testRequestID, ExpectedStream: stream})
					if err == nil || r.ErrorCode != CodeUpstreamProtocolMismatch || w.Code != 502 || strings.Contains(w.Body.String(), relaySentinelContent) || strings.Contains(w.Body.String(), "[DONE]") {
						t.Fatalf("shape bypass result=%+v err=%v", r, err)
					}
				})
			}
		}
	}
}

func TestHotProfileOnlyBoundedErrors(t *testing.T) {
	for _, profile := range []string{"", "reasoning_content", "thinking"} {
		for _, tc := range []struct{ raw, want string }{
			{`{"error":{"message":"rejected SYNTHETIC_KEY_6_ONLY"}}`, "上游触发速率限制，请稍后重试"},
			{strings.Repeat("x", 65537), "上游触发速率限制，请稍后重试"},
		} {
			t.Run(fmt.Sprint(profile, "/", len(tc.raw)), func(t *testing.T) {
				resp := jsonResponse([]byte(tc.raw))
				resp.StatusCode = 429
				resp.Header.Set("Retry-After", "7")
				w := httptest.NewRecorder()
				r, err := Relay(context.Background(), w, resp, RelayOptions{ReasoningField: profile, RequestID: testRequestID, RedactError: func(s string) string { return strings.ReplaceAll(s, "SYNTHETIC_KEY_6_ONLY", "[redacted]") }})
				if err == nil || r.ErrorCode != CodeUpstreamRateLimited || w.Code != 429 || w.Header().Get("Retry-After") != "7" || hotClientMessage(t, w) != tc.want || strings.Contains(fmt.Sprintf("%+v %v", r, err), "SYNTHETIC_KEY_6_ONLY") {
					t.Fatalf("profile-only error result=%+v err=%v body=%s", r, err, w.Body.String())
				}
			})
		}
	}
}

func TestHotCollisionAlwaysLocalBeforeCommit(t *testing.T) {
	for _, stream := range []bool{false, true} {
		raw := `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"thinking":"secret","reasoning_content":"secret"},"finish_reason":"stop"}]}`
		resp := jsonResponse([]byte(raw))
		if stream {
			raw = "data: {\"choices\":[{\"index\":0,\"delta\":{\"thinking\":\"secret\",\"reasoning_content\":\"secret\"}}]}\n\ndata: [DONE]\n\n"
			resp = sseResponse([]byte(raw))
		}
		w := httptest.NewRecorder()
		run := &relayRun{ctx: context.Background(), w: w, resp: resp, requestID: testRequestID, expectedStream: stream, mapping: upstream.ReasoningMapping{UpstreamField: "thinking", LocalField: "reasoning_content"}, transform: true, t: defaultRelayTimeouts(), committer: newCommitter(w)}
		r, err := run.execute()
		if err == nil || r.ErrorCode != CodeTransformFailed || w.Code != 502 || r.DownstreamStatus != 502 || r.CommitState != CommitYes || r.FirstSemanticAt != nil || strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "[DONE]") || hotClientMessage(t, w) == "" {
			t.Fatalf("collision result=%+v err=%v", r, err)
		}
	}
}

func TestHotFinishExactKeys(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, alias := range []string{`"FINISH_REASON":"stop"`, `"INDEX":1`, `"CHOICES":[]`, `"CHOICES":[{"index":0,"finish_reason":"stop"}]`} {
			for _, aliasFirst := range []bool{false, true} {
				t.Run(fmt.Sprintf("stream=%t/%s/first=%t", stream, alias, aliasFirst), func(t *testing.T) {
					container := `"message":{"role":"assistant","content":null}`
					if stream {
						container = `"delta":{}`
					}
					choice := `"index":0,` + container + `,"finish_reason":"tool_calls"`
					if !strings.HasPrefix(alias, `"CHOICES"`) {
						if aliasFirst {
							choice = alias + "," + choice
						} else {
							choice += "," + alias
						}
					}
					top := `"choices":[{` + choice + `}]`
					if strings.HasPrefix(alias, `"CHOICES"`) {
						if aliasFirst {
							top = alias + "," + top
						} else {
							top += "," + alias
						}
					}
					raw := " {" + top + "} "
					resp := jsonResponse([]byte(raw))
					if stream {
						raw = "data: " + raw + "\n\ndata: {\"choices\":[],\"usage\":{}}\n\ndata: [DONE]\n\n"
						resp = sseResponse([]byte(raw))
					}
					w := httptest.NewRecorder()
					r, err := Relay(context.Background(), w, resp, hotRelayOptions(stream, ""))
					if err != nil || r.FinishReason == nil || *r.FinishReason != "tool_calls" || w.Body.String() != raw {
						t.Fatalf("exact finish result=%+v err=%v body=%s", r, err, w.Body.String())
					}
				})
			}
		}
	}
}

func TestHotFinishAliasesCannotInventOrReset(t *testing.T) {
	for _, reason := range []string{"", `,"finish_reason":null`} {
		raw := "data: {\"choices\":[{\"index\":0,\"delta\":{}" + reason + ",\"FINISH_REASON\":\"stop\"}],\"CHOICES\":[{\"INDEX\":0,\"FINISH_REASON\":\"stop\"}]}\n\ndata: [DONE]\n\n"
		w := httptest.NewRecorder()
		r, err := Relay(context.Background(), w, sseResponse([]byte(raw)), hotRelayOptions(true, ""))
		if err != nil || r.FinishReason != nil || w.Body.String() != raw {
			t.Fatalf("invented finish result=%+v err=%v", r, err)
		}
	}
	for _, stop := range []bool{false, true} {
		raw := "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\",\"FINISH_REASON\":\"stop\"}]}\n\n"
		want := "tool_calls"
		if stop {
			raw += "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\",\"FINISH_REASON\":\"tool_calls\"}]}\n\n"
			want = "stop"
		}
		raw += "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":null,\"FINISH_REASON\":\"length\"}]}\n\ndata: {\"choices\":[],\"usage\":{}}\n\ndata: [DONE]\n\n"
		w := httptest.NewRecorder()
		r, err := Relay(context.Background(), w, sseResponse([]byte(raw)), hotRelayOptions(true, ""))
		if err != nil || r.FinishReason == nil || *r.FinishReason != want || r.RawUsage == nil || w.Body.String() != raw {
			t.Fatalf("reset finish result=%+v err=%v want=%s", r, err, want)
		}
	}
}
