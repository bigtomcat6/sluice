package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestC1ContextOverflowSanitizedAndOther4xxUnchanged(t *testing.T) {
	cases := []struct {
		status     int
		body       string
		code       string
		downstream int
	}{
		{413, `{"error":{"message":"C1_SECRET"}}`, "upstream_rejected", 413},
		{413, `{"error":{"code":"context_length_exceeded","message":"C1_SECRET"}}`, "context_length_exceeded", 413},
		{413, `{"error":{"message":"maximum context length C1_SECRET"}}`, "context_length_exceeded", 413},
		{422, `{"error":{"code":"context_length_exceeded","message":"C1_SECRET"}}`, "context_length_exceeded", 400},
		{400, `{"error":{"message":"MAXIMUM CONTEXT LENGTH C1_SECRET"}}`, "context_length_exceeded", 400},
		{400, `{"error":{"message":"context length exceeded C1_SECRET"}}`, "context_length_exceeded", 400},
		{400, `{"error":{"message":"context_length_exceeded C1_SECRET"}}`, "context_length_exceeded", 400},
		{400, `{"error":{"message":"prompt is too long C1_SECRET"}}`, "context_length_exceeded", 400},
		{400, `{"error":{"message":"exceeds the context window C1_SECRET"}}`, "context_length_exceeded", 400},
		{400, `{"error":{"message":"too many tokens C1_SECRET"}}`, "context_length_exceeded", 400},
		{400, `{"error":{"message":"unrelated C1_SECRET"}}`, "upstream_rejected", 400},
	}
	for _, tc := range cases {
		t.Run(tc.body, func(t *testing.T) {
			w := httptest.NewRecorder()
			resp := &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body))}
			_, _ = Relay(context.Background(), w, resp, RelayOptions{RequestID: "c1-fake", RedactError: func(s string) string { return strings.ReplaceAll(s, "C1_SECRET", "[redacted]") }})
			var got struct {
				Error struct {
					Code string `json:"code"`
				}
			}
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if w.Code != tc.downstream || got.Error.Code != tc.code {
				t.Fatalf("got %d %s want %d %s", w.Code, got.Error.Code, tc.downstream, tc.code)
			}
			if strings.Contains(w.Body.String(), "C1_SECRET") {
				t.Fatal("secret escaped")
			}
		})
	}
}

func TestC1ContextOverflowRespectsStatusMapping(t *testing.T) {
	for _, tc := range []struct {
		status     int
		downstream int
		code       string
		retryAfter string
	}{
		{400, 400, "context_length_exceeded", ""},
		{413, 413, "context_length_exceeded", ""},
		{422, 400, "context_length_exceeded", ""},
		{401, 401, "upstream_auth_failed", ""},
		{403, 403, "upstream_auth_failed", ""},
		{404, 404, "upstream_rejected", ""},
		{409, 409, "upstream_rejected", ""},
		{429, 429, "upstream_rate_limited", "120"},
		{500, 502, "upstream_unavailable", ""},
		{503, 502, "upstream_unavailable", ""},
		{599, 502, "upstream_unavailable", ""},
	} {
		for _, body := range []struct{ name, text string }{
			{"tokens", `{"error":{"message":"Too many tokens, please wait C1_SECRET"}}`},
			{"context", `{"error":{"message":"maximum context length C1_SECRET"}}`},
			{"code", `{"error":{"code":"context_length_exceeded","message":"C1_SECRET"}}`},
		} {
			t.Run(fmt.Sprintf("%d/%s", tc.status, body.name), func(t *testing.T) {
				w := httptest.NewRecorder()
				resp := &http.Response{StatusCode: tc.status, Header: http.Header{"Retry-After": {"120"}}, Body: io.NopCloser(strings.NewReader(body.text))}
				result, _ := Relay(context.Background(), w, resp, RelayOptions{RequestID: "c1-fake", RedactError: func(s string) string { return strings.ReplaceAll(s, "C1_SECRET", "[redacted]") }})
				var got struct {
					Error struct {
						Code string `json:"code"`
					}
				}
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if w.Code != tc.downstream || got.Error.Code != tc.code || result.ErrorCode != tc.code || result.UpstreamStatus != tc.status || result.DownstreamStatus != tc.downstream {
					t.Errorf("got %d %s (result %d/%d %s), want %d %s", w.Code, got.Error.Code, result.UpstreamStatus, result.DownstreamStatus, result.ErrorCode, tc.downstream, tc.code)
				}
				if got := w.Header().Get("Retry-After"); got != tc.retryAfter {
					t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
				}
				if strings.Contains(w.Body.String(), "C1_SECRET") {
					t.Fatal("secret escaped")
				}
			})
		}
	}
}
