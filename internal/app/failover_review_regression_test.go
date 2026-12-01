package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/session"
	"sluice/internal/upstream"
)

type failedResponseTail struct{}

func (failedResponseTail) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestFailoverRequiresCompleteBoundedErrorResponse(t *testing.T) {
	for _, status := range []int{429, 502, 503, 504} {
		for _, tc := range []struct {
			name string
			size int
			torn bool
			want int
		}{
			{"small_eof", 1024, false, 2},
			{"limit_minus_one_eof", (64 << 10) - 1, false, 2},
			{"exact_limit_eof", 64 << 10, false, 2},
			{"oversize_eof", (64 << 10) + 1, false, 1},
			{"exact_limit_truncated", 64 << 10, true, 1},
		} {
			t.Run(fmt.Sprintf("%d/%s", status, tc.name), func(t *testing.T) {
				calls := 0
				d, st := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
					calls++
					if calls > 1 {
						return hotResponse(200, hotOK), nil
					}
					var body io.Reader = strings.NewReader(strings.Repeat(" ", tc.size-2) + "{}")
					if tc.torn {
						body = io.MultiReader(body, failedResponseTail{})
					}
					response := hotResponse(status, "")
					response.Body = io.NopCloser(body)
					response.ContentLength = int64(tc.size)
					if tc.torn {
						response.ContentLength++
					}
					return response, nil
				}))
				w, err := failoverDispatch(d, context.Background(), false)
				if calls != tc.want {
					t.Fatalf("dispatches=%d, want %d (HTTP %d, error %v)", calls, tc.want, w.Code, err)
				}
				if tc.want == 2 {
					if err != nil || w.Code != 200 {
						t.Fatal("complete error response did not permit backup", w.Code, err)
					}
					return
				}
				wantStatus, wantCode := 502, gateway.CodeUpstreamUnavailable
				if status == 429 {
					wantStatus, wantCode = 429, gateway.CodeUpstreamRateLimited
				}
				assertAppCode(t, err, wantCode)
				if w.Code != wantStatus {
					t.Fatal("incomplete response did not follow the real status mapping", w.Code)
				}
				rows, err := st.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1))
				if err != nil || len(rows) != 1 || rows[0].ErrorCode == nil || *rows[0].ErrorCode != wantCode {
					t.Fatal("incomplete response attempt metadata", rows, err)
				}
				id := fakeHealthIdentity(t, d, "fake", "large", "C1_FAKE_SECRET")
				if state := d.health.State(id); state.State != "unknown" || state.RetryAt != nil {
					t.Fatalf("incomplete body derived a health penalty: %+v", state)
				}
			})
		}
	}
}

// TestFailoverIncompleteErrorBodyMapsRealStatus fixes the client and audit
// mapping for a final non-2xx response whose error body was oversized or torn.
// The expected rows are literal copies of the default relay mapping, not
// derived from the production classifier.
func TestFailoverIncompleteErrorBodyMapsRealStatus(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		for _, tc := range []struct {
			name, retryAfter string
			status           int
			wantStatus       int
			wantCode         string
			wantMessage      string
		}{
			{"401", "", 401, 401, gateway.CodeUpstreamAuthFailed, "[fake] 上游返回 HTTP 401，具体原因未确认"},
			{"403", "", 403, 403, gateway.CodeUpstreamAuthFailed, "[fake] 上游返回 HTTP 403，具体原因未确认"},
			{"429", "7", 429, 429, gateway.CodeUpstreamRateLimited, "[fake] 上游触发速率限制，请稍后重试"},
			{"302", "", 302, http.StatusBadGateway, gateway.CodeUpstreamUnavailable, "[fake] 上游返回 HTTP 302，具体原因未确认"},
			{"500", "", 500, http.StatusBadGateway, gateway.CodeUpstreamUnavailable, "[fake] 上游暂时不可用，请稍后重试"},
			{"413", "", 413, http.StatusRequestEntityTooLarge, gateway.CodeUpstreamRejected, "[fake] 上游拒绝了该请求，请检查请求内容"},
		} {
			for _, body := range []struct {
				name   string
				reader func() io.Reader
				size   int64
			}{
				{"oversize", func() io.Reader { return strings.NewReader(strings.Repeat("x", 65537)) }, 65537},
				{"torn", func() io.Reader {
					return io.MultiReader(strings.NewReader(strings.Repeat("x", 1<<10)), failedResponseTail{})
				}, (1 << 10) + 1},
			} {
				t.Run(fmt.Sprintf("N%d/%s/%s", attempts, tc.name, body.name), func(t *testing.T) {
					calls := 0
					d, st := attemptDispatcher(t, attempts, roundTripFunc(func(*http.Request) (*http.Response, error) {
						calls++
						response := hotResponse(tc.status, "")
						response.Body = io.NopCloser(body.reader())
						response.ContentLength = body.size
						if tc.retryAfter != "" {
							response.Header.Set("Retry-After", tc.retryAfter)
						}
						return response, nil
					}))
					w, err := failoverDispatch(d, context.Background(), false)
					if calls != 1 {
						t.Fatalf("N=%d dispatched %d times for an incomplete body, want 1", attempts, calls)
					}
					var appErr *Error
					if !errors.As(err, &appErr) || appErr.Code != tc.wantCode || appErr.Status != tc.wantStatus || w.Code != tc.wantStatus {
						t.Fatalf("client result: status=%d err=%#v body=%q", w.Code, err, w.Body.String())
					}
					var local struct {
						Error struct{ Code, Message string }
					}
					if json.Unmarshal(w.Body.Bytes(), &local) != nil || local.Error.Code != tc.wantCode || local.Error.Message != tc.wantMessage {
						t.Fatalf("client body: status=%d body=%q", w.Code, w.Body.String())
					}
					if got := w.Header().Get("Retry-After"); got != tc.retryAfter {
						t.Fatalf("Retry-After=%q, want %q", got, tc.retryAfter)
					}
					row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
					if readErr != nil || row.Request.ErrorCode == nil || *row.Request.ErrorCode != tc.wantCode {
						t.Fatalf("parent record: %+v err=%v", row.Request.ErrorCode, readErr)
					}
					if len(row.Attempts) != 1 || row.Attempts[0].UpstreamStatus == nil || *row.Attempts[0].UpstreamStatus != int64(tc.status) ||
						row.Attempts[0].ErrorCode == nil || *row.Attempts[0].ErrorCode != tc.wantCode {
						t.Fatalf("attempt record: %+v", row.Attempts)
					}
					id := fakeHealthIdentity(t, d, "fake", fakeRouteModel(t, d, "fake"), "C1_FAKE_SECRET")
					if state := d.health.State(id); state.State != "unknown" || state.RetryAt != nil {
						t.Fatalf("incomplete body derived a health penalty: %+v", state)
					}
				})
			}
		}
	}
}

// TestFailoverIncompleteErrorBodyPreservesRetryAfter separates the client
// header from the passive-health cooldown. A real non-2xx response preserves
// only a valid original Retry-After value, exactly like the default relay;
// the health tracker's own defaulting and clamping remain unchanged.
func TestFailoverIncompleteErrorBodyPreservesRetryAfter(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		for _, body := range []struct {
			name   string
			reader func() io.Reader
			size   int64
		}{
			{"oversize", func() io.Reader { return strings.NewReader(strings.Repeat("x", 65537)) }, 65537},
			{"torn", func() io.Reader {
				return io.MultiReader(strings.NewReader(strings.Repeat("x", 1<<10)), failedResponseTail{})
			}, (1 << 10) + 1},
		} {
			for _, retry := range []struct {
				name, value, want string
			}{
				{"absent", "", ""},
				{"zero", "0", "0"},
				{"above_cap", "600", "600"},
				{"http_date", "Wed, 21 Oct 2015 07:28:00 GMT", "Wed, 21 Oct 2015 07:28:00 GMT"},
				{"invalid", "tomorrow", ""},
			} {
				t.Run(fmt.Sprintf("N%d/%s/retry_%s", attempts, body.name, retry.name), func(t *testing.T) {
					calls := 0
					d, _ := attemptDispatcher(t, attempts, roundTripFunc(func(*http.Request) (*http.Response, error) {
						calls++
						response := hotResponse(http.StatusTooManyRequests, "")
						response.Body = io.NopCloser(body.reader())
						response.ContentLength = body.size
						if retry.value != "" {
							response.Header.Set("Retry-After", retry.value)
						}
						return response, nil
					}))
					w, err := failoverDispatch(d, context.Background(), false)
					if calls != 1 {
						t.Fatalf("N=%d dispatched %d times for an incomplete body, want 1", attempts, calls)
					}
					assertAppCode(t, err, gateway.CodeUpstreamRateLimited)
					if w.Code != http.StatusTooManyRequests {
						t.Fatalf("client status=%d", w.Code)
					}
					if got := w.Header().Get("Retry-After"); got != retry.want {
						t.Fatalf("client Retry-After=%q, want %q", got, retry.want)
					}
					id := fakeHealthIdentity(t, d, "fake", fakeRouteModel(t, d, "fake"), "C1_FAKE_SECRET")
					if state := d.health.State(id); state.State != "unknown" || state.RetryAt != nil {
						t.Fatalf("incomplete body derived a health penalty: %+v", state)
					}
				})
			}
		}
	}
}

// TestFailoverCompleteRedirectUsesSharedStatusTemplate keeps a real 302
// terminal whose body was completely read on the same fixed client template
// and provider prefix as the default relay. The incomplete-body variants are
// covered by TestFailoverIncompleteErrorBodyMapsRealStatus.
func TestFailoverCompleteRedirectUsesSharedStatusTemplate(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		t.Run(fmt.Sprintf("N%d", attempts), func(t *testing.T) {
			calls := 0
			d, _ := attemptDispatcher(t, attempts, roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				response := hotResponse(http.StatusFound, "")
				body := `{"error":{"message":"synthetic"}}`
				response.Body = io.NopCloser(strings.NewReader(body))
				response.ContentLength = int64(len(body))
				return response, nil
			}))
			w, err := failoverDispatch(d, context.Background(), false)
			if calls != 1 {
				t.Fatalf("N=%d dispatched %d times for a real redirect, want 1", attempts, calls)
			}
			assertAppCode(t, err, gateway.CodeUpstreamUnavailable)
			if w.Code != http.StatusBadGateway {
				t.Fatalf("client status=%d", w.Code)
			}
			var local struct {
				Error struct{ Code, Message string }
			}
			if json.Unmarshal(w.Body.Bytes(), &local) != nil || local.Error.Code != gateway.CodeUpstreamUnavailable || local.Error.Message != "[fake] 上游返回 HTTP 302，具体原因未确认" {
				t.Fatalf("client body: status=%d body=%q", w.Code, w.Body.String())
			}
			id := fakeHealthIdentity(t, d, "fake", fakeRouteModel(t, d, "fake"), "C1_FAKE_SECRET")
			if state := d.health.State(id); state.State != "unknown" || state.RetryAt != nil {
				t.Fatalf("redirect derived a health penalty: %+v", state)
			}
		})
	}
}

// TestFailoverReal429KeepsHealthCooldownSeparate proves the shared status
// mapping boundary governs the client header while the passive-health
// cooldown keeps its own defaulting and clamping from the raw value.
func TestFailoverReal429KeepsHealthCooldownSeparate(t *testing.T) {
	for _, tc := range []struct {
		name, value, wantClient string
		clockAt                 time.Time
		wantHealth              time.Duration
	}{
		{"absent", "", "", time.Unix(200000, 0), 30 * time.Second},
		{"zero", "0", "0", time.Unix(200000, 0), time.Second},
		{"above_cap", "600", "600", time.Unix(200000, 0), 300 * time.Second},
		// Ten seconds before the fixed date, so health keeps the same
		// original valid value while the client receives it verbatim.
		{"http_date", "Wed, 21 Oct 2015 07:28:00 GMT", "Wed, 21 Oct 2015 07:28:00 GMT", time.Date(2015, 10, 21, 7, 27, 50, 0, time.UTC), 10 * time.Second},
		{"invalid", "tomorrow", "", time.Unix(200000, 0), 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &policyClock{at: tc.clockAt}
			calls := 0
			d, _ := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				response := hotResponse(http.StatusTooManyRequests, `{"error":{"message":"synthetic"}}`)
				if tc.value != "" {
					response.Header.Set("Retry-After", tc.value)
				}
				return response, nil
			}), func(s *seams) { s.now = clock.now })
			w, err := failoverDispatch(d, context.Background(), false)
			if calls != 1 {
				t.Fatalf("dispatched %d times, want 1", calls)
			}
			assertAppCode(t, err, gateway.CodeUpstreamRateLimited)
			if w.Code != http.StatusTooManyRequests {
				t.Fatalf("client status=%d", w.Code)
			}
			if got := w.Header().Get("Retry-After"); got != tc.wantClient {
				t.Fatalf("client Retry-After=%q, want %q", got, tc.wantClient)
			}
			id := fakeHealthIdentity(t, d, "fake", fakeRouteModel(t, d, "fake"), "C1_FAKE_SECRET")
			state := d.health.State(id)
			wantUntil := tc.clockAt.Add(tc.wantHealth).UTC().Format(time.RFC3339Nano)
			if state.State != "cooling" || state.RetryAt == nil || *state.RetryAt != wantUntil {
				t.Fatalf("health cooldown=%+v, want cooling until %s", state, wantUntil)
			}
		})
	}
}

// TestFailoverStatusTemplateRequiresRealNon2xxRejection keeps the shared HTTP
// status template on real received non-2xx responses only. A local safety exit
// that carried a previous real status, and a 200 envelope/protocol failure,
// must keep their own fixed messages.
func TestFailoverStatusTemplateRequiresRealNon2xxRejection(t *testing.T) {
	realFailure := gateway.RelayResult{UpstreamStatus: http.StatusFound, DownstreamStatus: http.StatusBadGateway, ErrorCode: gateway.CodeUpstreamUnavailable}
	for _, tc := range []struct {
		name       string
		result     gateway.RelayResult
		wantClient bool
		wantRelay  string
	}{
		{"real_302", realFailure, true, "[fake] 上游返回 HTTP 302，具体原因未确认"},
		{"local_capacity_after_real_302", gateway.RelayResult{UpstreamStatus: http.StatusFound, DownstreamStatus: http.StatusServiceUnavailable, ErrorCode: "internal_error"}, false, healthRecoveryUnavailableMessage},
		{"local_exit_without_status", gateway.RelayResult{UpstreamStatus: 0, DownstreamStatus: http.StatusBadGateway, ErrorCode: gateway.CodeUpstreamUnavailable}, false, safeMessage(gateway.CodeUpstreamUnavailable)},
		{"upstream_code_after_200_envelope", gateway.RelayResult{UpstreamStatus: http.StatusOK, DownstreamStatus: http.StatusBadGateway, ErrorCode: gateway.CodeUpstreamUnavailable}, false, safeMessage(gateway.CodeUpstreamUnavailable)},
		{"protocol_error_after_200", gateway.RelayResult{UpstreamStatus: http.StatusOK, DownstreamStatus: http.StatusBadGateway, ErrorCode: gateway.CodeUpstreamProtocolMismatch}, false, safeMessage(gateway.CodeUpstreamProtocolMismatch)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if template, ok := upstreamClientTemplate(tc.result); ok != tc.wantClient || tc.wantClient && template != gateway.UpstreamErrorMessage(http.StatusFound, upstream.Failure{}) {
				t.Fatalf("client template=%q ok=%t, want %t", template, ok, tc.wantClient)
			}
			if got := relayErrorMessage(tc.result, "fake"); got != tc.wantRelay {
				t.Fatalf("relay message=%q, want %q", got, tc.wantRelay)
			}
		})
	}
}

func TestFailoverBackupStallWatchTracksActualAttempt(t *testing.T) {
	for _, currentBackup := range []bool{true, false} {
		t.Run(fmt.Sprintf("backup_current_%t", currentBackup), func(t *testing.T) {
			clock := &dispatchStallClock{at: time.Unix(1000, 0)}
			entered := make(chan *http.Request, 1)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			calls := 0
			d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					// The backup must get its own 30 seconds, even if the first
					// attempt has already consumed most of that interval.
					clock.advance(25 * time.Second)
					return hotResponse(429, `{}`), nil
				}
				entered <- r
				<-release
				if r.Context().Err() != nil {
					return nil, r.Context().Err()
				}
				return hotResponse(200, hotOK), nil
			}), func(s *seams) { s.now, s.afterFunc = clock.now, clock.after })
			done, joined := make(chan error, 1), make(chan struct{})
			go func() {
				defer close(joined)
				_, err := failoverDispatch(d, context.Background(), false)
				done <- err
			}()
			t.Cleanup(func() { unblock(); <-joined })
			var req *http.Request
			select {
			case req = <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("backup did not start")
			}
			if req.URL.Host != "b.invalid" {
				t.Fatal("unexpected actual backup", req.URL.Host)
			}
			if currentBackup {
				if _, err := d.router.Pin(context.Background(), "build", "b", ""); err != nil {
					t.Fatal(err)
				}
			}
			clock.advance(29 * time.Second)
			if req.Context().Err() != nil {
				t.Fatal("backup inherited the original request's stall deadline", context.Cause(req.Context()))
			}
			clock.advance(time.Second)
			cause := context.Cause(req.Context())
			unblock()
			final := <-done
			if currentBackup {
				if cause != nil || final != nil {
					t.Fatal("current backup was cancelled", cause, final)
				}
			} else if !errors.Is(cause, session.ErrStalledAfterSwitch) {
				t.Fatal("non-current backup was not cancelled at its own deadline", cause, final)
			}
			if calls != 2 || d.runtime.InflightRequestsLocked() != 0 || clock.active() != 0 {
				t.Fatal("attempt/watch ownership leaked", calls, clock.active())
			}
		})
	}
}

func TestHealthLateCredentialFailurePreservesNewerCooldown(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, invalid := range []bool{false, true} {
			t.Run(fmt.Sprintf("failover_%t/invalid_%t", enabled, invalid), func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				var reads atomic.Int64
				var blocked atomic.Bool
				d, _ := failoverDispatcher(t, enabled, roundTripFunc(func(*http.Request) (*http.Response, error) {
					return hotResponse(503, `{}`), nil
				}), func(s *seams) {
					s.resolveCredential = func(context.Context, credentials.Ref) (string, error) {
						if !blocked.Load() {
							return "synthetic-key", nil
						}
						if reads.Add(1) == 1 {
							close(entered)
							<-release
							if invalid {
								return "invalid\nkey", nil
							}
							return "", &credentials.Error{Code: credentials.CodeMissing}
						}
						return "new-key", nil
					}
				})
				if err := d.router.EnsurePrimary(context.Background(), "build"); err != nil {
					t.Fatal(err)
				}
				blocked.Store(true)
				dispatch := func(id string) error {
					return d.DispatchRequest(context.Background(), httptest.NewRecorder(), configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": []string{id}}, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"synthetic"}],"stream":false}`))
				}
				done, joined := make(chan error, 1), make(chan struct{})
				go func() { defer close(joined); done <- dispatch("old-session") }()
				t.Cleanup(func() { unblock(); <-joined })
				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					t.Fatal("old credential read did not start")
				}
				_ = dispatch("new-session")
				p, _ := d.runtime.Load().Graph().Provider("fake")
				before := d.health.ByProvider(providerHealthConfig(p), "fake")
				if len(before) != 1 || before[0].State != "cooling" {
					t.Fatal("new credential did not establish cooling", before)
				}
				unblock()
				assertAppCode(t, <-done, session.CodeCredentialUnavailable)
				after := d.health.ByProvider(providerHealthConfig(p), "fake")
				if len(after) != 1 || after[0].State != "cooling" || after[0].Requests != before[0].Requests {
					t.Fatal("late credential failure erased newer cooldown", after)
				}
				for _, observation := range d.router.CredentialObservations() {
					if observation.ProviderID == "fake" && observation.State != session.CredentialLocallyAvailable {
						t.Fatal("late failure replaced newer local credential observation", observation)
					}
				}
			})
		}
	}
}

func TestHealthNewCredentialFailureInvalidatesOlderSuccessfulRead(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("failover_%t", enabled), func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			var reads atomic.Int64
			var blocked atomic.Bool
			d, _ := failoverDispatcher(t, enabled, roundTripFunc(func(*http.Request) (*http.Response, error) {
				return hotResponse(503, `{}`), nil
			}), func(s *seams) {
				s.resolveCredential = func(context.Context, credentials.Ref) (string, error) {
					if !blocked.Load() {
						return "synthetic-key", nil
					}
					if reads.Add(1) == 1 {
						close(entered)
						<-release
						return "old-key", nil
					}
					return "", &credentials.Error{Code: credentials.CodeMissing}
				}
			})
			if err := d.router.EnsurePrimary(context.Background(), "build"); err != nil {
				t.Fatal(err)
			}
			blocked.Store(true)
			dispatch := func(id string) error {
				return d.DispatchRequest(context.Background(), httptest.NewRecorder(), configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": []string{id}}, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"synthetic"}],"stream":false}`))
			}
			done, joined := make(chan error, 1), make(chan struct{})
			go func() { defer close(joined); done <- dispatch("old-success") }()
			t.Cleanup(func() { unblock(); <-joined })
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("old credential read did not start")
			}
			assertAppCode(t, dispatch("new-failure"), session.CodeCredentialUnavailable)
			unblock()
			<-done
			p, _ := d.runtime.Load().Graph().Provider("fake")
			if report := d.health.ByProvider(providerHealthConfig(p), "fake"); len(report) != 0 {
				t.Fatal("older successful read resurrected revoked credential health", report)
			}
			for _, observation := range d.router.CredentialObservations() {
				if observation.ProviderID == "fake" && observation.State != session.CredentialUnavailable {
					t.Fatal("older success replaced newer local failure", observation)
				}
			}
		})
	}
}

func TestHealthCoolingSkipRecordsNewerSuccessfulCredentialRead(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var reads, calls atomic.Int64
	var blocked atomic.Bool
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.URL.Host != "b.invalid" {
			return nil, fmt.Errorf("unexpected provider %s", r.URL.Host)
		}
		return hotResponse(200, hotOK), nil
	}), func(s *seams) {
		s.resolveCredential = func(context.Context, credentials.Ref) (string, error) {
			if !blocked.Load() {
				return "synthetic-key", nil
			}
			if reads.Add(1) == 1 {
				close(entered)
				<-release
				return "", &credentials.Error{Code: credentials.CodeMissing}
			}
			return "same-key", nil
		}
	})
	if err := d.router.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	blocked.Store(true)
	p, _ := d.runtime.Load().Graph().Provider("fake")
	route, _ := d.runtime.Load().Graph().Route("build", "fake")
	id := d.health.Identity(providerHealthConfig(p), "fake", route.ModelID, "same-key")
	d.health.Begin(id).Finish(testRateLimitResult(""))
	dispatch := func(id string) error {
		return d.DispatchRequest(context.Background(), httptest.NewRecorder(), configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": []string{id}}, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"synthetic"}]}`))
	}
	done, joined := make(chan error, 1), make(chan struct{})
	go func() { defer close(joined); done <- dispatch("older-missing") }()
	t.Cleanup(func() { unblock(); <-joined })
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("old credential read did not start")
	}
	if err := dispatch("newer-cooling-skip"); err != nil {
		t.Fatal(err)
	}
	unblock()
	assertAppCode(t, <-done, session.CodeCredentialUnavailable)
	if calls.Load() != 1 || d.health.State(id).State != "cooling" {
		t.Fatal("cooling candidate was dispatched or cooldown was lost", calls.Load())
	}
	for _, observation := range d.router.CredentialObservations() {
		if observation.ProviderID == "fake" && observation.State != session.CredentialLocallyAvailable {
			t.Fatal("cooling skip lost the newer successful credential read", observation)
		}
	}
}

func TestHealthStaleCredentialReferenceCannotInvalidateCurrentProvider(t *testing.T) {
	var oldMissing atomic.Bool
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return hotResponse(503, `{}`), nil
	}), func(s *seams) {
		s.resolveCredential = func(_ context.Context, ref credentials.Ref) (string, error) {
			if ref.Env == "REVIEW_OLD" && oldMissing.Load() {
				return "", &credentials.Error{Code: credentials.CodeMissing}
			}
			return "synthetic-key-" + ref.Env, nil
		}
	})
	change := func(name string) {
		t.Helper()
		doc, err := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
		if err != nil {
			t.Fatal(err)
		}
		doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: name}
		_, err = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
		if err != nil {
			t.Fatal(err)
		}
	}
	change("REVIEW_OLD")
	// Switch captures this route before its local preflight and can retain it
	// while a concurrent whole-config PUT replaces the credential reference.
	oldRoute, err := d.runtime.Load().Graph().Route("build", "fake")
	if err != nil {
		t.Fatal(err)
	}
	change("REVIEW_NEW")
	_, _ = failoverDispatch(d, context.Background(), false)
	p, _ := d.runtime.Load().Graph().Provider("fake")
	before := d.health.ByProvider(providerHealthConfig(p), "fake")
	if len(before) != 1 || before[0].State != "cooling" {
		t.Fatal("new credential did not establish cooling", before)
	}
	oldMissing.Store(true)
	// Exercise the same preflight entry as Switch, without a production pause
	// hook. This old-reference read intentionally starts after the newer read.
	_, err = d.router.ResolveSelected(context.Background(), oldRoute)
	var unavailable *session.Error
	if !errors.As(err, &unavailable) || unavailable.Code != session.CodeCredentialUnavailable {
		t.Fatal("old reference did not fail its local preflight", err)
	}
	after := d.health.ByProvider(providerHealthConfig(p), "fake")
	if len(after) != 1 || after[0].State != "cooling" || after[0].Requests != before[0].Requests {
		t.Fatal("old-reference failure invalidated the current provider", after)
	}
	for _, observation := range d.router.CredentialObservations() {
		if observation.ProviderID == "fake" && observation.State != session.CredentialLocallyAvailable {
			t.Fatal("old-reference failure replaced the current credential observation", observation)
		}
	}
}
