package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/credentials"
	"sluice/internal/session"
)

// Rejecting against A's limit before discovering its unavailable credential
// must fail the 390000 case: the actual route B allows 393216, not 384000.
func TestTask11Fix1UnavailableOldChoosesActualLimit(t *testing.T) {
	for _, tc := range []struct {
		name, body, code string
		switchB, missing bool
		status, resolves int
	}{
		{"follow_actual_limit", `{"model":"deepseek","messages":[{"role":"assistant","content":"x"}],"max_tokens":390000}`, "", true, true, 200, 2},
		{"same_unavailable_no_follow", string(continuationBody), "credential_unavailable", false, true, 503, 1},
		{"follow_selected_bad_limit", `{"model":"deepseek","messages":[{"role":"assistant","content":"x"}],"max_tokens":393217}`, "invalid_request", true, true, 400, 2},
		{"available_old_keeps_own_limit", `{"model":"deepseek","messages":[{"role":"assistant","content":"x"}],"max_tokens":390000}`, "invalid_request", true, false, 400, 1},
		{"protected_early", `{"model":"deepseek","messages":[{"role":"assistant","content":"x"}],"provider":{}}`, "unsupported_parameter", true, true, 400, 0},
		{"general_conflicting_limits_early", `{"model":"deepseek","messages":[{"role":"assistant","content":"x"}],"max_tokens":390000,"max_completion_tokens":1}`, "conflicting_max_tokens", true, true, 400, 0},
		{"general_invalid_limit_type_early", `{"model":"deepseek","messages":[{"role":"assistant","content":"x"}],"max_tokens":"390000"}`, "invalid_request", true, true, 400, 0},
		{"general_usage_policy_early", `{"model":"deepseek","messages":[{"role":"assistant","content":"x"}],"stream_options":{"include_usage":"invalid"}}`, "invalid_request", true, true, 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var templates []catalog.Template
			for _, id := range []string{"deepseek", "commandcode"} {
				for _, tpl := range catalog.Builtins() {
					if tpl.ID == id {
						tpl.ID = []string{"prof-a", "prof-b"}[len(templates)]
						tpl.BaseURL = fmt.Sprintf("http://127.0.0.1:%d/v1", len(templates)+1)
						templates = append(templates, tpl)
					}
				}
			}
			missing, resolves, calls := false, 0, 0
			var wire map[string]json.RawMessage
			d, st, q, _, _ := hotHarnessCatalogRT(t, seams{
				resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) {
					resolves++
					if missing && ref.Env == "HOT_TEST_A" {
						return "", &credentials.Error{Code: credentials.CodeMissing}
					}
					return "synthetic-key", nil
				},
				roundTrip: hotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Host != "127.0.0.1:1" && req.URL.Host != "127.0.0.1:2" {
						return nil, errors.New("public transport forbidden")
					}
					calls++
					data, err := io.ReadAll(req.Body)
					if err != nil || json.Unmarshal(data, &wire) != nil {
						t.Fatal("request body unavailable")
					}
					if calls == 2 && req.URL.Host != "127.0.0.1:2" {
						t.Error("follow dispatched old account")
					}
					return hotResponse(200, hotOK), nil
				}),
			}, templates)
			if err := hotDispatch(d, httptest.NewRecorder(), hotBody); err != nil {
				t.Fatal(err)
			}
			if tc.switchB {
				if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
					t.Fatal(err)
				}
			}
			current, _ := d.router.CurrentSelection("deepseek")
			before := d.router.Observations()
			missing, resolves = tc.missing, 0
			w := httptest.NewRecorder()
			err := hotDispatch(d, w, json.RawMessage(tc.body))
			if tc.code != "" {
				assertAppCode(t, err, tc.code)
			} else if err != nil {
				t.Errorf("actual B-valid body rejected: %v", err)
			}
			if w.Code != tc.status || resolves != tc.resolves {
				t.Errorf("status/resolves=%d/%d want=%d/%d", w.Code, resolves, tc.status, tc.resolves)
			}
			if after, _ := d.router.CurrentSelection("deepseek"); after != current {
				t.Fatal("admission auto-selected")
			}
			hotShutdown(t, q, false)
			hash, _ := session.IdentifyEndpoint(http.Header{"X-Session-Id": {"synthetic-session"}}, "deepseek", d.secret)
			binding, bindErr := st.LoadTurnBinding(context.Background(), hash, "deepseek")
			if tc.status == 200 {
				row := hotRecord(t, st, 2)
				if calls != 2 || bindErr != nil || binding.ProviderID != "b" || row.ProviderID != "b" || row.Decision != "forced_switch" || row.UpstreamModel != "deepseek/deepseek-v4.1-flash" || row.SelectionGeneration != 2 || string(wire["max_tokens"]) != "390000" || string(wire["model"]) != `"deepseek/deepseek-v4.1-flash"` {
					t.Error("actual route/body/SQLite follow not frozen")
				}
				if _, ok := wire["provider"]; ok {
					t.Error("non-OpenRouter actual account acquired foreign precision")
				}
			} else {
				if calls != 1 || bindErr != nil || binding.ProviderID != "a" || !reflect.DeepEqual(before, d.router.Observations()) {
					t.Error("rejected follow mutated binding/runtime or dispatched")
				}
				if _, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 2)); err == nil {
					t.Error("rejected follow persisted a request")
				}
			}
		})
	}
}

type task11Fix1ReadError struct{ timeout bool }

func (e task11Fix1ReadError) Error() string   { return "synthetic-private-read-cause" }
func (e task11Fix1ReadError) Timeout() bool   { return e.timeout }
func (e task11Fix1ReadError) Temporary() bool { return false }

type task11Fix1Body struct {
	r      io.Reader
	err    error
	cancel context.CancelFunc
}

func (b *task11Fix1Body) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if b.cancel != nil {
		b.cancel()
		b.cancel = nil
	}
	if err == io.EOF && b.err != nil {
		return n, b.err
	}
	return n, err
}
func (*task11Fix1Body) Close() error { return nil }

const task11Fix1Frame = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"},\"finish_reason\":null}]}\n\n"

// These fixtures replace only transport/body IO. Relay, observations, the next
// inbound decision and durable completion are all production paths.
func task11Fix1RelayFollow(t *testing.T, stream bool, payload string, readErr error, cancelled, committed, eligible bool, code string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	templates := hotCatalog()
	for i := range templates {
		templates[i].BaseURL = fmt.Sprintf("http://127.0.0.1:%d/v1", i+1)
	}
	d, st, q, path, _ := hotHarnessCatalogRT(t, seams{roundTrip: hotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "127.0.0.1:1" && req.URL.Host != "127.0.0.1:2" {
			return nil, errors.New("public transport forbidden")
		}
		calls++
		if calls == 1 {
			resp := hotResponse(200, "")
			if stream {
				resp.Header.Set("Content-Type", "text/event-stream")
			}
			body := &task11Fix1Body{r: strings.NewReader(payload), err: readErr}
			if cancelled {
				body.cancel = cancel
			}
			resp.Body = body
			return resp, nil
		}
		return hotResponse(200, hotOK), nil
	})}, templates)
	var logs bytes.Buffer
	d.logger = slog.New(slog.NewTextHandler(&logs, nil))
	body := hotBody
	if stream {
		body = json.RawMessage(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic-prompt"}],"stream":true}`)
	}
	w := httptest.NewRecorder()
	err := hotDispatchContext(d, ctx, w, body)
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != code {
		t.Errorf("safe failure code incorrect: %v want=%s", err, code)
	}
	obs := d.router.Observations()
	if len(obs) != 1 || obs[0].Failed != eligible || obs[0].Inflight != 0 || obs[0].ResultAccount != "a" {
		t.Errorf("relay cause lost: eligible=%v observation=%+v", eligible, obs)
	}
	if calls != 1 {
		t.Fatal("failed inbound retried")
	}
	if committed && (w.Code != 200 || w.Body.String() != task11Fix1Frame) {
		t.Error("committed stream rewritten or replayed")
	}
	if cancelled && w.Body.Len() != 0 {
		t.Error("cancelled read forwarded a frame/error")
	}
	if !cancelled && !committed {
		want := 502
		if code == "upstream_timeout" {
			want = 504
		}
		if w.Code != want || strings.Count(w.Body.String(), `"error":`) != 1 {
			t.Error("precommit failure lost safe single error response")
		}
	}
	if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	if err := hotDispatch(d, httptest.NewRecorder(), continuationBody); err != nil {
		t.Fatal(err)
	}
	hotShutdown(t, q, false)
	first, next := hotRecord(t, st, 1), hotRecord(t, st, 2)
	wantAccount, wantDecision := "a", "turn_continuation"
	if eligible {
		wantAccount, wantDecision = "b", "follow_after_failure"
	}
	if calls != 2 || next.ProviderID != wantAccount || next.Decision != wantDecision || first.UpstreamStatus == nil || *first.UpstreamStatus != 200 || first.ErrorCode == nil || *first.ErrorCode != code {
		t.Error("actual HTTP200 cause/follow/attempts not preserved in SQLite")
	}
	if cancelled && first.Status != "cancelled" {
		t.Error("client cancellation became upstream failure")
	}
	for _, sentinel := range []string{"synthetic-private", "synthetic-key", "synthetic-prompt", "synthetic-session"} {
		if strings.Contains(w.Body.String(), sentinel) || err != nil && strings.Contains(err.Error(), sentinel) || strings.Contains(logs.String(), sentinel) || bytes.Contains(readDurableBytes(t, path), []byte(sentinel)) {
			t.Error("sensitive body/read cause retained or leaked")
		}
	}
}

func hotDispatchContext(d *Dispatcher, ctx context.Context, w http.ResponseWriter, body json.RawMessage) error {
	return d.DispatchRequest(ctx, w, hotRC, http.Header{"X-Session-Id": {"synthetic-session"}}, body)
}

func TestTask11Fix1HTTP200BodyReadCause(t *testing.T) {
	for _, tc := range []struct {
		name, payload, code                             string
		stream, timeout, cancelled, committed, eligible bool
	}{
		{"live_timeout", "synthetic-private-body", "upstream_timeout", false, true, false, false, true},
		{"cancel_wins_timeout", "synthetic-private-body", "cancelled", false, true, true, false, false},
		{"ordinary_net_read_error", "synthetic-private-body", "upstream_read_failed", false, false, false, false, false},
		{"stream_live_timeout", "data: synthetic-private-body", "upstream_timeout", true, true, false, false, true},
		{"committed_stream_timeout", task11Fix1Frame, "upstream_timeout", true, true, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task11Fix1RelayFollow(t, tc.stream, tc.payload, fmt.Errorf("bounded wrapper: %w", task11Fix1ReadError{tc.timeout}), tc.cancelled, tc.committed, tc.eligible, tc.code)
		})
	}
}

func TestTask11Fix1HTTP200SSEDeclaredFailure(t *testing.T) {
	for _, tc := range []struct {
		name, envelope string
		eligible       bool
	}{
		{"408", `{"error":{"code":408,"message":"synthetic-private-sse"}}`, true},
		{"429", `{"error":{"code":429,"message":"synthetic-private-sse"}}`, true},
		{"500", `{"error":{"code":500,"message":"synthetic-private-sse"}}`, true},
		{"503", `{"error":{"code":503,"message":"synthetic-private-sse"}}`, true},
		{"599", `{"error":{"code":599,"message":"synthetic-private-sse"}}`, true},
		{"string_408", `{"error":{"code":"408"}}`, true},
		{"string_429", `{"error":{"code":"429"}}`, true},
		{"string_503", `{"error":{"code":"503"}}`, true},
		{"400", `{"error":{"code":400}}`, false},
		{"unknown", `{"error":{"code":"opaque","message":"503 timeout synthetic-private-sse"}}`, false},
		{"600", `{"error":{"code":600}}`, false},
		{"float", `{"error":{"code":503.0}}`, false},
		{"exponent", `{"error":{"code":5.03e2}}`, false},
		{"string_suffix", `{"error":{"code":"503 unavailable"}}`, false},
		{"missing_code", `{"error":{"message":"429"}}`, false},
		{"outside_error", `{"code":503,"error":{}}`, false},
		{"different_status_field", `{"error":{"status":503}}`, false},
		{"duplicate_code", `{"error":{"code":400,"code":503}}`, false},
		{"opaque_error", `{"error":"503"}`, false},
	} {
		for _, committed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/committed_%t", tc.name, committed), func(t *testing.T) {
				payload := "data: " + tc.envelope + "\n\n"
				if committed {
					payload = task11Fix1Frame + payload
				}
				task11Fix1RelayFollow(t, true, payload, nil, false, committed, tc.eligible, "stream_failed")
			})
		}
	}
	t.Run("client_cancel_excludes_declared_503", func(t *testing.T) {
		task11Fix1RelayFollow(t, true, "data: {\"error\":{\"code\":503,\"message\":\"synthetic-private-sse\"}}\n\n", nil, true, false, false, "cancelled")
	})
}
